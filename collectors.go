package monitor

import (
	"container/heap"
	"fmt"
	"hash/maphash"
	"math"
	"slices"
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

// Keep the entry in the map until the value and its recency are both
// visible to cleanup. Notify writers only after releasing the read lock.
func (c *LabeledCounterCollector) updateExisting(name string, hash uint64, labels []string, value float64, metricType MetricType, set bool) bool {
	c.mutex.RLock()
	entry, ok := c.getValueEntryLocked(name, hash, labels)
	if ok {
		if set {
			entry.set(value, metricType)
		} else {
			entry.add(value, metricType)
		}
		entry.lastUpdated.Store(time.Now().UnixNano())
	}
	c.mutex.RUnlock()
	if ok {
		c.registrations.notifyRemoteWrite()
	}
	return ok
}

func (c *LabeledCounterCollector) tryUpdate(metricName string, value float64, metricType MetricType, set bool, labels []string) error {
	if c.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(metricName); err != nil {
			return err
		}
	}
	hash := hashLabels(labels)
	if c.updateExisting(metricName, hash, labels, value, metricType, set) {
		return nil
	}
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	if c.updateExisting(metricName, hash, labels, value, metricType, set) {
		return nil
	}
	if err := c.validateMissingLabelPairsLocked(metricName, labels); err != nil {
		return err
	}

	var reservation seriesReservation
	if c.limiter != nil {
		var err error
		reservation, err = c.limiter.reserve(metricName, labels)
		if err != nil {
			return err
		}
	}
	// admissionMu serializes creators. Publish the initial value together
	// with the new entry so a concurrent scrape cannot observe a zero value.
	entry := &labeledCounterValue{
		metricName:  metricName,
		labelPairs:  slices.Clone(labels),
		reservation: reservation,
	}
	entry.set(value, metricType)
	c.mutex.Lock()
	entry.lastUpdated.Store(time.Now().UnixNano())
	c.setValueEntryLocked(metricName, hash, entry)
	c.mutex.Unlock()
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
	hash := hashLabels(labels)
	if c.updateExisting(metricName, hash, labels, -1, Counter, false) {
		return nil
	}
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	if c.updateExisting(metricName, hash, labels, -1, Counter, false) {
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

type evictionCandidate struct {
	entry *labeledCounterValue
	hash  uint64
	last  int64
}

// evictionHeap keeps the oldest candidates, with the newest at the root.
type evictionHeap []evictionCandidate

func (h evictionHeap) Len() int           { return len(h) }
func (h evictionHeap) Less(i, j int) bool { return h[i].last > h[j].last }
func (h evictionHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *evictionHeap) Push(x any)        { *h = append(*h, x.(evictionCandidate)) }
func (h *evictionHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	old[len(old)-1] = evictionCandidate{}
	*h = old[:len(old)-1]
	return last
}

func (h *evictionHeap) consider(candidate evictionCandidate) {
	if len(*h) < cap(*h) {
		*h = append(*h, candidate)
		if len(*h) == cap(*h) {
			heap.Init(h)
		}
	} else if candidate.last < (*h)[0].last {
		(*h)[0] = candidate
		heap.Fix(h, 0)
	}
}

func (c *LabeledCounterCollector) oldestLocked(count int) evictionHeap {
	oldest := make(evictionHeap, 0, count)
	for _, entries := range c.values {
		for hash, bucket := range entries {
			for _, entry := range bucket {
				oldest.consider(evictionCandidate{entry, hash, entry.lastUpdated.Load()})
			}
		}
	}
	return oldest
}

func (c *LabeledCounterCollector) cleanup(now time.Time, report bool) {
	c.mutex.Lock()
	initialCount := c.valueCountLocked()
	c.lastCleanup = now
	var removedReservations []*seriesReservation
	recordRemoval := func(v *labeledCounterValue) {
		if v.reservation.owner != nil {
			removedReservations = append(removedReservations, &v.reservation)
		}
	}

	// When just one series is over the limit, remember the oldest during
	// expiry. Larger overflows only need a heap if expiry leaves an excess.
	var oldest evictionCandidate
	trackOldest := c.maxSeries > 0 && initialCount-c.maxSeries == 1
	if c.seriesTTL > 0 {
		cutoff := now.Add(-c.seriesTTL).UnixNano()
		for metricName, entries := range c.values {
			for hash, bucket := range entries {
				filtered := bucket[:0]
				for _, v := range bucket {
					last := v.lastUpdated.Load()
					if last < cutoff {
						c.seriesCount--
						recordRemoval(v)
						continue
					}
					if trackOldest && (oldest.entry == nil || last < oldest.last) {
						oldest = evictionCandidate{v, hash, last}
					}
					filtered = append(filtered, v)
				}
				if len(filtered) == len(bucket) {
					continue
				}
				clear(bucket[len(filtered):])
				if len(filtered) == 0 {
					delete(entries, hash)
				} else {
					entries[hash] = filtered
				}
			}
			if len(entries) == 0 {
				delete(c.values, metricName)
			}
		}
	}
	ttlCleaned := initialCount - c.seriesCount
	if excess := c.seriesCount - c.maxSeries; c.maxSeries > 0 && excess > 0 {
		var victims []evictionCandidate
		if oldest.entry != nil {
			victims = []evictionCandidate{oldest}
		} else {
			victims = c.oldestLocked(excess)
		}
		for _, candidate := range victims {
			v := candidate.entry
			if removed := c.deleteValueEntryLocked(v.metricName, candidate.hash, v.labelPairs); removed != nil {
				recordRemoval(removed)
			}
		}
	}
	maxSeriesCleaned := initialCount - ttlCleaned - c.seriesCount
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

// Stored pairs have unique names. Check every stored pair against the
// input so a duplicate input key cannot stand in for a missing label.
func labelsEqual(stored, input []string) bool {
	if len(stored) != len(input) || len(input)%2 != 0 {
		return false
	}
	if slices.Equal(stored, input) {
		return true
	}
	// Bound the quadratic fallback for collectors with custom label limits.
	if len(input) > 64 {
		values := labelsToMap(input)
		for i := 0; i < len(stored); i += 2 {
			if v, ok := values[stored[i]]; !ok || v != stored[i+1] {
				return false
			}
		}
		return true
	}
outer:
	for i := 0; i < len(stored); i += 2 {
		for j := 0; j < len(input); j += 2 {
			if stored[i] == input[j] && stored[i+1] == input[j+1] {
				continue outer
			}
		}
		return false
	}
	return true
}

var labelHashSeed = maphash.MakeSeed()

// Sum independent pair hashes to make the bucket order-independent. Keep
// the first caller's order so repeated updates usually match directly.
func hashLabels(labels []string) uint64 {
	var hash uint64
	for i := 1; i < len(labels); i += 2 {
		hash += maphash.Comparable(labelHashSeed, [2]string{labels[i-1], labels[i]})
	}
	return hash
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
