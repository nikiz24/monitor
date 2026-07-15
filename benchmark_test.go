package monitor

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/eryajf/promwrite"
)

var benchmarkLabeledSnapshotSink *snapshot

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
