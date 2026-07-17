package monitor

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
)

// HistogramCollector provides histogram metrics.
type HistogramCollector struct {
	BaseCollector
	histograms              map[string]*histogramEntry
	mutex                   sync.RWMutex
	admissionMu             sync.Mutex
	limiter                 *seriesLimiter
	registrations           collectorRegistrations
	reserveInternalFamilies atomic.Bool
}

type histogramEntry struct {
	metric      prometheus.Histogram
	reservation seriesReservation
	extraBytes  int64
}

type histogramSnapshotEntry struct {
	name  string
	entry *histogramEntry
}

// NewHistogramCollector creates a new histogram collector.
func NewHistogramCollector(name string, logger *zap.Logger) *HistogramCollector {
	return &HistogramCollector{
		BaseCollector: NewBaseCollector(name, logger),
		histograms:    make(map[string]*histogramEntry),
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
	for name := range h.histograms {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	if err := limiter.reserveBatch(h.reservationPlansLocked()); err != nil {
		return err
	}
	h.limiter = limiter
	h.reserveInternalFamilies.Store(true)
	return nil
}

func (h *HistogramCollector) registerManager(token *collectorRegistrationToken, limiter *seriesLimiter) (bool, error) {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	h.mutex.Lock()
	defer h.mutex.Unlock()

	already, err := checkCollectorBinding(&h.registrations, token, h.limiter, limiter)
	if err != nil || already {
		return already, err
	}
	if token.reserveInternalFamilies {
		for name := range h.histograms {
			if err := validateBusinessMetricFamily(name); err != nil {
				return false, err
			}
		}
	}
	if token.limited {
		if err := limiter.reserveBatch(h.reservationPlansLocked()); err != nil {
			return false, err
		}
		h.limiter = limiter
	}
	commitCollectorBinding(&h.registrations, token)
	if token.reserveInternalFamilies {
		h.reserveInternalFamilies.Store(true)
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
	if token.reserveInternalFamilies {
		h.reserveInternalFamilies.Store(false)
	}
	moved := make([]seriesReservation, 0, len(h.histograms))
	for _, histogram := range h.histograms {
		moveSeriesReservation(&histogram.reservation, &moved)
	}
	h.limiter = nil
	h.mutex.Unlock()
	releaseMovedReservations(moved)
}

func (h *HistogramCollector) reservationPlansLocked() []seriesReservationPlan {
	plans := make([]seriesReservationPlan, 0, len(h.histograms))
	for name, histogram := range h.histograms {
		if !histogram.reservation.active {
			plans = append(plans, seriesReservationPlan{
				target:     &histogram.reservation,
				name:       name,
				extraBytes: histogram.extraBytes,
			})
		}
	}
	return plans
}

// RegisterHistogram registers a histogram with specified buckets.
func (h *HistogramCollector) RegisterHistogram(name string, buckets []float64) {
	if err := h.tryRegisterHistogram(name, buckets); err != nil {
		reportGlobalMetricError(err)
	}
}

func (h *HistogramCollector) tryRegisterHistogram(name string, buckets []float64) error {
	if h.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	if err := validateMetricName(name); err != nil {
		return err
	}
	extraBytes, err := histogramStoreExtraBytes(int64(len(buckets)))
	if err != nil {
		return err
	}

	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	if h.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}

	h.mutex.RLock()
	current, exists := h.histograms[name]
	h.mutex.RUnlock()

	reservation := seriesReservation{}
	resize := seriesReservationResize{}
	if h.limiter != nil {
		if exists {
			resize, err = h.limiter.prepareReservationResize(&current.reservation, name, nil, extraBytes)
			if err != nil {
				return err
			}
		} else {
			reservation, err = h.limiter.reserveWithExtra(name, nil, extraBytes)
			if err != nil {
				return err
			}
		}
	}
	ownedBuckets, err := copyAndValidateHistogramBuckets(name, buckets)
	if err != nil {
		releaseSeriesReservation(&reservation)
		resize.rollback()
		return err
	}

	replacement := &histogramEntry{
		metric:      newPrometheusHistogram(name, ownedBuckets),
		reservation: reservation,
		extraBytes:  extraBytes,
	}
	if err := resize.commit(); err != nil {
		releaseSeriesReservation(&replacement.reservation)
		return err
	}
	var abortedReservation seriesReservation
	h.mutex.Lock()
	if current, found := h.histograms[name]; found {
		if replacement.reservation.active {
			abortedReservation = replacement.reservation
		}
		replacement.reservation = current.reservation
		current.reservation = seriesReservation{}
	}
	h.histograms[name] = replacement
	h.mutex.Unlock()
	releaseSeriesReservation(&abortedReservation)
	return nil
}

// Observe records a value in a histogram.
func (h *HistogramCollector) Observe(name string, value float64) {
	if h.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			reportGlobalMetricError(err)
			return
		}
	}
	h.mutex.RLock()
	histogram, exists := h.histograms[name]
	h.mutex.RUnlock()
	if exists {
		histogram.metric.Observe(value)
		return
	}
	if err := h.tryObserveMissing(name, value); err != nil {
		reportGlobalMetricError(err)
	}
}

func (h *HistogramCollector) tryObserve(name string, value float64) error {
	if h.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	h.mutex.RLock()
	histogram, exists := h.histograms[name]
	h.mutex.RUnlock()
	if exists {
		histogram.metric.Observe(value)
		return nil
	}
	return h.tryObserveMissing(name, value)
}

