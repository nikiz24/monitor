package monitor

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// BaseCollector provides basic collector functionality
type BaseCollector struct {
	name   string
	logger *zap.Logger
	mutex  sync.RWMutex
}

// Name implements Collector interface
func (b *BaseCollector) Name() string {
	return b.name
}

// NewBaseCollector creates a base collector
func NewBaseCollector(name string, logger *zap.Logger) BaseCollector {
	return BaseCollector{
		name:   name,
		logger: logger,
	}
}

// CounterCollector provides simple counter metrics
type CounterCollector struct {
	BaseCollector
	counters                map[string]*counterValue
	types                   map[string]MetricType
	mutex                   sync.RWMutex
	admissionMu             sync.Mutex
	limiter                 *seriesLimiter
	registrations           collectorRegistrations
	reserveInternalFamilies atomic.Bool
}

type counterValue struct {
	value       atomic.Int64
	reservation seriesReservation
}

// NewCounterCollector creates a new counter collector
func NewCounterCollector(name string, logger *zap.Logger) *CounterCollector {
	return &CounterCollector{
		BaseCollector: NewBaseCollector(name, logger),
		counters:      make(map[string]*counterValue),
		types:         make(map[string]MetricType),
	}
}

func (c *CounterCollector) setSeriesLimiter(limiter *seriesLimiter) error {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()

	c.mutex.Lock()
	defer c.mutex.Unlock()
	if limiter == nil {
		return nil
	}
	if c.limiter == limiter {
		return nil
	}
	if c.limiter != nil || collectorHasRegistrations(&c.registrations) {
		return ErrCollectorLimiterConflict
	}
	for name := range c.counters {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	if err := limiter.reserveBatch(c.reservationPlansLocked()); err != nil {
		return err
	}
	c.limiter = limiter
	c.reserveInternalFamilies.Store(true)
	return nil
}

func (c *CounterCollector) registerManager(token *collectorRegistrationToken, limiter *seriesLimiter) (bool, error) {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	c.mutex.Lock()
	defer c.mutex.Unlock()

	already, err := checkCollectorBinding(&c.registrations, token, c.limiter, limiter)
	if err != nil || already {
		return already, err
	}
	if token.reserveInternalFamilies {
		for name := range c.counters {
			if err := validateBusinessMetricFamily(name); err != nil {
				return false, err
			}
		}
	}
	if token.limited {
		if err := limiter.reserveBatch(c.reservationPlansLocked()); err != nil {
			return false, err
		}
		c.limiter = limiter
	}
	commitCollectorBinding(&c.registrations, token)
	if token.reserveInternalFamilies {
		c.reserveInternalFamilies.Store(true)
	}
	return false, nil
}

func (c *CounterCollector) unregisterManager(token *collectorRegistrationToken) {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	c.mutex.Lock()
	if !unregisterCollectorBinding(&c.registrations, token) {
		c.mutex.Unlock()
		return
	}
	if token.reserveInternalFamilies {
		c.reserveInternalFamilies.Store(false)
	}
	moved := make([]seriesReservation, 0, len(c.counters))
	for _, counter := range c.counters {
		moveSeriesReservation(&counter.reservation, &moved)
	}
	c.limiter = nil
	c.mutex.Unlock()
	releaseMovedReservations(moved)
}

func (c *CounterCollector) reservationPlansLocked() []seriesReservationPlan {
	plans := make([]seriesReservationPlan, 0, len(c.counters))
	for name, counter := range c.counters {
		if !counter.reservation.active {
			plans = append(plans, seriesReservationPlan{target: &counter.reservation, name: name})
		}
	}
	return plans
}

// Inc increments a counter by 1
func (c *CounterCollector) Inc(name string) {
	if err := c.add(name, 1); err != nil {
		reportGlobalMetricError(err)
	}
}

// Add adds a specific value to a counter
func (c *CounterCollector) Add(name string, delta int64) {
	if err := c.add(name, delta); err != nil {
		reportGlobalMetricError(err)
		return
	}
	if delta < 0 {
		reportGlobalMetricError(ErrNonMonotonicCounter)
	}
}

func (c *CounterCollector) tryInc(name string) error {
	return c.add(name, 1)
}

func (c *CounterCollector) tryDec(name string) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: counter %q cannot be decremented", ErrNonMonotonicCounter, name)
}

