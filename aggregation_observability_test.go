package monitor

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testAggregationGenerations   = "monitor_aggregation_generations_total"
	testAggregationSourceResults = "monitor_aggregation_source_results_total"
	testAggregationSources       = "monitor_aggregation_sources"
	testAggregationDuration      = "monitor_aggregation_duration_seconds"
)

func TestAggregationPartialSelfMetricsAreVisibleInNextGeneration(t *testing.T) {
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		return emit(SourceSnapshotResult{
			Source: SourceDescriptor{SourceID: "worker-1"},
			Err:    errors.New("worker unavailable"),
		})
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation: &AggregationConfig{
			Providers:        []SnapshotProvider{provider},
			SnapshotCacheTTL: time.Hour,
		},
	})
	defer manager.Stop()

	first, err := manager.snapshotCache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}
	manager.snapshotCache.expire(first.generation)
	second, err := manager.snapshotCache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}

	assertAggregationSeriesValue(t, second.snapshot, testAggregationGenerations, map[string]string{"result": "success"}, 0)
	assertAggregationSeriesValue(t, second.snapshot, testAggregationGenerations, map[string]string{"result": "partial"}, 1)
	assertAggregationSeriesValue(t, second.snapshot, testAggregationGenerations, map[string]string{"result": "failure"}, 0)
	assertAggregationSeriesValue(t, second.snapshot, testAggregationSourceResults, map[string]string{"result": "success"}, 1)
	assertAggregationSeriesValue(t, second.snapshot, testAggregationSourceResults, map[string]string{"result": "failure"}, 1)
	assertAggregationSeriesValue(t, second.snapshot, testAggregationSources, map[string]string{"result": "success"}, 1)
	assertAggregationSeriesValue(t, second.snapshot, testAggregationSources, map[string]string{"result": "failure"}, 1)
	if duration := aggregationSeriesValue(t, second.snapshot, testAggregationDuration, nil); duration < 0 {
		t.Fatalf("aggregation duration = %g, want non-negative", duration)
	}
}

func TestAggregationFatalAttemptDoesNotChangePublishedSourceMetrics(t *testing.T) {
	var fatal atomic.Bool
	providerErr := errors.New("provider fatal")
	worker := aggregationTestRegistrySnapshot(t, "worker", "jobs", time.Unix(2, 0), func(SnapshotAppender) error { return nil })
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		if fatal.Load() {
			return providerErr
		}
		return emit(SourceSnapshotResult{
			Source:   SourceDescriptor{SourceID: "worker-1", ServiceName: "worker", InstanceIP: "192.0.2.2"},
			Snapshot: worker,
		})
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation: &AggregationConfig{
			Providers:        []SnapshotProvider{provider},
			SnapshotCacheTTL: time.Hour,
		},
	})
	defer manager.Stop()

	first, err := manager.snapshotCache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}
	manager.snapshotCache.expire(first.generation)
	fatal.Store(true)
	if failed, err := manager.snapshotCache.Get(context.Background(), cachePush); failed != nil || !errors.Is(err, providerErr) {
		t.Fatalf("fatal generation = %#v/%v, want nil/provider fatal", failed, err)
	}
	fatalDurationNanos := manager.internal.aggregationDurationNanos.Load()
	if fatalDurationNanos == 0 {
		t.Fatal("fatal generation did not record aggregation duration")
	}
	fatal.Store(false)
	third, err := manager.snapshotCache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}

	assertAggregationSeriesValue(t, third.snapshot, testAggregationGenerations, map[string]string{"result": "success"}, 1)
	assertAggregationSeriesValue(t, third.snapshot, testAggregationGenerations, map[string]string{"result": "partial"}, 0)
	assertAggregationSeriesValue(t, third.snapshot, testAggregationGenerations, map[string]string{"result": "failure"}, 1)
	assertAggregationSeriesValue(t, third.snapshot, testAggregationSourceResults, map[string]string{"result": "success"}, 2)
	assertAggregationSeriesValue(t, third.snapshot, testAggregationSourceResults, map[string]string{"result": "failure"}, 0)
	assertAggregationSeriesValue(t, third.snapshot, testAggregationSources, map[string]string{"result": "success"}, 2)
	assertAggregationSeriesValue(t, third.snapshot, testAggregationSources, map[string]string{"result": "failure"}, 0)
	assertAggregationSeriesValue(t, third.snapshot, testAggregationDuration, nil,
		float64(fatalDurationNanos)/float64(time.Second))
}

