package monitor

import (
	"errors"
	"math"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestOfficialHistogramSnapshotIsConsistentDuringObserve(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.RegisterHistogram("latency", []float64{1, 2, 5})

	const (
		writers      = 8
		observations = 10_000
	)
	start := make(chan struct{})
	done := make(chan struct{})
	var writersWG sync.WaitGroup
	for worker := 0; worker < writers; worker++ {
		writersWG.Add(1)
		go func(offset int) {
			defer writersWG.Done()
			<-start
			for i := 0; i < observations; i++ {
				collector.Observe("latency", float64((i+offset)%10))
			}
		}(worker)
	}
	close(start)
	go func() {
		writersWG.Wait()
		close(done)
	}()

	for snapshots := 0; ; snapshots++ {
		snapshot := collectHistogramSnapshot(t, collector)
		assertHistogramSnapshotValid(t, snapshot, "app_test_latency")
		select {
		case <-done:
			final := collectHistogramSnapshot(t, collector)
			assertHistogramSnapshotValid(t, final, "app_test_latency")
			if got := final.Samples[0].Histogram.GetSampleCount(); got != writers*observations {
				t.Fatalf("final sample count = %d, want %d", got, writers*observations)
			}
			return
		default:
		}
	}
}

func TestHistogramCollectorDoesNotRegisterGlobally(t *testing.T) {
	const name = "monitor_sdk_private_histogram_task6"
	before, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if metricFamilyNames(before)[name] {
		t.Fatalf("metric %q unexpectedly exists before test", name)
	}

	first := NewHistogramCollector("histograms", nil)
	second := NewHistogramCollector("histograms", nil)
	first.Observe(name, 1)
	second.Observe(name, 2)

	after, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if metricFamilyNames(after)[name] {
		t.Fatalf("internal histogram %q leaked into the default registry", name)
	}
}

func TestHistogramCollectPreservesLegacyShape(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	buckets := []float64{2, 1}
	collector.RegisterHistogram("request_duration", buckets)
	buckets[0], buckets[1] = 100, 200
	collector.Observe("request_duration", 0.5)
	collector.Observe("request_duration", 1.5)
	collector.Observe("request_duration", 3)

	metrics := collector.Collect()
	if len(metrics) != 5 {
		t.Fatalf("metric count = %d, want 5: %#v", len(metrics), metrics)
	}
	wantNames := []string{
		"request_duration_sum",
		"request_duration_count",
		"request_duration_bucket",
		"request_duration_bucket",
		"request_duration_bucket",
	}
	wantValues := []float64{5, 3, 1, 2, 3}
	wantBounds := []string{"", "", "1", "2", "+Inf"}
	for i, metric := range metrics {
		if metric.Name != wantNames[i] || metric.Value != wantValues[i] {
			t.Fatalf("metric %d = (%q, %v), want (%q, %v)", i, metric.Name, metric.Value, wantNames[i], wantValues[i])
		}
		if metric.MetricType != Histogram {
			t.Fatalf("metric %d type = %v, want Histogram", i, metric.MetricType)
		}
		if metric.Timestamp.IsZero() || !metric.Timestamp.Equal(metrics[0].Timestamp) {
			t.Fatalf("metric %d timestamp = %v, want shared non-zero timestamp %v", i, metric.Timestamp, metrics[0].Timestamp)
		}
		if i < 2 {
			if len(metric.Labels) != 0 {
				t.Fatalf("metric %d labels = %#v, want empty", i, metric.Labels)
			}
		} else if !reflect.DeepEqual(metric.Labels, map[string]string{"le": wantBounds[i]}) {
			t.Fatalf("metric %d labels = %#v, want le=%q", i, metric.Labels, wantBounds[i])
		}
	}
}

func TestHistogramCollectPreservesLegacyBucketLabels(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.RegisterHistogram("request_duration", []float64{100, 2.5, 20, 10})
	collector.Observe("request_duration", 5)

	metrics := collector.Collect()
	want := []string{"2.5", "1", "2", "1", "+Inf"}
	got := make([]string, 0, len(metrics)-2)
	for _, metric := range metrics[2:] {
		got = append(got, metric.Labels["le"])
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy bucket labels = %q, want %q", got, want)
	}
}

func TestRegisterHistogramValidatesAndOwnsBuckets(t *testing.T) {
	tests := []struct {
		name    string
		buckets []float64
	}{
		{name: "nan", buckets: []float64{math.NaN()}},
		{name: "positive infinity", buckets: []float64{math.Inf(1)}},
		{name: "negative infinity", buckets: []float64{math.Inf(-1)}},
		{name: "duplicate after sort", buckets: []float64{2, 1, 1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			collector := NewHistogramCollector("histograms", nil)
			if err := collector.tryRegisterHistogram("latency", test.buckets); err == nil {
				t.Fatal("tryRegisterHistogram returned nil error")
			}
			if got := len(collector.histograms); got != 0 {
				t.Fatalf("histogram count = %d, want 0", got)
			}
		})
	}

	collector := NewHistogramCollector("histograms", nil)
	buckets := []float64{5, 1, 2}
	if err := collector.tryRegisterHistogram("latency", buckets); err != nil {
		t.Fatal(err)
	}
	buckets[0], buckets[1], buckets[2] = 100, 200, 300
	collector.Observe("latency", 1.5)
	histogram := collectHistogramSnapshot(t, collector).Samples[0].Histogram
	if got := histogramBounds(histogram); !reflect.DeepEqual(got, []float64{1, 2, 5}) {
		t.Fatalf("owned sorted bounds = %v, want [1 2 5]", got)
	}
}

func TestHistogramObserveMissingUsesDefaultBuckets(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.Observe("latency", 1)
	histogram := collectHistogramSnapshot(t, collector).Samples[0].Histogram
	if got := histogramBounds(histogram); !reflect.DeepEqual(got, defaultHistogramBuckets) {
		t.Fatalf("default bounds = %v, want %v", got, defaultHistogramBuckets)
	}
}

func TestRegisterHistogramEmptyUsesNoFiniteBuckets(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.RegisterHistogram("latency", nil)
	collector.Observe("latency", 1)
	histogram := collectHistogramSnapshot(t, collector).Samples[0].Histogram
	if got := len(histogram.Bucket); got != 0 {
		t.Fatalf("finite bucket count = %d, want 0", got)
	}
	metrics := collector.Collect()
	if got := metrics[len(metrics)-1].Labels["le"]; got != "+Inf" {
		t.Fatalf("last legacy bucket = %q, want +Inf", got)
	}
}

func TestHistogramReplacementAndUnregisterReleaseReservations(t *testing.T) {
	limiter := newTestSeriesLimiter(1, 1<<20, 10, 1<<10, nil)
	collector := NewHistogramCollector("histograms", nil)
	if err := collector.setSeriesLimiter(limiter); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryRegisterHistogram("latency", []float64{1}); err != nil {
		t.Fatal(err)
	}
	collector.mutex.RLock()
	old := collector.histograms["latency"]
	collector.mutex.RUnlock()
	if old == nil || !old.reservation.active {
		t.Fatal("initial histogram has no active reservation")
	}
	initialBytes := limiter.bytes.Load()

	if err := collector.tryRegisterHistogram("latency", []float64{2}); err != nil {
		t.Fatalf("replacement at capacity failed: %v", err)
	}
	collector.mutex.RLock()
	replacement := collector.histograms["latency"]
	collector.mutex.RUnlock()
	if old.reservation.active {
		t.Fatal("replaced histogram retained its reservation")
	}
	if replacement == nil || !replacement.reservation.active || replacement.reservation.owner != limiter {
		t.Fatalf("replacement reservation = %+v, want active reservation owned by limiter", replacement.reservation)
	}
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series after replacement = %d, want 1", got)
	}
	if got := limiter.bytes.Load(); got != initialBytes {
		t.Fatalf("bytes after replacement = %d, want unchanged %d", got, initialBytes)
	}
	if err := collector.tryRegisterHistogram("other", []float64{1}); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("new histogram error = %v, want ErrSeriesLimit", err)
	}
	if got := len(collector.histograms); got != 1 {
		t.Fatalf("histogram count after rejected admission = %d, want 1", got)
	}

	token := &collectorRegistrationToken{limited: true}
	collector.registrations.limited = token
	collector.unregisterManager(token)
	assertLimiterEmpty(t, limiter)
}