func (c *CounterCollector) tryAdd(name string, delta int64) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	if delta < 0 {
		return fmt.Errorf("%w: negative delta %d for %q", ErrNonMonotonicCounter, delta, name)
	}
	return c.add(name, delta)
}

func (c *CounterCollector) add(name string, delta int64) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	c.mutex.RLock()
	counter, exists := c.counters[name]
	c.mutex.RUnlock()
	if exists {
		counter.value.Add(delta)
	} else if err := c.addMissing(name, delta); err != nil {
		return err
	}
	c.registrations.notifyRemoteWrite()
	return nil
}

func (c *CounterCollector) addMissing(name string, delta int64) error {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()

	c.mutex.RLock()
	counter, exists := c.counters[name]
	c.mutex.RUnlock()
	if exists {
		if c.reserveInternalFamilies.Load() {
			if err := validateBusinessMetricFamily(name); err != nil {
				return err
			}
		}
		counter.value.Add(delta)
		return nil
	}
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	if err := validateMetricName(name); err != nil {
		return err
	}

	reservation := seriesReservation{}
	if c.limiter != nil {
		var err error
		reservation, err = c.limiter.reserve(name, nil)
		if err != nil {
			return err
		}
	}
	counter = &counterValue{reservation: reservation}
	c.mutex.Lock()
	if existing, exists := c.counters[name]; exists {
		c.mutex.Unlock()
		releaseSeriesReservation(&counter.reservation)
		existing.value.Add(delta)
		return nil
	}
	c.counters[name] = counter
	c.types[name] = Counter
	c.mutex.Unlock()
	counter.value.Add(delta)
	return nil
}

// Set sets a counter to a specific value (makes it a gauge)
func (c *CounterCollector) Set(name string, value int64) {
	if err := c.trySet(name, value); err != nil {
		reportGlobalMetricError(err)
	}
}

func (c *CounterCollector) trySet(name string, value int64) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	c.mutex.RLock()
	counter, exists := c.counters[name]
	c.mutex.RUnlock()

	if !exists {
		c.admissionMu.Lock()
		defer c.admissionMu.Unlock()

		c.mutex.RLock()
		counter, exists = c.counters[name]
		c.mutex.RUnlock()
		if c.reserveInternalFamilies.Load() {
			if err := validateBusinessMetricFamily(name); err != nil {
				return err
			}
		}
		if !exists {
			if err := validateMetricName(name); err != nil {
				return err
			}
			reservation := seriesReservation{}
			if c.limiter != nil {
				var err error
				reservation, err = c.limiter.reserve(name, nil)
				if err != nil {
					return err
				}
			}
			counter = &counterValue{reservation: reservation}
			c.mutex.Lock()
			if existing, exists := c.counters[name]; exists {
				c.mutex.Unlock()
				releaseSeriesReservation(&counter.reservation)
				counter = existing
			} else {
				c.counters[name] = counter
				c.types[name] = Gauge
				c.mutex.Unlock()
			}
		}
	}

	counter.value.Store(value)
	c.mutex.Lock()
	c.types[name] = Gauge
	c.mutex.Unlock()
	c.registrations.notifyRemoteWrite()
	return nil
}

// Get gets the current value of a counter
func (c *CounterCollector) Get(name string) int64 {
	c.mutex.RLock()
	counter, exists := c.counters[name]
	c.mutex.RUnlock()

	if !exists {
		return 0
	}
	return counter.value.Load()
}

// Collect implements Collector interface
func (c *CounterCollector) Collect() []Metric {
	c.mutex.RLock()
	defer c.mutex.RUnlock()

	now := time.Now()
	metrics := make([]Metric, 0, len(c.counters))

	for name, counter := range c.counters {
		metrics = append(metrics, Metric{
			Name:       name,
			Value:      float64(counter.value.Load()),
			Labels:     map[string]string{},
			MetricType: c.types[name],
			Timestamp:  now,
		})
	}

	return metrics
}

