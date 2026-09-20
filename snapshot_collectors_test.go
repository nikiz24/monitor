package monitor

import (
	"errors"
	"math"
	"reflect"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
)

type normalizedCollectorSample struct {
	name       string
	value      float64
	labels     []SnapshotLabel
	metricType MetricType
}

func normalizeLegacyCollectorMetrics(metrics []Metric) []normalizedCollectorSample {
	normalized := make([]normalizedCollectorSample, 0, len(metrics))
	for _, metric := range metrics {
		var labels []SnapshotLabel
		if len(metric.Labels) > 0 {
			labels = make([]SnapshotLabel, 0, len(metric.Labels))
		}
		for name, value := range metric.Labels {
			labels = append(labels, SnapshotLabel{Name: name, Value: value})
		}
		sort.Slice(labels, func(i, j int) bool {
			if labels[i].Name != labels[j].Name {
				return labels[i].Name < labels[j].Name
			}
			return labels[i].Value < labels[j].Value
		})
		normalized = append(normalized, normalizedCollectorSample{
			name:       metric.Name,
			value:      metric.Value,
			labels:     labels,
			metricType: metric.MetricType,
		})
	}
	sortNormalizedCollectorSamples(normalized)
	return normalized
}

func normalizeCollectorSnapshot(t *testing.T, collector SnapshotCollector) []normalizedCollectorSample {
	t.Helper()
	const prefix = "task_five_"
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 0),
		namespace:  "task",
		subsystem:  "five",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := collector.CollectTo(builder); err != nil {
		t.Fatal(err)
	}
	snapshot, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}

	normalized := make([]normalizedCollectorSample, 0, len(snapshot.Samples))
	for _, family := range snapshot.Families {
		for i := uint32(0); i < family.SampleCount; i++ {
			sample := snapshot.Samples[family.SampleStart+i]
			labels := append([]SnapshotLabel(nil), sampleLabels(snapshot, sample)...)
			normalized = append(normalized, normalizedCollectorSample{
				name:       family.Name[len(prefix):],
				value:      sample.Value,
				labels:     labels,
				metricType: family.MetricType,
			})
		}
	}
	sortNormalizedCollectorSamples(normalized)
	return normalized
}

func sortNormalizedCollectorSamples(samples []normalizedCollectorSample) {
	sort.Slice(samples, func(i, j int) bool {
		if samples[i].name != samples[j].name {
			return samples[i].name < samples[j].name
		}
		for label := 0; label < len(samples[i].labels) && label < len(samples[j].labels); label++ {
			if samples[i].labels[label] != samples[j].labels[label] {
				if samples[i].labels[label].Name != samples[j].labels[label].Name {
					return samples[i].labels[label].Name < samples[j].labels[label].Name
				}
				return samples[i].labels[label].Value < samples[j].labels[label].Value
			}
		}
		return len(samples[i].labels) < len(samples[j].labels)
	})
}

func TestCounterCollectToMatchesLegacyCollect(t *testing.T) {
	collector := NewCounterCollector("counter", nil)
	collector.Add("requests_total", 3)
	collector.Inc("requests_total")
	collector.Set("workers", 7)

	legacy := normalizeLegacyCollectorMetrics(collector.Collect())
	direct := normalizeCollectorSnapshot(t, collector)
	if !reflect.DeepEqual(direct, legacy) {
		t.Fatalf("direct snapshot = %#v, legacy = %#v", direct, legacy)
	}
}

func TestLabeledCounterCollectToMatchesLegacyCollect(t *testing.T) {
	collector := NewLabeledCounterCollector("labeled", nil)
	collector.SetTTL(0)
	collector.Inc("requests_total", "method", "GET", "status", "200")
	collector.Inc("requests_total", "status", "500", "method", "POST")
	collector.Set("temperature", 21.75, "room", "lab")

	legacy := normalizeLegacyCollectorMetrics(collector.Collect())
	direct := normalizeCollectorSnapshot(t, collector)
	if !reflect.DeepEqual(direct, legacy) {
		t.Fatalf("direct snapshot = %#v, legacy = %#v", direct, legacy)
	}
}

