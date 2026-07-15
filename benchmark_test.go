package monitor

import (
	"strconv"
	"testing"
	"time"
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

func BenchmarkConvertToTimeSeries1000Metrics(b *testing.B) {
	mgr, err := NewManager(Config{
		Namespace:   "bench",
		Subsystem:   "test",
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
	impl := mgr.(*managerImpl)
	metrics := make([]Metric, 0, 1000)
	now := time.Now()
	for i := 0; i < 1000; i++ {
		metrics = append(metrics, Metric{
			Name:  "requests_total",
			Value: float64(i),
			Labels: map[string]string{
				"route":  "/v1/" + strconv.Itoa(i),
				"status": "200",
			},
			MetricType: Counter,
			Timestamp:  now,
		})
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = impl.convertToTimeSeries(metrics)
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
