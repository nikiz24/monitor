package monitor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eryajf/promwrite"
)

var benchmarkLabeledSnapshotSink *snapshot
var benchmarkAggregationSnapshotSink *snapshot

func BenchmarkAggregation100000Series(b *testing.B) {
	for _, sourceCount := range []int{100, 500} {
		b.Run(strconv.Itoa(sourceCount)+"_sources", func(b *testing.B) {
			benchmarkAggregationRunner(b, 100_000, sourceCount, 128<<20)
		})
	}
}

func BenchmarkAggregation1000000Series500Sources(b *testing.B) {
	benchmarkAggregationRunner(b, 1_000_000, 500, 1<<30)
}

func benchmarkAggregationRunner(b *testing.B, seriesCount, sourceCount int, maxSnapshotBytes int64) {
	b.Helper()
	runner, local, fixtureBytes := newAggregationBenchmarkFixture(b, seriesCount, sourceCount, maxSnapshotBytes)

	b.ReportAllocs()
	b.ResetTimer()
	var result *aggregationBuildResult
	for range b.N {
		var err error
		result, err = runner.run(context.Background(), local)
		if err != nil {
			b.Fatal(err)
		}
		benchmarkAggregationSnapshotSink = result.Snapshot
	}
	b.StopTimer()

	if result == nil || result.Snapshot == nil {
		b.Fatal("aggregation runner returned no snapshot")
	}
	if got := len(result.Snapshot.Samples); got != seriesCount {
		b.Fatalf("samples = %d, want %d", got, seriesCount)
	}
	if got := len(result.Snapshot.SourceLabelSets); got != sourceCount {
		b.Fatalf("source label sets = %d, want %d", got, sourceCount)
	}
	if got, want := len(result.Snapshot.SourceLabels), sourceCount*5; got != want {
		b.Fatalf("source labels = %d, want %d", got, want)
	}
	for sourceIndex, labelSet := range result.Snapshot.SourceLabelSets {
		if labelSet.LabelCount != 5 {
			b.Fatalf("source label set %d has %d labels, want 5", sourceIndex, labelSet.LabelCount)
		}
	}
	if result.Partial || result.SucceededSources != int64(sourceCount) || result.FailedSources != 0 {
		b.Fatalf("source result = %+v, want %d successes", result, sourceCount)
	}
	b.ReportMetric(float64(sourceCount), "sources")
	b.ReportMetric(float64(seriesCount), "series")
	b.ReportMetric(float64(result.Snapshot.EstimatedBytes), "canonical_B")
	b.ReportMetric(float64(fixtureBytes), "fixture_B")
	b.ReportMetric(float64(seriesCount)*float64(b.N)/b.Elapsed().Seconds(), "series/s")
}

type aggregationBenchmarkProvider struct {
	results []SourceSnapshotResult
}

func (*aggregationBenchmarkProvider) Name() string { return "ordered-sources" }

func (p *aggregationBenchmarkProvider) GatherSnapshots(ctx context.Context, emit SnapshotEmitFunc) error {
	for _, result := range p.results {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err := emit(result); err != nil {
			return err
		}
	}
	return context.Cause(ctx)
}

func newAggregationBenchmarkFixture(b *testing.B, seriesCount, sourceCount int, maxSnapshotBytes int64) (*aggregationRunner, SourceSnapshotResult, int64) {
	b.Helper()
	if sourceCount < 2 || seriesCount <= 0 || seriesCount%sourceCount != 0 {
		b.Fatalf("series/source topology = %d/%d, want at least two sources and exact division", seriesCount, sourceCount)
	}
	seriesPerSource := seriesCount / sourceCount
	if seriesPerSource%2 != 0 {
		b.Fatalf("series per source = %d, want an even Gauge/Counter split", seriesPerSource)
	}

	seriesLabels := make([]string, seriesPerSource/2)
	for index := range seriesLabels {
		seriesLabels[index] = strconv.Itoa(index)
	}
	results := make([]SourceSnapshotResult, sourceCount)
	var fixtureBytes int64
	for sourceIndex := range results {
		value := aggregationBenchmarkRegistrySnapshot(b, seriesPerSource, seriesLabels)
		fixtureBytes += value.snapshot.EstimatedBytes
		results[sourceIndex] = SourceSnapshotResult{
			Source:   aggregationBenchmarkSource(sourceIndex),
			Snapshot: value,
		}
	}

	provider := &aggregationBenchmarkProvider{results: results[1:]}
	config := DefaultAggregationConfig()
	config.Providers = []SnapshotProvider{provider}
	config.GatherTimeout = 10 * time.Minute
	config.Limits.MaxSources = int64(sourceCount)
	config.Limits.MaxSeries = int64(seriesCount)
	config.Limits.MaxExpandedSeries = int64(seriesCount)
	config.Limits.MaxSnapshotBytes = maxSnapshotBytes
	runner, err := newAggregationRunner(config)
	if err != nil {
		b.Fatal(err)
	}
	return runner, results[0], fixtureBytes
}