// CollectTo appends counter metrics directly to a snapshot.
func (c *CounterCollector) CollectTo(app SnapshotAppender) error {
	capacityAppender, reserveCapacity := app.(snapshotCapacityAppender)
	return func() error {
		c.mutex.RLock()
		defer c.mutex.RUnlock()
		if reserveCapacity {
			if err := capacityAppender.reserveSnapshotCapacity(snapshotCapacityHint{
				sampleCount: len(c.counters),
				familyCount: len(c.counters),
			}); err != nil {
				return err
			}
		}
		for name, counter := range c.counters {
			if err := app.AppendScalar(name, c.types[name], float64(counter.value.Load()), nil); err != nil {
				return err
			}
		}
		return nil
	}()
}

// LabeledCounterCollector provides labeled counter metrics
type LabeledCounterCollector struct {
	BaseCollector
	values                  map[string]map[uint64][]*labeledCounterValue
	seriesCount             int
	snapshotLabels          int
	snapshotLabelBytes      int64
	snapshotMaxLabels       int
	snapshotMaxLabelBytes   int64
	mutex                   sync.RWMutex
	admissionMu             sync.Mutex
	seriesTTL               time.Duration
	maxSeries               int
	lastCleanup             time.Time
	cleanupInterval         time.Duration
	limiter                 *seriesLimiter
	registrations           collectorRegistrations
	reserveInternalFamilies atomic.Bool
}

type labeledCounterValue struct {
	metricName  string
	labelPairs  []string
	valueBits   atomic.Uint64
	lastUpdated atomic.Int64
	metricType  atomic.Int32
	reservation seriesReservation
}

// NewLabeledCounterCollector creates a new labeled counter collector
func NewLabeledCounterCollector(name string, logger *zap.Logger) *LabeledCounterCollector {
	return &LabeledCounterCollector{
		BaseCollector:   NewBaseCollector(name, logger),
		values:          make(map[string]map[uint64][]*labeledCounterValue),
		seriesTTL:       60 * time.Minute,
		maxSeries:       0, // 0 means no limit
		cleanupInterval: 5 * time.Minute,
		lastCleanup:     time.Time{},
	}
}

// SetTTL sets the TTL for time series
func (c *LabeledCounterCollector) SetTTL(ttl time.Duration) {
	c.mutex.Lock()
	c.seriesTTL = ttl
	c.mutex.Unlock()
}

// SetMaxSeries sets the maximum number of time series (0 means no limit)
func (c *LabeledCounterCollector) SetMaxSeries(n int) {
	c.mutex.Lock()
	c.maxSeries = n
	c.mutex.Unlock()
}

// ForceCleanup forces immediate cleanup regardless of time intervals
func (c *LabeledCounterCollector) ForceCleanup() {
	c.cleanup(time.Now(), true)
}

func (c *LabeledCounterCollector) cleanupExpiredForAdmission() {
	c.cleanup(time.Now(), false)
}

