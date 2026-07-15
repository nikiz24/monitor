package monitor

import (
	"fmt"
	"math"
	"sort"
	"strings"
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
	counters      map[string]*counterValue
	types         map[string]MetricType
	mutex         sync.RWMutex
	admissionMu   sync.Mutex
	limiter       *seriesLimiter
	registrations collectorRegistrations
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
	c.attachSeriesLimiterLocked(limiter)
	return nil
}

func (c *CounterCollector) registerManager(token *collectorRegistrationToken, limiter *seriesLimiter) (bool, error) {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	c.mutex.Lock()
	defer c.mutex.Unlock()

	already, err := registerCollectorBinding(&c.registrations, token, c.limiter, limiter)
	if err != nil || already {
		return already, err
	}
	if token.limited {
		c.attachSeriesLimiterLocked(limiter)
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
	moved := make([]seriesReservation, 0, len(c.counters))
	for _, counter := range c.counters {
		moveSeriesReservation(&counter.reservation, &moved)
	}
	c.limiter = nil
	c.mutex.Unlock()
	releaseMovedReservations(moved)
}

func (c *CounterCollector) attachSeriesLimiterLocked(limiter *seriesLimiter) {
	c.limiter = limiter
	for name, counter := range c.counters {
		if !counter.reservation.active {
			counter.reservation = limiter.forceAccount(name, nil)
		}
	}
}

// Inc increments a counter by 1
func (c *CounterCollector) Inc(name string) {
	c.mutex.RLock()
	counter, exists := c.counters[name]
	c.mutex.RUnlock()
	if exists {
		counter.value.Add(1)
		return
	}
	if err := c.addMissing(name, 1); err != nil {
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
	return fmt.Errorf("%w: counter %q cannot be decremented", ErrNonMonotonicCounter, name)
}

func (c *CounterCollector) tryAdd(name string, delta int64) error {
	if delta < 0 {
		return fmt.Errorf("%w: negative delta %d for %q", ErrNonMonotonicCounter, delta, name)
	}
	return c.add(name, delta)
}

func (c *CounterCollector) add(name string, delta int64) error {
	c.mutex.RLock()
	counter, exists := c.counters[name]
	c.mutex.RUnlock()
	if exists {
		counter.value.Add(delta)
		return nil
	}
	return c.addMissing(name, delta)
}

func (c *CounterCollector) addMissing(name string, delta int64) error {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()

	c.mutex.RLock()
	counter, exists := c.counters[name]
	c.mutex.RUnlock()
	if exists {
		counter.value.Add(delta)
		return nil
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
	c.mutex.RLock()
	counter, exists := c.counters[name]
	c.mutex.RUnlock()

	if !exists {
		c.admissionMu.Lock()
		defer c.admissionMu.Unlock()

		c.mutex.RLock()
		counter, exists = c.counters[name]
		c.mutex.RUnlock()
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
			if err := capacityAppender.reserveSnapshotCapacity(snapshotCapacityHint{sampleCount: len(c.counters)}); err != nil {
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
	values          map[string]map[uint64][]*labeledCounterValue
	seriesCount     int
	mutex           sync.RWMutex
	admissionMu     sync.Mutex
	customLabels    map[string]string
	seriesTTL       time.Duration
	maxSeries       int
	lastCleanup     time.Time
	cleanupInterval time.Duration
	limiter         *seriesLimiter
	registrations   collectorRegistrations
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

func (c *LabeledCounterCollector) setCustomLabels(labels map[string]string) {
	c.admissionMu.Lock()
	c.customLabels = cloneStringMap(labels)
	c.admissionMu.Unlock()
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
	c.attachSeriesLimiterLocked(limiter)
	return nil
}

func (c *LabeledCounterCollector) registerManager(token *collectorRegistrationToken, limiter *seriesLimiter) (bool, error) {
	c.admissionMu.Lock()
	defer c.admissionMu.Unlock()
	c.mutex.Lock()
	defer c.mutex.Unlock()

	already, err := registerCollectorBinding(&c.registrations, token, c.limiter, limiter)
	if err != nil || already {
		return already, err
	}
	if token.limited {
		c.attachSeriesLimiterLocked(limiter)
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

func (c *LabeledCounterCollector) attachSeriesLimiterLocked(limiter *seriesLimiter) {
	c.limiter = limiter
	for _, entries := range c.values {
		for _, bucket := range entries {
			for _, valueEntry := range bucket {
				if !valueEntry.reservation.active {
					valueEntry.reservation = limiter.forceAccount(valueEntry.metricName, valueEntry.labelPairs)
				}
			}
		}
	}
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
		return nil
	}
	if err := validateMetricName(metricName); err != nil {
		return err
	}
	if err := validateLabelPairs(labels, c.customLabels); err != nil {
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
	labelHash := hashLabels(labels)
	c.mutex.RLock()
	_, exists := c.getValueEntryLocked(metricName, labelHash, labels)
	c.mutex.RUnlock()
	if !exists {
		if err := validateMetricName(metricName); err != nil {
			return err
		}
		if err := validateLabelPairs(labels, c.customLabels); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: counter %q cannot be decremented", ErrNonMonotonicCounter, metricName)
}

func (c *LabeledCounterCollector) dec(metricName string, labels []string) error {
	labelHash := hashLabels(labels)
	c.mutex.RLock()
	valueEntry, exists := c.getValueEntryLocked(metricName, labelHash, labels)
	c.mutex.RUnlock()

	if exists {
		valueEntry.add(-1, Counter)
		valueEntry.lastUpdated.Store(time.Now().UnixNano())
		return nil
	}
	if err := validateMetricName(metricName); err != nil {
		return err
	}
	return validateLabelPairs(labels, c.customLabels)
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
	var removed *labeledCounterValue
	if entries, ok := c.values[metricName]; ok {
		bucket := entries[labelHash]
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
		}
		if len(entries) == 0 {
			delete(c.values, metricName)
		}
	}
	c.mutex.Unlock()

	if removed != nil {
		releaseSeriesReservation(&removed.reservation)
		return nil
	}
	if err := validateMetricName(metricName); err != nil {
		return err
	}
	return validateLabelPairs(labels, c.customLabels)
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
			hint := snapshotCapacityHint{sampleCount: valueCount}
			for _, entries := range c.values {
				for _, bucket := range entries {
					for _, valueEntry := range bucket {
						labelCount := len(valueEntry.labelPairs) / 2
						if labelCount > math.MaxInt-hint.labelCount {
							return ErrSnapshotLimit
						}
						hint.labelCount += labelCount
						if labelCount > hint.maxSampleLabels {
							hint.maxSampleLabels = labelCount
						}
						seriesLabelBytes := int64(0)
						for _, part := range valueEntry.labelPairs {
							var ok bool
							seriesLabelBytes, ok = addEstimate(seriesLabelBytes, int64(len(part)))
							if !ok {
								return ErrSnapshotLimit
							}
						}
						var ok bool
						hint.labelDataBytes, ok = addEstimate(hint.labelDataBytes, seriesLabelBytes)
						if !ok {
							return ErrSnapshotLimit
						}
						if seriesLabelBytes > hint.maxSampleLabelBytes {
							hint.maxSampleLabelBytes = seriesLabelBytes
						}
					}
				}
			}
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

// HistogramCollector provides histogram metrics
type HistogramCollector struct {
	BaseCollector
	histograms    map[string]*histogram
	mutex         sync.RWMutex
	admissionMu   sync.Mutex
	limiter       *seriesLimiter
	registrations collectorRegistrations
}

type histogram struct {
	buckets     []float64
	counts      []atomic.Int64
	sum         float64
	count       atomic.Int64
	mutex       sync.RWMutex
	reservation seriesReservation
}

// NewHistogramCollector creates a new histogram collector
func NewHistogramCollector(name string, logger *zap.Logger) *HistogramCollector {
	return &HistogramCollector{
		BaseCollector: NewBaseCollector(name, logger),
		histograms:    make(map[string]*histogram),
	}
}

func (h *HistogramCollector) setSeriesLimiter(limiter *seriesLimiter) error {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()

	h.mutex.Lock()
	defer h.mutex.Unlock()
	if limiter == nil {
		return nil
	}
	if h.limiter == limiter {
		return nil
	}
	if h.limiter != nil || collectorHasRegistrations(&h.registrations) {
		return ErrCollectorLimiterConflict
	}
	h.attachSeriesLimiterLocked(limiter)
	return nil
}

func (h *HistogramCollector) registerManager(token *collectorRegistrationToken, limiter *seriesLimiter) (bool, error) {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	h.mutex.Lock()
	defer h.mutex.Unlock()

	already, err := registerCollectorBinding(&h.registrations, token, h.limiter, limiter)
	if err != nil || already {
		return already, err
	}
	if token.limited {
		h.attachSeriesLimiterLocked(limiter)
	}
	return false, nil
}

func (h *HistogramCollector) unregisterManager(token *collectorRegistrationToken) {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	h.mutex.Lock()
	if !unregisterCollectorBinding(&h.registrations, token) {
		h.mutex.Unlock()
		return
	}
	moved := make([]seriesReservation, 0, len(h.histograms))
	for _, hist := range h.histograms {
		moveSeriesReservation(&hist.reservation, &moved)
	}
	h.limiter = nil
	h.mutex.Unlock()
	releaseMovedReservations(moved)
}

func (h *HistogramCollector) attachSeriesLimiterLocked(limiter *seriesLimiter) {
	h.limiter = limiter
	for name, hist := range h.histograms {
		if !hist.reservation.active {
			hist.reservation = limiter.forceAccount(name, nil)
		}
	}
}

// RegisterHistogram registers a histogram with specified buckets
func (h *HistogramCollector) RegisterHistogram(name string, buckets []float64) {
	if err := h.tryRegisterHistogram(name, buckets); err != nil {
		reportGlobalMetricError(err)
	}
}

func (h *HistogramCollector) tryRegisterHistogram(name string, buckets []float64) error {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()

	h.mutex.RLock()
	_, exists := h.histograms[name]
	h.mutex.RUnlock()
	if !exists {
		if err := validateMetricName(name); err != nil {
			return err
		}
	}

	reservation := seriesReservation{}
	if !exists && h.limiter != nil {
		var err error
		reservation, err = h.limiter.reserve(name, nil)
		if err != nil {
			return err
		}
	}

	bucketCopy := append([]float64(nil), buckets...)
	sort.Float64s(bucketCopy)
	replacement := &histogram{
		buckets:     bucketCopy,
		counts:      make([]atomic.Int64, len(bucketCopy)+1), // +1 for infinity bucket
		reservation: reservation,
	}
	var abortedReservation seriesReservation
	h.mutex.Lock()
	if current, found := h.histograms[name]; found {
		if reservation.active {
			abortedReservation = reservation
		}
		replacement.reservation = current.reservation
		current.reservation = seriesReservation{}
	}
	h.histograms[name] = replacement
	h.mutex.Unlock()
	if abortedReservation.active {
		releaseSeriesReservation(&abortedReservation)
	}
	return nil
}

// Observe records a value in a histogram
func (h *HistogramCollector) Observe(name string, value float64) {
	h.mutex.RLock()
	hist, exists := h.histograms[name]
	h.mutex.RUnlock()
	if exists {
		hist.mutex.Lock()
		hist.sum += value
		hist.mutex.Unlock()
		hist.count.Add(1)
		i := sort.Search(len(hist.buckets), func(i int) bool {
			return value <= hist.buckets[i]
		})
		hist.counts[i].Add(1)
		return
	}

	if err := h.tryObserveMissing(name, value); err != nil {
		reportGlobalMetricError(err)
	}
}

func (h *HistogramCollector) tryObserve(name string, value float64) error {
	h.mutex.RLock()
	hist, exists := h.histograms[name]
	h.mutex.RUnlock()
	if exists {
		observeHistogramValue(hist, value)
		return nil
	}
	return h.tryObserveMissing(name, value)
}

func (h *HistogramCollector) tryObserveMissing(name string, value float64) error {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()

	h.mutex.RLock()
	hist, exists := h.histograms[name]
	h.mutex.RUnlock()
	if !exists {
		if err := validateMetricName(name); err != nil {
			return err
		}
		reservation := seriesReservation{}
		if h.limiter != nil {
			var err error
			reservation, err = h.limiter.reserve(name, nil)
			if err != nil {
				return err
			}
		}
		hist = &histogram{
			buckets:     defaultHistogramBuckets,
			counts:      make([]atomic.Int64, len(defaultHistogramBuckets)+1),
			reservation: reservation,
		}
		h.mutex.Lock()
		if existing, found := h.histograms[name]; found {
			h.mutex.Unlock()
			releaseSeriesReservation(&hist.reservation)
			hist = existing
		} else {
			h.histograms[name] = hist
			h.mutex.Unlock()
		}
	}

	observeHistogramValue(hist, value)
	return nil
}

func observeHistogramValue(hist *histogram, value float64) {
	hist.mutex.Lock()
	hist.sum += value
	hist.mutex.Unlock()

	hist.count.Add(1)

	// Find appropriate bucket
	i := sort.Search(len(hist.buckets), func(i int) bool {
		return value <= hist.buckets[i]
	})
	hist.counts[i].Add(1)
}

// Collect implements Collector interface
func (h *HistogramCollector) Collect() []Metric {
	h.mutex.RLock()
	defer h.mutex.RUnlock()

	now := time.Now()
	var metrics []Metric

	for name, hist := range h.histograms {
		// Sum metric
		metrics = append(metrics, Metric{
			Name:       name + "_sum",
			Value:      getSumSafely(hist),
			Labels:     map[string]string{},
			MetricType: Histogram,
			Timestamp:  now,
		})

		// Count metric
		metrics = append(metrics, Metric{
			Name:       name + "_count",
			Value:      float64(hist.count.Load()),
			Labels:     map[string]string{},
			MetricType: Histogram,
			Timestamp:  now,
		})

		// Bucket metrics
		buckets, counts := getBucketsAndCountsSafely(hist)
		cumulativeSum := int64(0)

		for i := 0; i < len(counts); i++ {
			cumulativeSum += counts[i]

			le := "+Inf"
			if i < len(buckets) {
				le = formatBucketLabel(buckets[i])
			}

			metrics = append(metrics, Metric{
				Name:       name + "_bucket",
				Value:      float64(cumulativeSum),
				Labels:     map[string]string{"le": le},
				MetricType: Histogram,
				Timestamp:  now,
			})
		}
	}

	return metrics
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

// getSumSafely safely gets histogram sum
func getSumSafely(h *histogram) float64 {
	h.mutex.RLock()
	defer h.mutex.RUnlock()
	return h.sum
}

// getBucketsAndCountsSafely safely gets histogram buckets and counts
func getBucketsAndCountsSafely(h *histogram) ([]float64, []int64) {
	counts := make([]int64, len(h.counts))
	for i := range h.counts {
		counts[i] = h.counts[i].Load()
	}
	return h.buckets, counts
}

// formatBucketLabel formats bucket label
func formatBucketLabel(value float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6g", value), "0"), ".")
}

var defaultHistogramBuckets = []float64{
	0.1, 0.25, 0.5, 0.75, 1.0, 1.5, 2.0, 2.5, 3.0, 3.5, 4.0, 4.5, 5.0, 7.5,
	10, 15, 22.5, 33.75, 50.625, 75.9375, 113.90625, 170.859375,
	256.2890625, 384.43359375, 576.650390625, 864.9755859375, 1297.46337890625,
	1946.195068359375, 2919.2926025390625, 4378.93890380859375, 6568.408355712891,
	9852.612533569336, 14778.918800354004, 22168.378200531006, 33252.5673007965,
	49878.85095119475, 74818.27642679212, 112227.41464018819, 168341.12196028227,
	252511.6829404234, 378767.5244106351, 568151.2866159527, 852226.9299239291,
	1278340.3948858936, 1917510.5923288405, 2876265.888493261, 4314398.832739891,
	6471598.249109836, 9707397.373664754, 14561096.060497131, 21841644.090745698,
	32762466.136118546, 49143699.20417782, 73715548.80626673,
}