func aggregationBenchmarkRegistrySnapshot(b *testing.B, seriesPerSource int, seriesLabels []string) *RegistrySnapshot {
	b.Helper()
	capturedAt := time.Unix(1, 0)
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:       capturedAt,
		namespace:        "benchmark",
		subsystem:        "aggregation",
		maxSeries:        seriesPerSource,
		unqualifiedNames: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	var appender SnapshotAppender = builder
	labels := []SnapshotLabel{{Name: "series"}}
	for index, value := range seriesLabels {
		labels[0].Value = value
		if err := appender.AppendScalar("active", Gauge, float64(index), labels); err != nil {
			b.Fatal(err)
		}
	}
	for index, value := range seriesLabels {
		labels[0].Value = value
		if err := appender.AppendScalar("requests_total", Counter, float64(index), labels); err != nil {
			b.Fatal(err)
		}
	}
	canonical, err := builder.Finish()
	if err != nil {
		b.Fatal(err)
	}
	return &RegistrySnapshot{
		SchemaVersion: RegistrySnapshotSchemaVersionV1,
		CapturedAt:    capturedAt,
		Namespace:     "benchmark",
		Subsystem:     "aggregation",
		snapshot:      canonical,
	}
}

func aggregationBenchmarkSource(index int) SourceDescriptor {
	return SourceDescriptor{
		SourceID:    "source-" + strconv.Itoa(index),
		ServiceName: "aggregation-benchmark",
		InstanceIP: "192.0." + strconv.Itoa(index/250) + "." +
			strconv.Itoa(index%250+1),
		CustomLabels: map[string]string{
			"environment": "benchmark",
			"region":      "test",
		},
	}
}

func BenchmarkSnapshotBuild100KCanonical(b *testing.B) {
	manager, _ := newTask12ExporterManager100000Series(b, 128<<20)
	b.Cleanup(manager.Stop)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		built, err := manager.buildSnapshotUnrecorded(context.Background())
		if err != nil {
			b.Fatal(err)
		}
		if got, want := len(built.Samples), task12SeriesCount+internalMetricSeriesCount; got != want {
			b.Fatalf("snapshot series = %d, want %d", got, want)
		}
		benchmarkLabeledSnapshotSink = built
	}
	b.StopTimer()
	b.ReportMetric(float64(benchmarkLabeledSnapshotSink.EstimatedBytes), "canonical_B")
}

func BenchmarkSnapshot100000Series(b *testing.B) {
	manager, _ := newTask12ExporterManager100000Series(b, 128<<20)
	b.Cleanup(manager.Stop)

	b.Run("CanonicalColdBuild", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			built, err := manager.buildSnapshotUnrecorded(context.Background())
			if err != nil {
				b.Fatal(err)
			}
			if got, want := len(built.Samples), 100_000+internalMetricSeriesCount; got != want {
				b.Fatalf("snapshot series = %d, want %d", got, want)
			}
			benchmarkLabeledSnapshotSink = built
		}
		b.StopTimer()
		b.ReportMetric(float64(benchmarkLabeledSnapshotSink.EstimatedBytes), "canonical_B")
	})

	cold, err := manager.buildSnapshotUnrecorded(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	plan, err := planExposition(cold, manager.exporterConfig.MaxSnapshotBytes)
	if err != nil {
		b.Fatal(err)
	}
	if err := encodeExposition(cold, manager.exporterConfig.MaxSnapshotBytes); err != nil {
		b.Fatal(err)
	}
	identityBytes := len(cold.textPayload)
	gzipBytes := len(cold.gzipPayload)
	actualRetainedBytes := cold.EstimatedBytes + int64(cap(cold.textPayload)) + int64(cap(cold.gzipPayload))
	cold.textPayload = nil
	cold.gzipPayload = nil

	b.Run("ExpositionIdentityAndGzipFromColdSnapshot", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			cold.textPayload = nil
			cold.gzipPayload = nil
			if err := encodeExposition(cold, manager.exporterConfig.MaxSnapshotBytes); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		benchmarkLabeledSnapshotSink = cold
		b.ReportMetric(float64(identityBytes), "identity_B")
		b.ReportMetric(float64(gzipBytes), "gzip_B")
		b.ReportMetric(float64(actualRetainedBytes), "actual_retained_B")
		b.ReportMetric(float64(plan.requiredBytes), "planned_peak_B")
	})

	// B/op is cumulative allocation across the build and encode phases. The
	// planned_peak_B metric below, not B/op, is the bound on live memory.
	b.Run("BuildPlusEncodeTotalAlloc", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			built, err := manager.buildSnapshotUnrecorded(context.Background())
			if err != nil {
				b.Fatal(err)
			}
			if err := encodeExposition(built, manager.exporterConfig.MaxSnapshotBytes); err != nil {
				b.Fatal(err)
			}
			benchmarkLabeledSnapshotSink = built
		}
		b.StopTimer()
		b.ReportMetric(float64(plan.requiredBytes), "planned_peak_B")
	})
}