func (c *LabeledCounterCollector) setSeriesLimiter(limiter *seriesLimiter) error {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()

	c.mutex.Lock()
	defer c.mutex.Unlock()
	if limiter == nil {
		return nil
	}
	if c.limiter == limiter {
		return nil
	}
	if c.limiter != nil || collectorHasRegistrations(&c.registrations) {
		return ErrCollectorLimiterConflict
	}
	for name := range c.values {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	if err := limiter.reserveBatch(c.reservationPlansLocked()); err != nil {
		return err
	}
	c.limiter = limiter
	c.reserveInternalFamilies.Store(true)
	return nil
}

func (c *LabeledCounterCollector) registerManager(token *collectorRegistrationToken, limiter *seriesLimiter) (bool, error) {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	c.mutex.Lock()
	defer c.mutex.Unlock()

	already, err := checkCollectorBinding(&c.registrations, token, c.limiter, limiter)
	if err != nil || already {
		return already, err
	}
	for name, entries := range c.values {
		if token.reserveInternalFamilies {
			if err := validateBusinessMetricFamily(name); err != nil {
				return false, err
			}
		}
		for _, bucket := range entries {
			for _, valueEntry := range bucket {
				if err := validateTokenLabelPairs(valueEntry.labelPairs, token); err != nil {
					return false, err
				}
			}
		}
	}
	if token.limited {
		if err := limiter.reserveBatch(c.reservationPlansLocked()); err != nil {
			return false, err
		}
		c.limiter = limiter
	}
	commitCollectorBinding(&c.registrations, token)
	if token.reserveInternalFamilies {
		c.reserveInternalFamilies.Store(true)
	}
	return false, nil
}

func (c *LabeledCounterCollector) unregisterManager(token *collectorRegistrationToken) {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	c.mutex.Lock()
	if !unregisterCollectorBinding(&c.registrations, token) {
		c.mutex.Unlock()
		return
	}
	if token.reserveInternalFamilies {
		c.reserveInternalFamilies.Store(false)
	}
	moved := make([]seriesReservation, 0, c.valueCountLocked())
	for _, entries := range c.values {
		for _, bucket := range entries {
			for _, valueEntry := range bucket {
				moveSeriesReservation(&valueEntry.reservation, &moved)
			}
		}
	}
	c.limiter = nil
	c.mutex.Unlock()
	releaseMovedReservations(moved)
}

func (c *LabeledCounterCollector) reservationPlansLocked() []seriesReservationPlan {
	plans := make([]seriesReservationPlan, 0, c.valueCountLocked())
	for _, entries := range c.values {
		for _, bucket := range entries {
			for _, valueEntry := range bucket {
				if !valueEntry.reservation.active {
					plans = append(plans, seriesReservationPlan{
						target:        &valueEntry.reservation,
						name:          valueEntry.metricName,
						businessPairs: valueEntry.labelPairs,
					})
				}
			}
		}
	}
	return plans
}

// Inc increments a labeled counter
func (c *LabeledCounterCollector) Inc(metricName string, labels ...string) {
	if err := c.tryInc(metricName, labels...); err != nil {
		reportGlobalMetricError(err)
	}
}

func (c *LabeledCounterCollector) tryInc(metricName string, labels ...string) error {
	return c.tryUpdate(metricName, 1, Counter, false, labels)
}

func (c *LabeledCounterCollector) tryUpdate(metricName string, value float64, metricType MetricType, set bool, labels []string) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(metricName); err != nil {
			return err
		}
	}
	labelHash := hashLabels(labels)
	c.mutex.RLock()
	valueEntry, exists := c.getValueEntryLocked(metricName, labelHash, labels)
	c.mutex.RUnlock()

	now := time.Now().UnixNano()
	if exists {
		if set {
			valueEntry.set(value, metricType)
		} else {
			valueEntry.add(value, metricType)
		}
		valueEntry.lastUpdated.Store(now)
		c.registrations.notifyRemoteWrite()
		return nil
	}

	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()

	c.mutex.RLock()
	valueEntry, exists = c.getValueEntryLocked(metricName, labelHash, labels)
	c.mutex.RUnlock()
	if exists {
		if set {
			valueEntry.set(value, metricType)
		} else {
			valueEntry.add(value, metricType)
		}
		valueEntry.lastUpdated.Store(now)
		c.registrations.notifyRemoteWrite()
		return nil
	}
	if err := c.validateMissingLabelPairsLocked(metricName, labels); err != nil {
		return err
	}

	reservation := seriesReservation{}
	if c.limiter != nil {
		var err error
		reservation, err = c.limiter.reserve(metricName, labels)
		if err != nil {
			return err
		}
	}
	valueEntry = &labeledCounterValue{
		metricName:  metricName,
		labelPairs:  append([]string(nil), labels...),
		reservation: reservation,
	}
	valueEntry.metricType.Store(int32(metricType))
	valueEntry.lastUpdated.Store(now)
	c.mutex.Lock()
	if existing, exists := c.getValueEntryLocked(metricName, labelHash, labels); exists {
		c.mutex.Unlock()
		releaseSeriesReservation(&valueEntry.reservation)
		if set {
			existing.set(value, metricType)
		} else {
			existing.add(value, metricType)
		}
		existing.lastUpdated.Store(now)
		c.registrations.notifyRemoteWrite()
		return nil
	}
	c.setValueEntryLocked(metricName, labelHash, valueEntry)
	c.mutex.Unlock()

	if set {
		valueEntry.set(value, metricType)
	} else {
		valueEntry.add(value, metricType)
	}
	valueEntry.lastUpdated.Store(now)
	c.registrations.notifyRemoteWrite()
	return nil
}

// Dec decrements a labeled counter
func (c *LabeledCounterCollector) Dec(metricName string, labels ...string) {
	if err := c.dec(metricName, labels); err != nil {
		reportGlobalMetricError(err)
		return
	}
	reportGlobalMetricError(ErrNonMonotonicCounter)
}