func TestCounterAndSystemCollectorsImplementSnapshotCollector(t *testing.T) {
	var _ SnapshotCollector = (*CounterCollector)(nil)
	var _ SnapshotCollector = (*LabeledCounterCollector)(nil)
	var _ SnapshotCollector = (*SystemMetricsCollector)(nil)
}

type recordingSnapshotAppender struct {
	publicCalls  int
	pairCalls    int
	reserveCalls int
	capacityHint snapshotCapacityHint
	labels       [][]SnapshotLabel
	labelPairs   [][]string
}

func (a *recordingSnapshotAppender) AppendScalar(_ string, _ MetricType, _ float64, labels []SnapshotLabel) error {
	a.publicCalls++
	a.labels = append(a.labels, append([]SnapshotLabel(nil), labels...))
	return nil
}

func (*recordingSnapshotAppender) AppendHistogram(string, *dto.Histogram, []SnapshotLabel) error {
	return errors.New("unexpected histogram")
}

func (a *recordingSnapshotAppender) appendScalarPairs(_ string, _ MetricType, _ float64, pairs []string) error {
	a.pairCalls++
	a.labelPairs = append(a.labelPairs, append([]string(nil), pairs...))
	return nil
}

func (a *recordingSnapshotAppender) reserveSnapshotCapacity(hint snapshotCapacityHint) error {
	a.reserveCalls++
	a.capacityHint = hint
	return nil
}

type publicOnlySnapshotAppender struct {
	publicCalls int
	labels      [][]SnapshotLabel
}

func (a *publicOnlySnapshotAppender) AppendScalar(_ string, _ MetricType, _ float64, labels []SnapshotLabel) error {
	a.publicCalls++
	a.labels = append(a.labels, append([]SnapshotLabel(nil), labels...))
	return nil
}

func (*publicOnlySnapshotAppender) AppendHistogram(string, *dto.Histogram, []SnapshotLabel) error {
	return errors.New("unexpected histogram")
}

func TestLabeledCounterCollectToUsesPairFastPathAndPublicFallback(t *testing.T) {
	collector := NewLabeledCounterCollector("labeled", nil)
	collector.SetTTL(0)
	collector.Inc("requests_total", "method", "GET", "status", "200")
	collector.Inc("requests_total", "method", "POST", "status", "500")

	pairAppender := &recordingSnapshotAppender{}
	if err := collector.CollectTo(pairAppender); err != nil {
		t.Fatal(err)
	}
	if pairAppender.publicCalls != 0 || pairAppender.pairCalls != 2 {
		t.Fatalf("pair appender calls = public %d, pairs %d; want 0, 2", pairAppender.publicCalls, pairAppender.pairCalls)
	}

	publicAppender := &publicOnlySnapshotAppender{}
	if err := collector.CollectTo(publicAppender); err != nil {
		t.Fatal(err)
	}
	if publicAppender.publicCalls != 2 {
		t.Fatalf("public appender calls = %d, want 2", publicAppender.publicCalls)
	}
	for _, labels := range publicAppender.labels {
		if len(labels) != 2 {
			t.Fatalf("fallback labels = %#v, want two labels", labels)
		}
	}
}