func BenchmarkCachedExporter100000Series(b *testing.B) {
	manager, _ := newTask12ExporterManager100000Series(b, 128<<20)
	b.Cleanup(manager.Stop)
	cold, err := manager.buildSnapshotUnrecorded(context.Background())
	if err != nil {
		b.Fatal(err)
	}

	var collectorCalls atomic.Int64
	var protocolEncodes atomic.Int64
	var cacheHits atomic.Int64
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		collectorCalls.Add(1)
		protocolEncodes.Add(1)
		if err := encodeExposition(cold, 128<<20); err != nil {
			return nil, err
		}
		return cold, nil
	})
	b.Cleanup(cache.Close)
	cache.onRequest = func(_ cacheConsumer, result cacheResult) {
		if result == cacheHit {
			cacheHits.Add(1)
		}
	}

	warmPayload, releaseWarm, err := cache.AcquirePayload(context.Background(), true)
	if err != nil {
		b.Fatal(err)
	}
	releaseWarm()
	if collectorCalls.Load() != 1 || protocolEncodes.Load() != 1 {
		b.Fatalf("warm collector/encode calls = %d/%d, want 1/1", collectorCalls.Load(), protocolEncodes.Load())
	}
	cacheHits.Store(0)

	exporter := &exporterServer{
		config:    PrometheusExporterConfig{Path: "/metrics"},
		cache:     cache,
		semaphore: make(chan struct{}, 4),
	}
	request := httptest.NewRequest(http.MethodGet, "http://example.test/metrics", nil)
	request.Header.Set("Accept-Encoding", "gzip")

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		recorder := httptest.NewRecorder()
		exporter.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Encoding") != "gzip" {
			b.Fatalf("cached response = %d/%q", recorder.Code, recorder.Header().Get("Content-Encoding"))
		}
	}
	b.StopTimer()
	if got := collectorCalls.Load(); got != 1 {
		b.Fatalf("cached scrapes called collector %d times, want only the warm build", got)
	}
	if got := protocolEncodes.Load(); got != 1 {
		b.Fatalf("cached scrapes encoded protocols %d times, want only the warm encode", got)
	}
	if got := cacheHits.Load(); got != int64(b.N) {
		b.Fatalf("cache hits = %d, want %d", got, b.N)
	}
	b.ReportMetric(float64(len(warmPayload)), "response_B")
	b.ReportMetric(float64(cacheHits.Load())/float64(b.N), "cache_hits/op")
	b.ReportMetric(float64(collectorCalls.Load()), "collector_calls_total")
	b.ReportMetric(float64(protocolEncodes.Load()), "protocol_encodes_total")
}

func BenchmarkLabeledCounterIncExistingSeries(b *testing.B) {
	collector := NewLabeledCounterCollector("bench", nil)
	collector.Inc("requests", "method", "GET", "status", "200")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		collector.Inc("requests", "method", "GET", "status", "200")
	}
}

func BenchmarkLabeledCounterUnsortedExisting(b *testing.B) {
	for _, n := range []int{2, 8, 9, 16, 29} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			c := NewLabeledCounterCollector("bench", nil)
			_, reverse := testLabelOrders(n)
			c.Inc("events", reverse...)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				c.Inc("events", reverse...)
			}
		})
	}
}

func BenchmarkLabeledCounterSetExistingSeries(b *testing.B) {
	collector := NewLabeledCounterCollector("bench", nil)
	collector.Set("temperature", 1.5, "room", "lab")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		collector.Set("temperature", float64(i), "room", "lab")
	}
}

func BenchmarkLabeledCounterEvictOne100000Series(b *testing.B) {
	c := NewLabeledCounterCollector("bench", nil)
	c.SetMaxSeries(100_000)
	for i := range 100_000 {
		c.Inc("events_total", "route", strconv.Itoa(i))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		c.Inc("events_total", "route", strconv.Itoa(100_000+i))
		c.ForceCleanup()
	}
}