func TestHistogramCollectToAppenderErrorAndPanicReleaseLocks(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.Observe("latency", 1)
	wantErr := errors.New("stop")
	if err := collector.CollectTo(failingSnapshotAppender{err: wantErr}); !errors.Is(err, wantErr) {
		t.Fatalf("CollectTo error = %v, want %v", err, wantErr)
	}
	assertCompletes(t, func() { collector.Observe("latency", 2) })
	assertCompletes(t, func() { collector.RegisterHistogram("latency", []float64{2}) })

	assertCollectorPanics(t, func() { _ = collector.CollectTo(panickingSnapshotAppender{}) })
	assertCompletes(t, func() { collector.Observe("latency", 2) })
	assertCompletes(t, func() { collector.RegisterHistogram("latency", []float64{3}) })
}

func TestHistogramCollectToDoesNotHoldCollectorLockDuringAppender(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.Observe("latency", 1)
	appender := &blockingHistogramAppender{started: make(chan struct{}), release: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- collector.CollectTo(appender) }()
	<-appender.started
	assertCompletes(t, func() { collector.RegisterHistogram("latency", []float64{2}) })
	close(appender.release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestHistogramConcurrentMissingCreationUsesOneEntryAndReservation(t *testing.T) {
	limiter := newTestSeriesLimiter(100, 1<<20, 10, 1<<10, nil)
	collector := NewHistogramCollector("histograms", nil)
	if err := collector.setSeriesLimiter(limiter); err != nil {
		t.Fatal(err)
	}
	runConcurrent(t, func() error { return collector.tryObserve("latency", 1) })
	if got := len(collector.histograms); got != 1 {
		t.Fatalf("histogram count = %d, want 1", got)
	}
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("reserved series = %d, want 1", got)
	}
	histogram := collectHistogramSnapshot(t, collector).Samples[0].Histogram
	if got := histogram.GetSampleCount(); got != 32 {
		t.Fatalf("sample count = %d, want 32", got)
	}
}

func TestHistogramSnapshotSurvivesReplacementRemovalAndGC(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.RegisterHistogram("latency", []float64{1, 2})
	collector.Observe("latency", 0.5)
	collector.Observe("latency", 3)
	snapshot := collectHistogramSnapshot(t, collector)

	collector.RegisterHistogram("latency", []float64{10})
	collector.mutex.Lock()
	delete(collector.histograms, "latency")
	collector.mutex.Unlock()
	runtime.GC()

	histogram := snapshot.Samples[0].Histogram
	if histogram.GetSampleCount() != 2 || histogram.GetSampleSum() != 3.5 {
		t.Fatalf("retained histogram = count %d sum %v, want count 2 sum 3.5", histogram.GetSampleCount(), histogram.GetSampleSum())
	}
	if got := histogramBounds(histogram); !reflect.DeepEqual(got, []float64{1, 2}) {
		t.Fatalf("retained bounds = %v, want [1 2]", got)
	}
}

func collectHistogramSnapshot(t *testing.T, collector *HistogramCollector) *snapshot {
	t.Helper()
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 0),
		namespace:  "app",
		subsystem:  "test",
		maxBytes:   8 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := collector.CollectTo(builder); err != nil {
		t.Fatal(err)
	}
	result, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Families) != 1 || len(result.Samples) != 1 {
		t.Fatalf("snapshot = %d families, %d samples; want one structured histogram", len(result.Families), len(result.Samples))
	}
	return result
}