func (c *LabeledCounterCollector) tryDec(metricName string, labels ...string) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(metricName); err != nil {
			return err
		}
	}
	labelHash := hashLabels(labels)
	c.mutex.RLock()
	_, exists := c.getValueEntryLocked(metricName, labelHash, labels)
	c.mutex.RUnlock()
	if !exists {
		c.admissionMu.Lock()
		c.mutex.RLock()
		_, exists = c.getValueEntryLocked(metricName, labelHash, labels)
		c.mutex.RUnlock()
		if !exists {
			if err := c.validateMissingLabelPairsLocked(metricName, labels); err != nil {
				c.admissionMu.Unlock()
				return err
			}
		}
		c.admissionMu.Unlock()
	}
	return fmt.Errorf("%w: counter %q cannot be decremented", ErrNonMonotonicCounter, metricName)
}

func (c *LabeledCounterCollector) validateMissingLabelPairsLocked(metricName string, labels []string) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(metricName); err != nil {
			return err
		}
	}
	if err := validateMetricName(metricName); err != nil {
		return err
	}
	if err := validateLabelPairs(labels, nil); err != nil {
		return err
	}
	return validateRegistrationLabelPairs(labels, c.registrations.labelRefs)
}

func (c *LabeledCounterCollector) dec(metricName string, labels []string) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(metricName); err != nil {
			return err
		}
	}
	labelHash := hashLabels(labels)
	c.mutex.RLock()
	valueEntry, exists := c.getValueEntryLocked(metricName, labelHash, labels)
	c.mutex.RUnlock()

	if exists {
		valueEntry.add(-1, Counter)
		valueEntry.lastUpdated.Store(time.Now().UnixNano())
		c.registrations.notifyRemoteWrite()
		return nil
	}

	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	c.mutex.RLock()
	valueEntry, exists = c.getValueEntryLocked(metricName, labelHash, labels)
	c.mutex.RUnlock()
	if exists {
		valueEntry.add(-1, Counter)
		valueEntry.lastUpdated.Store(time.Now().UnixNano())
		c.registrations.notifyRemoteWrite()
		return nil
	}
	return c.validateMissingLabelPairsLocked(metricName, labels)
}

// Set sets a labeled counter to a specific value
func (c *LabeledCounterCollector) Set(metricName string, value float64, labels ...string) {
	if err := c.trySet(metricName, value, labels...); err != nil {
		reportGlobalMetricError(err)
	}
}

func (c *LabeledCounterCollector) trySet(metricName string, value float64, labels ...string) error {
	return c.tryUpdate(metricName, value, Gauge, true, labels)
}

// Get gets the current value of a labeled counter
func (c *LabeledCounterCollector) Get(metricName string, labels ...string) int64 {
	labelHash := hashLabels(labels)
	c.mutex.RLock()
	valueEntry, exists := c.getValueEntryLocked(metricName, labelHash, labels)
	c.mutex.RUnlock()

	if !exists {
		return 0
	}
	return int64(valueEntry.getValue())
}

// Delete removes a specific labeled counter entry
func (c *LabeledCounterCollector) Delete(metricName string, labels ...string) {
	if err := c.tryDelete(metricName, labels); err != nil {
		reportGlobalMetricError(err)
	}
}

func (c *LabeledCounterCollector) tryDelete(metricName string, labels []string) error {
	labelHash := hashLabels(labels)
	c.mutex.Lock()
	removed := c.deleteValueEntryLocked(metricName, labelHash, labels)
	c.mutex.Unlock()
	if removed != nil {
		releaseSeriesReservation(&removed.reservation)
		c.registrations.notifyRemoteWrite()
		return nil
	}

	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	c.mutex.Lock()
	removed = c.deleteValueEntryLocked(metricName, labelHash, labels)
	c.mutex.Unlock()
	if removed != nil {
		releaseSeriesReservation(&removed.reservation)
		c.registrations.notifyRemoteWrite()
		return nil
	}
	return c.validateMissingLabelPairsLocked(metricName, labels)
}