func BenchmarkLabeledCounterExpire100000Series(b *testing.B) {
	for _, expired := range []int{80_000, 100_000} {
		b.Run(strconv.Itoa(expired), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				b.StopTimer()
				c := NewLabeledCounterCollector("bench", nil)
				c.SetMaxSeries(50_000)
				c.SetTTL(time.Hour)
				for i := range expired {
					c.Inc("expired", "route", strconv.Itoa(i))
				}
				for _, bucket := range c.values["expired"] {
					for _, v := range bucket {
						v.lastUpdated.Store(0)
					}
				}
				for i := expired; i < 100_000; i++ {
					c.Inc("live", "route", strconv.Itoa(i))
				}
				b.StartTimer()
				c.ForceCleanup()
				b.StopTimer()
				if c.seriesCount != 100_000-expired {
					b.Fatalf("remaining series = %d", c.seriesCount)
				}
			}
		})
	}
}

func BenchmarkLabeledCounterDelete100000Series(b *testing.B) {
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		collector := newTask5LabeledCounterCollector(100_000)
		b.StartTimer()
		collector.Delete(
			"requests_total",
			"method", "POST",
			"route", "/v1/resources/99999",
			"status", "200",
		)
		b.StopTimer()
		if got := collector.valueCountLocked(); got != 99_999 {
			b.Fatalf("series after delete = %d, want 99999", got)
		}
	}
}

func BenchmarkLabeledCounterCollect1000Series(b *testing.B) {
	collector := NewLabeledCounterCollector("bench", nil)
	collector.SetTTL(0)
	for i := 0; i < 1000; i++ {
		collector.Inc("requests", "route", "/v1/"+strconv.Itoa(i), "status", "200")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = collector.Collect()
	}
}