func TestBuiltInCollectorsProvidePrivateCapacityHints(t *testing.T) {
	t.Run("counter", func(t *testing.T) {
		collector := NewCounterCollector("counter", nil)
		collector.Inc("requests_total")
		collector.Set("workers", 2)
		appender := &recordingSnapshotAppender{}
		if err := collector.CollectTo(appender); err != nil {
			t.Fatal(err)
		}
		want := snapshotCapacityHint{sampleCount: 2, familyCount: 2}
		if appender.reserveCalls != 1 || appender.capacityHint != want {
			t.Fatalf("counter capacity hint = %#v in %d calls, want %#v once", appender.capacityHint, appender.reserveCalls, want)
		}
	})

	t.Run("labeled", func(t *testing.T) {
		collector := NewLabeledCounterCollector("labeled", nil)
		collector.SetTTL(0)
		collector.Inc("requests_total", "method", "GET", "status", "200")
		collector.Inc("requests_total", "method", "POST", "status", "500")
		appender := &recordingSnapshotAppender{}
		if err := collector.CollectTo(appender); err != nil {
			t.Fatal(err)
		}
		want := snapshotCapacityHint{
			sampleCount:         2,
			familyCount:         1,
			labelCount:          4,
			labelDataBytes:      37,
			maxSampleLabels:     2,
			maxSampleLabelBytes: 19,
		}
		if appender.reserveCalls != 1 || appender.capacityHint != want {
			t.Fatalf("labeled capacity hint = %#v in %d calls, want %#v once", appender.capacityHint, appender.reserveCalls, want)
		}
	})

	t.Run("system", func(t *testing.T) {
		collector := NewSystemMetricsCollector(nil)
		appender := &recordingSnapshotAppender{}
		if err := collector.CollectTo(appender); err != nil {
			t.Fatal(err)
		}
		want := snapshotCapacityHint{sampleCount: 14, familyCount: 14}
		if appender.reserveCalls != 1 || appender.capacityHint != want {
			t.Fatalf("system capacity hint = %#v in %d calls, want %#v once", appender.capacityHint, appender.reserveCalls, want)
		}
	})
}

type allocationPairAppender struct {
	calls int
}

func (a *allocationPairAppender) AppendScalar(string, MetricType, float64, []SnapshotLabel) error {
	a.calls++
	return nil
}

func (*allocationPairAppender) AppendHistogram(string, *dto.Histogram, []SnapshotLabel) error {
	return errors.New("unexpected histogram")
}

func (a *allocationPairAppender) appendScalarPairs(string, MetricType, float64, []string) error {
	a.calls++
	return nil
}

func TestLabeledCounterCollectToPairPathAvoidsPerSeriesAllocations(t *testing.T) {
	const series = 10_000
	collector := NewLabeledCounterCollector("labeled", nil)
	collector.SetTTL(0)
	for i := 0; i < series; i++ {
		collector.Inc("requests_total", "series", string(rune(i+1)))
	}
	appender := &allocationPairAppender{}
	allocs, measured := measuredAllocsPerRun(5, func() {
		appender.calls = 0
		if err := collector.CollectTo(appender); err != nil {
			panic(err)
		}
		if appender.calls != series {
			panic("not all series appended")
		}
	})
	if measured && allocs > 8 {
		t.Fatalf("pair-path CollectTo allocated %.2f times for %d series, want constant allocations", allocs, series)
	}
}

func TestManyLabeledCounterCollectorsPairPathAvoidsAllocations(t *testing.T) {
	collectors := newTask5LabeledCounterCollectors(100, 1_000)
	appender := &allocationPairAppender{}
	allocs, measured := measuredAllocsPerRun(3, func() {
		appender.calls = 0
		for _, collector := range collectors {
			if err := collector.CollectTo(appender); err != nil {
				panic(err)
			}
		}
		if appender.calls != 100_000 {
			panic("not all series appended")
		}
	})
	if measured && allocs > 8 {
		t.Fatalf("100-collector pair-path traversal allocated %.0f times, want constant allocations", allocs)
	}
}