func (h *HistogramCollector) tryObserveMissing(name string, value float64) error {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	if h.reserveInternalFamilies.Load() {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}

	h.mutex.RLock()
	histogram, exists := h.histograms[name]
	h.mutex.RUnlock()
	if !exists {
		if err := validateMetricName(name); err != nil {
			return err
		}
		extraBytes, err := histogramStoreExtraBytes(int64(len(defaultHistogramBuckets)))
		if err != nil {
			return err
		}
		reservation := seriesReservation{}
		if h.limiter != nil {
			reservation, err = h.limiter.reserveWithExtra(name, nil, extraBytes)
			if err != nil {
				return err
			}
		}
		histogram = &histogramEntry{
			metric:      newPrometheusHistogram(name, append([]float64(nil), defaultHistogramBuckets...)),
			reservation: reservation,
			extraBytes:  extraBytes,
		}
		h.mutex.Lock()
		if existing, found := h.histograms[name]; found {
			h.mutex.Unlock()
			releaseSeriesReservation(&histogram.reservation)
			histogram = existing
		} else {
			h.histograms[name] = histogram
			h.mutex.Unlock()
		}
	}

	histogram.metric.Observe(value)
	return nil
}

// Collect implements Collector using the same structured snapshot as CollectTo.
func (h *HistogramCollector) Collect() []Metric {
	entries := h.snapshotEntries()
	now := time.Now()
	metrics := make([]Metric, 0)
	for _, item := range entries {
		histogram, err := writePrometheusHistogram(item.name, item.entry)
		if err != nil {
			reportGlobalMetricError(err)
			continue
		}
		metrics = append(metrics,
			Metric{Name: item.name + "_sum", Value: histogram.GetSampleSum(), Labels: map[string]string{}, MetricType: Histogram, Timestamp: now},
			Metric{Name: item.name + "_count", Value: float64(histogram.GetSampleCount()), Labels: map[string]string{}, MetricType: Histogram, Timestamp: now},
		)
		for _, bucket := range histogram.Bucket {
			metrics = append(metrics, Metric{
				Name:       item.name + "_bucket",
				Value:      float64(bucket.GetCumulativeCount()),
				Labels:     map[string]string{"le": formatLegacyBucketLabel(bucket.GetUpperBound())},
				MetricType: Histogram,
				Timestamp:  now,
			})
		}
		metrics = append(metrics, Metric{
			Name:       item.name + "_bucket",
			Value:      float64(histogram.GetSampleCount()),
			Labels:     map[string]string{"le": "+Inf"},
			MetricType: Histogram,
			Timestamp:  now,
		})
	}
	return metrics
}

// CollectTo appends one consistent structured histogram per registered name.
func (h *HistogramCollector) CollectTo(app SnapshotAppender) error {
	entries := h.snapshotEntries()
	if capacityAppender, ok := app.(snapshotCapacityAppender); ok {
		if err := capacityAppender.reserveSnapshotCapacity(snapshotCapacityHint{
			sampleCount: len(entries),
			familyCount: len(entries),
		}); err != nil {
			return err
		}
	}
	for _, item := range entries {
		histogram, err := writePrometheusHistogram(item.name, item.entry)
		if err != nil {
			return err
		}
		if err := app.AppendHistogram(item.name, histogram, nil); err != nil {
			return err
		}
	}
	return nil
}

func (h *HistogramCollector) snapshotEntries() []histogramSnapshotEntry {
	h.mutex.RLock()
	entries := make([]histogramSnapshotEntry, 0, len(h.histograms))
	for name, entry := range h.histograms {
		entries = append(entries, histogramSnapshotEntry{name: name, entry: entry})
	}
	h.mutex.RUnlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	return entries
}

func newPrometheusHistogram(name string, buckets []float64) prometheus.Histogram {
	if len(buckets) == 0 {
		buckets = []float64{math.Inf(1)}
	}
	return prometheus.NewHistogram(prometheus.HistogramOpts{Name: name, Help: name, Buckets: buckets})
}

func validateHistogramBuckets(name string, buckets []float64) ([]float64, error) {
	if err := validateMetricName(name); err != nil {
		return nil, err
	}
	return copyAndValidateHistogramBuckets(name, buckets)
}

func copyAndValidateHistogramBuckets(name string, buckets []float64) ([]float64, error) {
	owned := append([]float64(nil), buckets...)
	sort.Float64s(owned)
	for i, bucket := range owned {
		if math.IsNaN(bucket) || math.IsInf(bucket, 0) {
			return nil, fmt.Errorf("histogram %q bucket %v must be finite", name, bucket)
		}
		if i > 0 && bucket <= owned[i-1] {
			return nil, fmt.Errorf("histogram %q buckets must be strictly increasing", name)
		}
	}
	return owned, nil
}

func writePrometheusHistogram(name string, entry *histogramEntry) (*dto.Histogram, error) {
	if entry == nil || entry.metric == nil {
		return nil, fmt.Errorf("%w: histogram %q is nil", ErrMalformedHistogram, name)
	}
	metric := &dto.Metric{}
	if err := entry.metric.Write(metric); err != nil {
		return nil, err
	}
	if metric.Histogram == nil {
		return nil, fmt.Errorf("%w: histogram %q has no histogram DTO", ErrMalformedHistogram, name)
	}
	metric.Histogram.CreatedTimestamp = nil
	return metric.Histogram, nil
}

// Preserve the historical flat Collect label formatting when pull export is off.
func formatLegacyBucketLabel(value float64) string {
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