func assertHistogramSnapshotValid(t *testing.T, snapshot *snapshot, familyName string) {
	t.Helper()
	if len(snapshot.Families) != 1 || snapshot.Families[0].Name != familyName || snapshot.Families[0].SampleCount != 1 {
		t.Fatalf("families = %#v, want one %q histogram sample", snapshot.Families, familyName)
	}
	histogram := snapshot.Samples[snapshot.Families[0].SampleStart].Histogram
	if histogram == nil {
		t.Fatal("nil structured histogram")
	}
	count := histogram.GetSampleCount()
	var previousCount uint64
	previousBound := math.Inf(-1)
	for _, bucket := range histogram.Bucket {
		bound := bucket.GetUpperBound()
		cumulative := bucket.GetCumulativeCount()
		if math.IsNaN(bound) || math.IsInf(bound, 0) || bound <= previousBound {
			t.Fatalf("invalid finite bucket bound %v after %v", bound, previousBound)
		}
		if cumulative < previousCount || cumulative > count {
			t.Fatalf("invalid cumulative bucket count %d after %d with sample count %d", cumulative, previousCount, count)
		}
		previousBound = bound
		previousCount = cumulative
	}
	if infinityBucket := count; infinityBucket != histogram.GetSampleCount() {
		t.Fatalf("encoder +Inf bucket = %d, want sample count %d", infinityBucket, histogram.GetSampleCount())
	}
}

func histogramBounds(histogram *dto.Histogram) []float64 {
	bounds := make([]float64, len(histogram.Bucket))
	for i, bucket := range histogram.Bucket {
		bounds[i] = bucket.GetUpperBound()
	}
	return bounds
}

func metricFamilyNames(families []*dto.MetricFamily) map[string]bool {
	names := make(map[string]bool, len(families))
	for _, family := range families {
		names[family.GetName()] = true
	}
	return names
}

type blockingHistogramAppender struct {
	started chan struct{}
	release chan struct{}
}

func (*blockingHistogramAppender) AppendScalar(string, MetricType, float64, []SnapshotLabel) error {
	return errors.New("unexpected scalar")
}

func (a *blockingHistogramAppender) AppendHistogram(string, *dto.Histogram, []SnapshotLabel) error {
	close(a.started)
	<-a.release
	return nil
}