func TestLabeledCounterColdSnapshot100000AllocationBudget(t *testing.T) {
	const series = 100_000
	collector := newTask5LabeledCounterCollector(series)
	var result *snapshot
	allocs, measured := measuredAllocsPerRun(1, func() {
		var err error
		result, err = buildTask5LabeledCounterSnapshot(collector)
		if err != nil {
			panic(err)
		}
	})
	if measured && allocs > 1_024 {
		t.Fatalf("100K cold snapshot allocated %.0f objects, want at most 1024 without per-series transients", allocs)
	}

	result = nil
	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var err error
	result, err = buildTask5LabeledCounterSnapshot(collector)
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 64<<20 {
		t.Fatalf("100K cold snapshot allocated %d bytes, want at most %d", allocated, uint64(64<<20))
	}
	heapGrowth := after.HeapAlloc - before.HeapAlloc
	if heapGrowth > 64<<20 {
		t.Fatalf("100K cold snapshot retained %d additional heap bytes, want at most %d", heapGrowth, uint64(64<<20))
	}
	t.Logf("100K cold snapshot: %.0f allocations, %d allocated bytes, %d retained heap bytes", allocs, allocated, heapGrowth)
	runtime.KeepAlive(result)
}

func TestLabeledCounterSnapshotStringsSurviveSeriesDeletionAndGC(t *testing.T) {
	const series = 1_000
	collector := newTask5LabeledCounterCollector(series)
	result, err := buildTask5LabeledCounterSnapshot(collector)
	if err != nil {
		t.Fatal(err)
	}

	target := series / 2
	targetRoute := "/v1/resources/" + strconv.Itoa(target)
	collector.Delete(
		"requests_total",
		"method", []string{"GET", "POST"}[target%2],
		"route", targetRoute,
		"status", []string{"200", "404", "500"}[target%3],
	)
	collector = nil
	runtime.GC()

	found := false
	for _, label := range result.Labels {
		if label.Name == "route" && label.Value == targetRoute {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("snapshot lost deleted series label %q after GC", targetRoute)
	}
	runtime.KeepAlive(result)
}

func TestSnapshotBuilderRepeatedCollectorHintsAreAmortized(t *testing.T) {
	const totalSeries = 20_000
	single := []*LabeledCounterCollector{newTask5LabeledCounterCollectorRange(0, totalSeries)}
	many := newTask5LabeledCounterCollectors(20, totalSeries/20)
	large := newTask5LabeledCounterCollectors(100, 1_000)

	singleBytes := measureTask5SnapshotBuildBytes(t, single)
	manyBytes := measureTask5SnapshotBuildBytes(t, many)
	if manyBytes > singleBytes*3 {
		t.Fatalf("many-collector build allocated %d bytes versus single-collector %d; want amortized growth within 3x", manyBytes, singleBytes)
	}
	largeBytes := measureTask5SnapshotBuildBytes(t, large)
	if largeBytes > 64<<20 {
		t.Fatalf("100K/100-collector build allocated %d bytes, want at most %d", largeBytes, uint64(64<<20))
	}
	if largeBytes > manyBytes*6 {
		t.Fatalf("100K build allocated %d bytes versus 20K build %d; want at most 6x for 5x series", largeBytes, manyBytes)
	}
	var result *snapshot
	largeAllocs, measured := measuredAllocsPerRun(1, func() {
		var err error
		result, err = buildTask5LabeledCounterSnapshots(large)
		if err != nil {
			panic(err)
		}
	})
	if measured && largeAllocs > 2_048 {
		t.Fatalf("100K/100-collector build allocated %.0f objects, want at most 2048 with geometric growth", largeAllocs)
	}
	t.Logf("snapshot TotalAlloc: 20K one=%d, 20K/20=%d, 100K/100=%d; 100K/100 objects=%.0f", singleBytes, manyBytes, largeBytes, largeAllocs)
	runtime.KeepAlive(result)
}

func newTask5LabeledCounterCollector(series int) *LabeledCounterCollector {
	return newTask5LabeledCounterCollectorRange(0, series)
}

func newTask5LabeledCounterCollectorRange(start, series int) *LabeledCounterCollector {
	collector := NewLabeledCounterCollector("bench", nil)
	collector.SetTTL(0)
	for offset := 0; offset < series; offset++ {
		i := start + offset
		collector.Inc(
			"requests_total",
			"method", []string{"GET", "POST"}[i%2],
			"route", "/v1/resources/"+strconv.Itoa(i),
			"status", []string{"200", "404", "500"}[i%3],
		)
	}
	return collector
}

func newTask5LabeledCounterCollectors(count, seriesPerCollector int) []*LabeledCounterCollector {
	collectors := make([]*LabeledCounterCollector, count)
	for i := range collectors {
		collectors[i] = newTask5LabeledCounterCollectorRange(i*seriesPerCollector, seriesPerCollector)
	}
	return collectors
}

func buildTask5LabeledCounterSnapshot(collector *LabeledCounterCollector) (*snapshot, error) {
	return buildTask5LabeledCounterSnapshots([]*LabeledCounterCollector{collector})
}

func buildTask5LabeledCounterSnapshots(collectors []*LabeledCounterCollector) (*snapshot, error) {
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 0),
		namespace:  "bench",
		subsystem:  "snapshot",
		maxBytes:   128 << 20,
	})
	if err != nil {
		return nil, err
	}
	for _, collector := range collectors {
		if err := collector.CollectTo(builder); err != nil {
			return nil, err
		}
	}
	return builder.Finish()
}