func (c *LabeledCounterCollector) deleteValueEntryLocked(metricName string, labelHash uint64, labels []string) *labeledCounterValue {
	entries, ok := c.values[metricName]
	if !ok {
		return nil
	}
	bucket := entries[labelHash]
	var removed *labeledCounterValue
	for i, valueEntry := range bucket {
		if labelsEqual(valueEntry.labelPairs, labels) {
			copy(bucket[i:], bucket[i+1:])
			bucket[len(bucket)-1] = nil
			bucket = bucket[:len(bucket)-1]
			if len(bucket) == 0 {
				delete(entries, labelHash)
			} else {
				entries[labelHash] = bucket
			}
			removed = valueEntry
			break
		}
	}
	if removed != nil {
		c.seriesCount--
		c.removeSnapshotTopologyLocked(removed.labelPairs)
	}
	if len(entries) == 0 {
		delete(c.values, metricName)
	}
	return removed
}

// Collect implements Collector interface
func (c *LabeledCounterCollector) Collect() []Metric {
	c.mutex.RLock()
	now := time.Now()

	valueCount := c.valueCountLocked()
	metrics := make([]Metric, 0, valueCount)

	for _, entries := range c.values {
		for _, bucket := range entries {
			for _, valueEntry := range bucket {
				value, metricType, labels := valueEntry.snapshot()

				metrics = append(metrics, Metric{
					Name:       valueEntry.metricName,
					Value:      value,
					Labels:     labels,
					MetricType: metricType,
					Timestamp:  now,
				})
			}
		}
	}
	c.mutex.RUnlock()
	c.maybeCleanup(now, valueCount)

	return metrics
}

// CollectTo appends labeled metrics directly to a snapshot. Cleanup still runs
// after an append error, matching the timing of a completed legacy collection.
func (c *LabeledCounterCollector) CollectTo(app SnapshotAppender) error {
	pairAppender, usePairs := app.(snapshotPairAppender)
	capacityAppender, reserveCapacity := app.(snapshotCapacityAppender)
	var now time.Time
	var valueCount int
	appendErr := func() error {
		c.mutex.RLock()
		defer c.mutex.RUnlock()
		now = time.Now()
		valueCount = c.valueCountLocked()
		if reserveCapacity {
			hint := c.snapshotCapacityHintLocked()
			if err := capacityAppender.reserveSnapshotCapacity(hint); err != nil {
				return err
			}
		}

		for _, entries := range c.values {
			for _, bucket := range entries {
				for _, valueEntry := range bucket {
					value := valueEntry.getValue()
					metricType := MetricType(valueEntry.metricType.Load())
					if usePairs {
						if err := pairAppender.appendScalarPairs(valueEntry.metricName, metricType, value, valueEntry.labelPairs); err != nil {
							return err
						}
					} else {
						labels := make([]SnapshotLabel, len(valueEntry.labelPairs)/2)
						for i := range labels {
							labels[i] = SnapshotLabel{
								Name:  valueEntry.labelPairs[i*2],
								Value: valueEntry.labelPairs[i*2+1],
							}
						}
						err := app.AppendScalar(valueEntry.metricName, metricType, value, labels)
						labels = nil
						if err != nil {
							return err
						}
					}
				}
			}
		}
		return nil
	}()
	c.maybeCleanup(now, valueCount)
	return appendErr
}

func (c *LabeledCounterCollector) maybeCleanup(now time.Time, valueCount int) {
	c.mutex.RLock()
	seriesTTL := c.seriesTTL
	maxSeries := c.maxSeries
	cleanupInterval := c.cleanupInterval
	lastCleanup := c.lastCleanup
	c.mutex.RUnlock()

	if seriesTTL > 0 || maxSeries > 0 {
		if now.Sub(lastCleanup) >= cleanupInterval || maxSeries > 0 && valueCount > maxSeries {
			c.cleanup(now, true)
		}
	}
}