func BenchmarkLabeledCounterColdSnapshot100000Series(b *testing.B) {
	collector := newTask5LabeledCounterCollector(100_000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var err error
		benchmarkLabeledSnapshotSink, err = buildTask5LabeledCounterSnapshot(collector)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLabeledCounterColdSnapshot100000SeriesManyCollectors(b *testing.B) {
	collectors := newTask5LabeledCounterCollectors(100, 1_000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var err error
		benchmarkLabeledSnapshotSink, err = buildTask5LabeledCounterSnapshots(collectors)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLabeledCounterCollectToDiscard100000Series(b *testing.B) {
	collector := newTask5LabeledCounterCollector(100_000)
	appender := &allocationPairAppender{}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		appender.calls = 0
		if err := collector.CollectTo(appender); err != nil {
			b.Fatal(err)
		}
		if appender.calls != 100_000 {
			b.Fatalf("appended %d samples, want 100000", appender.calls)
		}
	}
}

func BenchmarkHistogramObserveExisting(b *testing.B) {
	collector := NewHistogramCollector("bench", nil)
	collector.RegisterHistogram("latency", []float64{1, 2, 5, 10, 20, 50, 100})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		collector.Observe("latency", float64(i%200))
	}
}

func benchmarkHistogramObserveSharedWriters(b *testing.B, writers int) {
	collector := NewHistogramCollector("bench", nil)
	collector.RegisterHistogram("latency", []float64{1, 2, 5, 10, 20, 50, 100})

	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for worker := 0; worker < writers; worker++ {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()
			for i := offset; i < b.N; i += writers {
				collector.Observe("latency", float64(i%200))
			}
		}(worker)
	}
	wg.Wait()
}

func benchmarkHistogramObserveDistributedWriters(b *testing.B, writers int) {
	collector := NewHistogramCollector("bench", nil)
	names := make([]string, writers)
	for worker := 0; worker < writers; worker++ {
		names[worker] = "latency_" + strconv.Itoa(worker)
		collector.RegisterHistogram(names[worker], []float64{1, 2, 5, 10, 20, 50, 100})
	}

	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for worker := 0; worker < writers; worker++ {
		wg.Add(1)
		go func(offset int, name string) {
			defer wg.Done()
			for i := offset; i < b.N; i += writers {
				collector.Observe(name, float64(i%200))
			}
		}(worker, names[worker])
	}
	wg.Wait()
}

func BenchmarkHistogramObserveSharedWriters1(b *testing.B) {
	benchmarkHistogramObserveSharedWriters(b, 1)
}

func BenchmarkHistogramObserveSharedWriters2(b *testing.B) {
	benchmarkHistogramObserveSharedWriters(b, 2)
}

func BenchmarkHistogramObserveSharedWriters4(b *testing.B) {
	benchmarkHistogramObserveSharedWriters(b, 4)
}

func BenchmarkHistogramObserveSharedWriters8(b *testing.B) {
	benchmarkHistogramObserveSharedWriters(b, 8)
}

func BenchmarkHistogramObserveSharedWriters16(b *testing.B) {
	benchmarkHistogramObserveSharedWriters(b, 16)
}

func BenchmarkHistogramObserveDistributedWriters1(b *testing.B) {
	benchmarkHistogramObserveDistributedWriters(b, 1)
}

func BenchmarkHistogramObserveDistributedWriters2(b *testing.B) {
	benchmarkHistogramObserveDistributedWriters(b, 2)
}

func BenchmarkHistogramObserveDistributedWriters4(b *testing.B) {
	benchmarkHistogramObserveDistributedWriters(b, 4)
}

func BenchmarkHistogramObserveDistributedWriters8(b *testing.B) {
	benchmarkHistogramObserveDistributedWriters(b, 8)
}

func BenchmarkHistogramObserveDistributedWriters16(b *testing.B) {
	benchmarkHistogramObserveDistributedWriters(b, 16)
}

func BenchmarkRangeRemoteSeries1000Metrics(b *testing.B) {
	benchmarkRangeRemoteSeries(b, 1_000)
}

func BenchmarkRangeRemoteSeries100000Metrics(b *testing.B) {
	benchmarkRangeRemoteSeries(b, 100_000)
}

func benchmarkRemoteSnapshot(b *testing.B, count int) *snapshot {
	b.Helper()
	commonLabels, err := exportedCommonLabels(Config{
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
		CustomLabels: map[string]string{
			"env":    "test",
			"region": "local",
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Now(),
		namespace:    "bench",
		subsystem:    "test",
		commonLabels: commonLabels,
	})
	if err != nil {
		b.Fatal(err)
	}
	for index := 0; index < count; index++ {
		if err := builder.AppendScalar("requests_total", Counter, float64(index), []SnapshotLabel{
			{Name: "route", Value: "/v1/" + strconv.Itoa(index)},
			{Name: "status", Value: "200"},
		}); err != nil {
			b.Fatal(err)
		}
	}
	snapshot, err := builder.Finish()
	if err != nil {
		b.Fatal(err)
	}

	return snapshot
}

// Include protobuf encoding and compression, but exclude network latency.
func BenchmarkRemoteWriteBatched100000Metrics(b *testing.B) {
	benchmarkRemoteWrite(b, benchmarkRemoteSnapshot(b, 100_000), &PrometheusExporterConfig{RemoteWriteBatchSeries: 10_000})
}

func BenchmarkRemoteWriteWideTail(b *testing.B) {
	common, err := exportedCommonLabels(validationTestConfig())
	if err != nil {
		b.Fatal(err)
	}
	builder, err := newSnapshotBuilder(snapshotBuildConfig{namespace: "m", subsystem: "s", commonLabels: common, capturedAt: time.Unix(123, 0)})
	if err != nil {
		b.Fatal(err)
	}
	for i := range 31 {
		if err := builder.AppendScalar("a"+strconv.Itoa(i), Gauge, float64(i), nil); err != nil {
			b.Fatal(err)
		}
	}
	labels := make([]SnapshotLabel, 28)
	for j := range labels {
		labels[j] = SnapshotLabel{Name: "l" + strconv.Itoa(j), Value: "v"}
	}
	if err := builder.AppendScalar("z", Gauge, 4, labels); err != nil {
		b.Fatal(err)
	}
	snapshot, err := builder.Finish()
	if err != nil {
		b.Fatal(err)
	}
	benchmarkRemoteWrite(b, snapshot, nil)
}

func benchmarkRemoteWrite(b *testing.B, snapshot *snapshot, config *PrometheusExporterConfig) {
	b.Helper()
	client := promwrite.NewClient("http://example.invalid/write", promwrite.HttpClient(&http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			req.Body.Close()
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
		}),
	}))
	manager := &managerImpl{client: client, internal: &internalMetrics{}, exporterConfig: config}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := manager.writeSnapshot(context.Background(), snapshot); err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkRangeRemoteSeries(b *testing.B, count int) {
	snapshot := benchmarkRemoteSnapshot(b, count)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := rangeRemoteSeries(snapshot, func(promwrite.TimeSeries) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGlobalIncrementCounter(b *testing.B) {
	Shutdown()
	if err := Init(Config{
		Namespace:           "bench",
		Subsystem:           "test",
		ServiceName:         "svc",
		InstanceIP:          "127.0.0.1",
		RemoteWriteInterval: time.Hour,
	}); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(Shutdown)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		IncrementCounter("requests_total")
	}
}