func TestAggregationSelfMetricFamiliesAreModeScoped(t *testing.T) {
	for _, aggregationName := range []string{
		testAggregationGenerations,
		testAggregationSourceResults,
		testAggregationSources,
		testAggregationDuration,
	} {
		for _, legacyName := range internalMetricFamilyNames {
			if aggregationName == legacyName {
				t.Fatalf("aggregation-only family %q entered legacy internalMetricFamilyNames", aggregationName)
			}
		}
	}

	t.Run("aggregation nil exporter allows business family", func(t *testing.T) {
		manager := newAggregationManagerForTest(t, Config{
			PrometheusExporter: &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"},
		})
		defer manager.Stop()
		manager.RegisterCollector(snapshotStaticCollector{name: "business", collectTo: func(app SnapshotAppender) error {
			return app.AppendScalar(testAggregationGenerations, Counter, 7, []SnapshotLabel{{Name: "business_result", Value: "ok"}})
		}})

		built, err := manager.buildSnapshotUnrecorded(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		assertAggregationSeriesValue(t, built, testAggregationGenerations, map[string]string{"business_result": "ok"}, 7)
	})

	t.Run("aggregation nil legacy push allows business family", func(t *testing.T) {
		manager := newAggregationManagerForTest(t, Config{
			RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		})
		defer manager.Stop()
		manager.RegisterCollector(snapshotStaticCollector{name: "business", collectTo: func(app SnapshotAppender) error {
			return app.AppendScalar(testAggregationSources, Gauge, 7, []SnapshotLabel{{Name: "business_result", Value: "ok"}})
		}})

		built, err := manager.buildLegacyRemoteWriteSnapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		assertAggregationSeriesValue(t, built, testAggregationSources, map[string]string{"business_result": "ok"}, 7)
	})

	t.Run("transport active aggregation reserves local family", func(t *testing.T) {
		manager := newAggregationManagerForTest(t, Config{
			RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
			Aggregation:    &AggregationConfig{},
		})
		defer manager.Stop()
		manager.RegisterCollector(snapshotStaticCollector{name: "collision", collectTo: func(app SnapshotAppender) error {
			return app.AppendScalar(testAggregationGenerations, Counter, 7, nil)
		}})

		if built, err := manager.snapshotCache.Get(context.Background(), cachePush); built != nil || !errors.Is(err, ErrReservedMetricName) {
			t.Fatalf("aggregation family collision = %#v/%v, want ErrReservedMetricName", built, err)
		}
	})

	for _, test := range []struct {
		name       string
		familyName string
	}{
		{name: "provider FQName exact base alias", familyName: "generations_total"},
		{name: "provider FQName histogram derived alias", familyName: "sources_bucket"},
	} {
		t.Run(test.name, func(t *testing.T) {
			injected := aggregationTestRegistrySnapshot(t, "local", "api_monitor_aggregation", time.Unix(2, 0), func(app SnapshotAppender) error {
				return app.AppendScalar(test.familyName, Gauge, 7, nil)
			})
			provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
				return emit(SourceSnapshotResult{
					Source:   SourceDescriptor{SourceID: "worker-1", ServiceName: "worker", InstanceIP: "192.0.2.2"},
					Snapshot: injected,
				})
			}}
			manager := newAggregationManagerForTest(t, Config{
				RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
				Aggregation:    &AggregationConfig{Providers: []SnapshotProvider{provider}},
			})
			defer manager.Stop()

			if built, err := manager.snapshotCache.Get(context.Background(), cachePush); built != nil || !errors.Is(err, ErrReservedMetricName) {
				t.Fatalf("aggregation provider alias = %#v/%v, want ErrReservedMetricName", built, err)
			}
		})
	}

	t.Run("public registry remains business only", func(t *testing.T) {
		manager := newAggregationManagerForTest(t, Config{
			RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
			Aggregation:    &AggregationConfig{},
		})
		defer manager.Stop()

		value, err := manager.GatherRegistrySnapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := aggregationRegistryFamilyNames(value); len(got) != 0 {
			t.Fatalf("public registry families = %v, want business only", got)
		}
	})
}

func assertAggregationSeriesValue(t *testing.T, built *snapshot, baseName string, wantLabels map[string]string, want float64) {
	t.Helper()
	if got := aggregationSeriesValue(t, built, baseName, wantLabels); got != want {
		t.Fatalf("%s%v = %g, want %g", baseName, wantLabels, got, want)
	}
}

func aggregationSeriesValue(t *testing.T, built *snapshot, baseName string, wantLabels map[string]string) float64 {
	t.Helper()
	familyName := "local_api_" + baseName
	for _, family := range built.Families {
		if family.Name != familyName {
			continue
		}
		for index := int(family.SampleStart); index < int(family.SampleStart+family.SampleCount); index++ {
			sample := built.Samples[index]
			labels := aggregationPublishedLabels(built, sample)
			var gotLabels map[string]string
			for _, label := range labels {
				if label.Name == "_instance_" || label.Name == "_target_" || label.Name == "instance" {
					continue
				}
				if gotLabels == nil {
					gotLabels = make(map[string]string, len(labels))
				}
				gotLabels[label.Name] = label.Value
			}
			if reflect.DeepEqual(gotLabels, wantLabels) {
				return sample.Value
			}
		}
	}
	t.Fatalf("series %s%v not found", familyName, wantLabels)
	return 0
}