func (c *LabeledCounterCollector) cleanup(now time.Time, report bool) {
	c.mutex.Lock()
	initialCount := c.valueCountLocked()
	c.lastCleanup = now
	removedReservations := make([]*seriesReservation, 0)

	ttlCleaned := 0
	maxSeriesCleaned := 0

	// TTL cleanup
	if c.seriesTTL > 0 {
		cutoff := now.Add(-c.seriesTTL).UnixNano()
		for metricName, entries := range c.values {
			for labelHash, bucket := range entries {
				filtered := bucket[:0]
				for _, v := range bucket {
					if v.lastUpdated.Load() < cutoff {
						ttlCleaned++
						c.seriesCount--
						removedReservations = append(removedReservations, &v.reservation)
						continue
					}
					filtered = append(filtered, v)
				}
				for i := len(filtered); i < len(bucket); i++ {
					bucket[i] = nil
				}
				if len(filtered) == 0 {
					delete(entries, labelHash)
				} else {
					entries[labelHash] = filtered
				}
			}
			if len(entries) == 0 {
				delete(c.values, metricName)
			}
		}
	}

	// Max series cleanup (LRU eviction)
	if c.maxSeries > 0 && c.valueCountLocked() > c.maxSeries {
		pairs := make([]struct {
			metricName string
			labelHash  uint64
			valueEntry *labeledCounterValue
			last       int64
		}, 0, c.valueCountLocked())
		for metricName, entries := range c.values {
			for labelHash, bucket := range entries {
				for _, v := range bucket {
					pairs = append(pairs, struct {
						metricName string
						labelHash  uint64
						valueEntry *labeledCounterValue
						last       int64
					}{metricName: metricName, labelHash: labelHash, valueEntry: v, last: v.lastUpdated.Load()})
				}
			}
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].last < pairs[j].last })
		excess := c.valueCountLocked() - c.maxSeries
		for i := 0; i < excess; i++ {
			entries := c.values[pairs[i].metricName]
			bucket := entries[pairs[i].labelHash]
			var removed bool
			bucket, removed = removeValueEntry(bucket, pairs[i].valueEntry)
			if !removed {
				continue
			}
			c.seriesCount--
			removedReservations = append(removedReservations, &pairs[i].valueEntry.reservation)
			if len(bucket) == 0 {
				delete(entries, pairs[i].labelHash)
			} else {
				entries[pairs[i].labelHash] = bucket
			}
			if len(entries) == 0 {
				delete(c.values, pairs[i].metricName)
			}
			maxSeriesCleaned++
		}
	}

	if ttlCleaned > 0 || maxSeriesCleaned > 0 {
		c.rebuildSnapshotCapacityHintLocked()
	}
	finalCount := c.valueCountLocked()
	maxSeries := c.maxSeries
	c.mutex.Unlock()

	for _, reservation := range removedReservations {
		releaseSeriesReservation(reservation)
	}
	if report && c.logger != nil && (ttlCleaned > 0 || maxSeriesCleaned > 0) {
		c.logger.Info("cleaned up metrics",
			zap.String("collector", c.name),
			zap.Int("initial_count", initialCount),
			zap.Int("final_count", finalCount),
			zap.Int("ttl_cleaned", ttlCleaned),
			zap.Int("max_series_cleaned", maxSeriesCleaned),
			zap.Int("max_series_limit", maxSeries))
	}
}

// Helper functions

func (c *LabeledCounterCollector) getValueEntryLocked(metricName string, labelHash uint64, labels []string) (*labeledCounterValue, bool) {
	entries, ok := c.values[metricName]
	if !ok {
		return nil, false
	}
	for _, valueEntry := range entries[labelHash] {
		if labelsEqual(valueEntry.labelPairs, labels) {
			return valueEntry, true
		}
	}
	return nil, false
}

func (c *LabeledCounterCollector) setValueEntryLocked(metricName string, labelHash uint64, valueEntry *labeledCounterValue) {
	entries, ok := c.values[metricName]
	if !ok {
		entries = make(map[uint64][]*labeledCounterValue)
		c.values[metricName] = entries
	}
	entries[labelHash] = append(entries[labelHash], valueEntry)
	c.seriesCount++
	c.addSnapshotTopologyLocked(valueEntry.labelPairs)
}

func (c *LabeledCounterCollector) snapshotCapacityHintLocked() snapshotCapacityHint {
	return snapshotCapacityHint{
		sampleCount:         c.seriesCount,
		familyCount:         len(c.values),
		labelCount:          c.snapshotLabels,
		labelDataBytes:      c.snapshotLabelBytes,
		maxSampleLabels:     c.snapshotMaxLabels,
		maxSampleLabelBytes: c.snapshotMaxLabelBytes,
	}
}