func measureTask5SnapshotBuildBytes(t *testing.T, collectors []*LabeledCounterCollector) uint64 {
	t.Helper()
	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	result, err := buildTask5LabeledCounterSnapshots(collectors)
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(result)
	return after.TotalAlloc - before.TotalAlloc
}

func TestLabeledCounterCollectToPreservesCollisionBucketsAndLabelIdentity(t *testing.T) {
	collector := NewLabeledCounterCollector("labeled", nil)
	first := newLabeledCollectorTestEntry("requests_total", 3, Counter, "status", "200", "route", "/a")
	second := newLabeledCollectorTestEntry("requests_total", 7.5, Counter, "route", "/b", "status", "500")
	collector.values["requests_total"] = map[uint64][]*labeledCounterValue{7: {first, second}}
	collector.seriesCount = 2
	collector.SetTTL(0)

	legacy := normalizeLegacyCollectorMetrics(collector.Collect())
	direct := normalizeCollectorSnapshot(t, collector)
	if !reflect.DeepEqual(direct, legacy) {
		t.Fatalf("collision snapshot = %#v, legacy = %#v", direct, legacy)
	}
}

func TestLabeledCounterSnapshotCapacityHintTracksLifecycle(t *testing.T) {
	collector := NewLabeledCounterCollector("lifecycle", nil)
	collector.SetTTL(0)
	collector.Inc("requests_total", "method", "GET", "route", "/v1")
	collector.Inc("requests_total", "status", "200")
	assertLabeledCounterSnapshotCapacityHint(t, collector, snapshotCapacityHint{
		sampleCount: 2, familyCount: 1, labelCount: 3, labelDataBytes: 26,
		maxSampleLabels: 2, maxSampleLabelBytes: 17,
	})

	collector.Inc("requests_total", "method", "GET", "route", "/v1")
	assertLabeledCounterSnapshotCapacityHint(t, collector, snapshotCapacityHint{
		sampleCount: 2, familyCount: 1, labelCount: 3, labelDataBytes: 26,
		maxSampleLabels: 2, maxSampleLabelBytes: 17,
	})

	collector.Delete("requests_total", "method", "GET", "route", "/v1")
	assertLabeledCounterSnapshotCapacityHint(t, collector, snapshotCapacityHint{
		sampleCount: 1, familyCount: 1, labelCount: 1, labelDataBytes: 9,
		maxSampleLabels: 1, maxSampleLabelBytes: 9,
	})

	collector.Inc("requests_total", "zone", "expired", "kind", "worker")
	setLabeledLastUpdated(t, collector, "requests_total", []string{"zone", "expired", "kind", "worker"}, time.Unix(1, 0))
	collector.SetTTL(time.Second)
	collector.ForceCleanup()
	assertLabeledCounterSnapshotCapacityHint(t, collector, snapshotCapacityHint{
		sampleCount: 1, familyCount: 1, labelCount: 1, labelDataBytes: 9,
		maxSampleLabels: 1, maxSampleLabelBytes: 9,
	})

	collector.SetTTL(0)
	collector.Inc("requests_total", "node", "middle")
	collector.Inc("requests_total", "a", "1", "b", "22", "c", "333")
	setLabeledLastUpdated(t, collector, "requests_total", []string{"status", "200"}, time.Unix(1, 0))
	setLabeledLastUpdated(t, collector, "requests_total", []string{"node", "middle"}, time.Unix(2, 0))
	setLabeledLastUpdated(t, collector, "requests_total", []string{"a", "1", "b", "22", "c", "333"}, time.Unix(3, 0))
	collector.SetMaxSeries(1)
	collector.ForceCleanup()
	assertLabeledCounterSnapshotCapacityHint(t, collector, snapshotCapacityHint{
		sampleCount: 1, familyCount: 1, labelCount: 3, labelDataBytes: 9,
		maxSampleLabels: 3, maxSampleLabelBytes: 9,
	})

	collector.Delete("requests_total", "a", "1", "b", "22", "c", "333")
	assertLabeledCounterSnapshotCapacityHint(t, collector, snapshotCapacityHint{})
}

