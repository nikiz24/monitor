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

func BenchmarkLabeledCounterSetExistingSeries(b *testing.B) {
	collector := NewLabeledCounterCollector("bench", nil)
	collector.Set("temperature", 1.5, "room", "lab")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		collector.Set("temperature", float64(i), "room", "lab")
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

func benchmarkRangeRemoteSeries(b *testing.B, count int) {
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