func (c *LabeledCounterCollector) addSnapshotTopologyLocked(labelPairs []string) {
	labelCount := len(labelPairs) / 2
	if labelCount > math.MaxInt-c.snapshotLabels {
		c.snapshotLabels = math.MaxInt
	} else {
		c.snapshotLabels += labelCount
	}
	seriesBytes := int64(0)
	for _, part := range labelPairs {
		partBytes := int64(len(part))
		if partBytes > math.MaxInt64-seriesBytes {
			seriesBytes = math.MaxInt64
			break
		}
		seriesBytes += partBytes
	}
	if seriesBytes > math.MaxInt64-c.snapshotLabelBytes {
		c.snapshotLabelBytes = math.MaxInt64
	} else {
		c.snapshotLabelBytes += seriesBytes
	}
	if labelCount > c.snapshotMaxLabels {
		c.snapshotMaxLabels = labelCount
	}
	if seriesBytes > c.snapshotMaxLabelBytes {
		c.snapshotMaxLabelBytes = seriesBytes
	}
}

func (c *LabeledCounterCollector) removeSnapshotTopologyLocked(labelPairs []string) {
	if c.seriesCount == 0 {
		c.snapshotLabels = 0
		c.snapshotLabelBytes = 0
		c.snapshotMaxLabels = 0
		c.snapshotMaxLabelBytes = 0
		return
	}

	labelCount := len(labelPairs) / 2
	c.snapshotLabels = max(c.snapshotLabels-labelCount, 0)
	seriesBytes := int64(0)
	for _, part := range labelPairs {
		partBytes := int64(len(part))
		if partBytes > math.MaxInt64-seriesBytes {
			seriesBytes = math.MaxInt64
			break
		}
		seriesBytes += partBytes
	}
	c.snapshotLabelBytes = max(c.snapshotLabelBytes-seriesBytes, 0)
	c.snapshotMaxLabels = min(c.snapshotMaxLabels, c.snapshotLabels)
	c.snapshotMaxLabelBytes = min(c.snapshotMaxLabelBytes, c.snapshotLabelBytes)
}

func (c *LabeledCounterCollector) rebuildSnapshotCapacityHintLocked() {
	c.snapshotLabels = 0
	c.snapshotLabelBytes = 0
	c.snapshotMaxLabels = 0
	c.snapshotMaxLabelBytes = 0
	for _, entries := range c.values {
		for _, bucket := range entries {
			for _, valueEntry := range bucket {
				c.addSnapshotTopologyLocked(valueEntry.labelPairs)
			}
		}
	}
}

func (c *LabeledCounterCollector) valueCountLocked() int {
	return c.seriesCount
}

func labelsEqual(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hashLabels(labels []string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)

	hash := uint64(offset64)
	for _, label := range labels {
		for i := 0; i < len(label); i++ {
			hash ^= uint64(label[i])
			hash *= prime64
		}
		hash ^= 0xff
		hash *= prime64
	}
	return hash
}

func removeValueEntry(bucket []*labeledCounterValue, valueEntry *labeledCounterValue) ([]*labeledCounterValue, bool) {
	for i, candidate := range bucket {
		if candidate == valueEntry {
			copy(bucket[i:], bucket[i+1:])
			bucket[len(bucket)-1] = nil
			return bucket[:len(bucket)-1], true
		}
	}
	return bucket, false
}

func labelsToMap(labels []string) map[string]string {
	labelMap := make(map[string]string, len(labels)/2)
	for i := 0; i < len(labels); i += 2 {
		if i+1 < len(labels) {
			labelMap[labels[i]] = labels[i+1]
		}
	}
	return labelMap
}

func copyLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return map[string]string{}
	}
	copied := make(map[string]string, len(labels))
	for k, v := range labels {
		copied[k] = v
	}
	return copied
}

func (v *labeledCounterValue) add(delta float64, metricType MetricType) {
	for {
		oldBits := v.valueBits.Load()
		oldValue := math.Float64frombits(oldBits)
		newBits := math.Float64bits(oldValue + delta)
		if v.valueBits.CompareAndSwap(oldBits, newBits) {
			break
		}
	}
	v.metricType.Store(int32(metricType))
}

func (v *labeledCounterValue) set(value float64, metricType MetricType) {
	v.valueBits.Store(math.Float64bits(value))
	v.metricType.Store(int32(metricType))
}

func (v *labeledCounterValue) getValue() float64 {
	return math.Float64frombits(v.valueBits.Load())
}

func (v *labeledCounterValue) snapshot() (float64, MetricType, map[string]string) {
	return v.getValue(), MetricType(v.metricType.Load()), labelsToMap(v.labelPairs)
}