func TestLabeledCounterSnapshotCapacityHintRemainsConservativeAfterDeletingFormerMax(t *testing.T) {
	collector := NewLabeledCounterCollector("former-max", nil)
	collector.SetTTL(0)
	collector.Inc("requests_total", "alpha", "1111", "beta", "2222", "gamma", "3333", "delta", "4444")
	collector.Inc("requests_total", "route", "/v1", "status", "200")
	collector.Inc("requests_total", "zone", "west")

	collector.Delete("requests_total", "alpha", "1111", "beta", "2222", "gamma", "3333", "delta", "4444")

	want := snapshotCapacityHint{
		sampleCount: 2, familyCount: 1, labelCount: 3, labelDataBytes: 25,
		maxSampleLabels: 3, maxSampleLabelBytes: 25,
	}
	assertLabeledCounterSnapshotCapacityHint(t, collector, want)
	if want.maxSampleLabels > want.labelCount || want.maxSampleLabelBytes > want.labelDataBytes {
		t.Fatalf("conservative maxima exceed totals: %#v", want)
	}
	for _, metric := range collector.Collect() {
		labelBytes := 0
		for name, value := range metric.Labels {
			labelBytes += len(name) + len(value)
		}
		if len(metric.Labels) > want.maxSampleLabels || int64(labelBytes) > want.maxSampleLabelBytes {
			t.Fatalf("capacity hint underestimates remaining metric: hint=%#v metric=%#v", want, metric)
		}
	}
}

func assertLabeledCounterSnapshotCapacityHint(t *testing.T, collector *LabeledCounterCollector, want snapshotCapacityHint) {
	t.Helper()
	collector.mutex.RLock()
	got := collector.snapshotCapacityHintLocked()
	collector.mutex.RUnlock()
	if got != want {
		t.Fatalf("snapshot capacity hint = %#v, want %#v", got, want)
	}
}

func newLabeledCollectorTestEntry(name string, value float64, metricType MetricType, labels ...string) *labeledCounterValue {
	entry := &labeledCounterValue{metricName: name, labelPairs: append([]string(nil), labels...)}
	entry.set(value, metricType)
	entry.lastUpdated.Store(time.Now().UnixNano())
	return entry
}

type failingSnapshotAppender struct {
	err error
}

func (a failingSnapshotAppender) AppendScalar(string, MetricType, float64, []SnapshotLabel) error {
	return a.err
}

func (a failingSnapshotAppender) AppendHistogram(string, *dto.Histogram, []SnapshotLabel) error {
	return a.err
}

func (a failingSnapshotAppender) appendScalarPairs(string, MetricType, float64, []string) error {
	return a.err
}

type panickingSnapshotAppender struct{}

func (panickingSnapshotAppender) AppendScalar(string, MetricType, float64, []SnapshotLabel) error {
	panic("append panic")
}

func (panickingSnapshotAppender) AppendHistogram(string, *dto.Histogram, []SnapshotLabel) error {
	panic("append panic")
}

func (panickingSnapshotAppender) appendScalarPairs(string, MetricType, float64, []string) error {
	panic("append panic")
}

func TestCounterCollectToAppendErrorReleasesReadLock(t *testing.T) {
	collector := NewCounterCollector("counter", nil)
	collector.Inc("requests_total")
	wantErr := errors.New("stop")
	if err := collector.CollectTo(failingSnapshotAppender{err: wantErr}); !errors.Is(err, wantErr) {
		t.Fatalf("CollectTo error = %v, want %v", err, wantErr)
	}
	assertCompletes(t, func() { collector.Set("workers", 2) })
}

func TestCounterCollectToPanicReleasesReadLock(t *testing.T) {
	collector := NewCounterCollector("counter", nil)
	collector.Inc("requests_total")
	assertCollectorPanics(t, func() { _ = collector.CollectTo(panickingSnapshotAppender{}) })
	assertCompletes(t, func() { collector.Set("workers", 2) })
}

func TestLabeledCounterCollectToAppendErrorReleasesReadLockAndRunsCleanup(t *testing.T) {
	limiter := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
	collector := NewLabeledCounterCollector("labeled", nil)
	if err := collector.setSeriesLimiter(limiter); err != nil {
		t.Fatal(err)
	}
	collector.SetTTL(0)
	collector.SetMaxSeries(1)
	collector.Inc("requests_total", "route", "/old")
	collector.Inc("requests_total", "route", "/new")
	setLabeledLastUpdated(t, collector, "requests_total", []string{"route", "/old"}, time.Unix(1, 0))
	setLabeledLastUpdated(t, collector, "requests_total", []string{"route", "/new"}, time.Unix(2, 0))

	wantErr := errors.New("stop")
	if err := collector.CollectTo(failingSnapshotAppender{err: wantErr}); !errors.Is(err, wantErr) {
		t.Fatalf("CollectTo error = %v, want %v", err, wantErr)
	}
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("reserved series after failed snapshot cleanup = %d, want 1", got)
	}
	assertCompletes(t, func() { collector.SetTTL(time.Minute) })
}

func TestLabeledCounterCollectToPanicReleasesReadLockWithoutCleanup(t *testing.T) {
	limiter := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
	collector := NewLabeledCounterCollector("labeled", nil)
	if err := collector.setSeriesLimiter(limiter); err != nil {
		t.Fatal(err)
	}
	collector.SetTTL(0)
	collector.SetMaxSeries(1)
	collector.Inc("requests_total", "route", "/old")
	collector.Inc("requests_total", "route", "/new")

	assertCollectorPanics(t, func() { _ = collector.CollectTo(panickingSnapshotAppender{}) })
	if got := limiter.series.Load(); got != 2 {
		t.Fatalf("reserved series after panic = %d, want 2 because cleanup must not run during unwinding", got)
	}
	assertCompletes(t, func() { collector.SetTTL(time.Minute) })
}

func assertCollectorPanics(t *testing.T, fn func()) {
	t.Helper()
	panicked := false
	func() {
		defer func() {
			panicked = recover() != nil
		}()
		fn()
	}()
	if !panicked {
		t.Fatal("CollectTo did not propagate appender panic")
	}
}

func assertCompletes(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("mutation blocked after CollectTo returned")
	}
}

func TestCollectToAndCollectShareCleanupBehavior(t *testing.T) {
	for _, collectTo := range []bool{false, true} {
		name := "Collect"
		if collectTo {
			name = "CollectTo"
		}
		t.Run(name, func(t *testing.T) {
			limiter := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
			collector := NewLabeledCounterCollector("labeled", nil)
			if err := collector.setSeriesLimiter(limiter); err != nil {
				t.Fatal(err)
			}
			collector.SetTTL(time.Minute)
			collector.Inc("requests_total", "route", "/expired")
			setLabeledLastUpdated(t, collector, "requests_total", []string{"route", "/expired"}, time.Unix(1, 0))

			if collectTo {
				appender := &allocationPairAppender{}
				if err := collector.CollectTo(appender); err != nil {
					t.Fatal(err)
				}
				if appender.calls != 1 {
					t.Fatalf("pre-cleanup snapshot samples = %d, want 1", appender.calls)
				}
			} else if got := len(collector.Collect()); got != 1 {
				t.Fatalf("pre-cleanup legacy samples = %d, want 1", got)
			}
			assertLimiterEmpty(t, limiter)
			if got := len(collector.Collect()); got != 0 {
				t.Fatalf("stored series after cleanup = %d, want 0", got)
			}
		})
	}
}

func TestLabeledCounterCollectToConcurrentExistingUpdates(t *testing.T) {
	collector := NewLabeledCounterCollector("labeled", nil)
	collector.SetTTL(0)
	for worker := 0; worker < 4; worker++ {
		collector.Inc("requests_total", "worker", string(rune('a'+worker)))
	}

	start := make(chan struct{})
	var workers sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		worker := worker
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			label := string(rune('a' + worker))
			for i := 0; i < 2_000; i++ {
				collector.Inc("requests_total", "worker", label)
			}
		}()
	}
	close(start)
	for i := 0; i < 100; i++ {
		builder, err := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Now(), namespace: "task", subsystem: "five"})
		if err != nil {
			t.Fatal(err)
		}
		if err := collector.CollectTo(builder); err != nil {
			t.Fatal(err)
		}
		snapshot, err := builder.Finish()
		if err != nil {
			t.Fatal(err)
		}
		for familyIndex, family := range snapshot.Families {
			if family.Name != "task_five_requests_total" || family.MetricType != Counter {
				t.Fatalf("family %d = %#v", familyIndex, family)
			}
			for sampleIndex := family.SampleStart; sampleIndex < family.SampleStart+family.SampleCount; sampleIndex++ {
				sample := snapshot.Samples[sampleIndex]
				if math.IsNaN(sample.Value) || math.IsInf(sample.Value, 0) || sample.LabelCount != 1 {
					t.Fatalf("invalid concurrent sample = %#v", sample)
				}
			}
		}
	}
	workers.Wait()
}

func TestSystemMetricsCollectToMatchesLegacyFamilyTypes(t *testing.T) {
	collector := NewSystemMetricsCollector(nil)
	legacy := normalizeLegacyCollectorMetrics(collector.Collect())
	direct := normalizeCollectorSnapshot(t, collector)

	legacyFamilies := normalizedFamilyTypes(t, legacy)
	directFamilies := normalizedFamilyTypes(t, direct)
	if !reflect.DeepEqual(directFamilies, legacyFamilies) {
		t.Fatalf("direct family types = %#v, legacy = %#v", directFamilies, legacyFamilies)
	}
	if len(legacy) < 14 || len(legacy) > 16 {
		t.Fatalf("system metric count = %d, want 14 required metrics plus optional RSS/FD", len(legacy))
	}
	legacyMetrics := collector.Collect()
	for i := 1; i < len(legacyMetrics); i++ {
		if !legacyMetrics[i].Timestamp.Equal(legacyMetrics[0].Timestamp) {
			t.Fatalf("legacy timestamps differ: %v and %v", legacyMetrics[0].Timestamp, legacyMetrics[i].Timestamp)
		}
	}
}

func normalizedFamilyTypes(t *testing.T, samples []normalizedCollectorSample) map[string]MetricType {
	t.Helper()
	families := make(map[string]MetricType, len(samples))
	for _, sample := range samples {
		if previous, exists := families[sample.name]; exists {
			t.Fatalf("duplicate system metric %q with types %v and %v", sample.name, previous, sample.metricType)
		}
		families[sample.name] = sample.metricType
	}
	return families
}
