package monitor

import (
	"errors"
	"sync"
	"testing"
)

func TestPushOnlyPublicAPIsAllowRawInternalFamiliesAndRemoteWrite(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	Shutdown()
	t.Cleanup(Shutdown)

	config := validationTestConfig()
	config.RemoteWriteURL = recorder.URL()
	config.CustomLabels = map[string]string{internalMetricLabelResult: "business"}
	if err := Init(config); err != nil {
		t.Fatalf("push-only Init with self dimension custom label: %v", err)
	}

	if err := TryAddCounter(internalMetricSnapshotSeries, 1); err != nil {
		t.Fatalf("raw self-family counter: %v", err)
	}
	if err := TryIncrementLabeledCounter(internalMetricSnapshotBytes, "business_kind", "payload"); err != nil {
		t.Fatalf("raw self-family labeled counter: %v", err)
	}
	RegisterHistogramBuckets(internalMetricSnapshotDuration, []float64{0.5, 1})
	ObserveHistogram(internalMetricSnapshotDuration, 0.75)
	if err := RegisterCollector(snapshotLegacyCollector{name: "legacy-self", metrics: []Metric{{
		Name:       internalMetricErrors,
		Value:      1,
		Labels:     map[string]string{"business_reason": "expected"},
		MetricType: Counter,
	}}}); err != nil {
		t.Fatalf("register generic legacy self family: %v", err)
	}
	IncrementCounter(internalMetricSnapshotBuilds + "_business")

	if err := ForceWrite(); err != nil {
		t.Fatalf("ForceWrite raw self families: %v", err)
	}
	names := make(map[string]bool)
	for _, series := range flattenRemoteWriteRequests(recorder.Requests()) {
		names[protoLabels(series.Labels)["__name__"]] = true
	}
	for _, raw := range []string{
		internalMetricSnapshotSeries,
		internalMetricSnapshotBytes,
		internalMetricSnapshotDuration + "_count",
		internalMetricErrors,
		internalMetricSnapshotBuilds + "_business",
	} {
		name := config.Namespace + "_" + config.Subsystem + "_" + raw
		if !names[name] {
			t.Errorf("remote write missing push-only raw family %q", name)
		}
	}
}

func TestPushOnlyBuiltInCollectorsAllowEveryRawInternalFamily(t *testing.T) {
	counters := NewCounterCollector("counter", nil)
	labeled := NewLabeledCounterCollector("labeled", nil)
	histograms := NewHistogramCollector("histogram", nil)
	for _, name := range internalMetricFamilyNames {
		if err := counters.tryAdd(name, 1); err != nil {
			t.Errorf("counter raw family %q: %v", name, err)
		}
		if err := labeled.tryInc(name, "business_result", "ok"); err != nil {
			t.Errorf("labeled raw family %q: %v", name, err)
		}
		if err := histograms.tryRegisterHistogram(name, []float64{1}); err != nil {
			t.Errorf("histogram raw family %q: %v", name, err)
		}
	}
	if err := labeled.tryInc("business_total", internalMetricLabelResult, "ok"); err != nil {
		t.Fatalf("self dimension on a different business family: %v", err)
	}
	if err := counters.tryAdd(internalMetricSnapshotSeries+"_business", 1); err != nil {
		t.Fatalf("adjacent monitor family: %v", err)
	}
}

func TestExporterRegistrationOwnsAndReleasesInternalFamilySchema(t *testing.T) {
	pushOne := newModeScopedManager(t, nil)
	pushTwo := newModeScopedManager(t, nil)
	collector := NewCounterCollector("shared", nil)
	if err := pushOne.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	if err := pushTwo.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryAdd(internalMetricSnapshotSeries, 1); err != nil {
		t.Fatalf("push multi-manager raw self family: %v", err)
	}
	pushOne.Stop()
	pushTwo.Stop()

	exporter := newModeScopedManager(t, &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	if err := exporter.RegisterCollectorChecked(collector); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("limited reattach with prefilled self family error = %v, want ErrReservedMetricName", err)
	}
	if collector.limiter != nil || collectorHasRegistrations(&collector.registrations) || len(exporter.collectors) != 0 {
		t.Fatal("rejected limited reattach changed collector or manager ownership")
	}

	delete(collector.counters, internalMetricSnapshotSeries)
	delete(collector.types, internalMetricSnapshotSeries)
	if err := exporter.RegisterCollectorChecked(collector); err != nil {
		t.Fatalf("limited reattach after removing self family: %v", err)
	}
	if err := collector.tryAdd(internalMetricSnapshotSeries, 1); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("active exporter mutation error = %v, want ErrReservedMetricName", err)
	}
	if len(collector.counters) != 0 {
		t.Fatal("active exporter self-family rejection mutated collector")
	}
	exporter.Stop()
	if err := collector.tryAdd(internalMetricSnapshotSeries, 1); err != nil {
		t.Fatalf("self family after exporter Stop: %v", err)
	}
}

func TestExporterRegistrationAndNewInternalFamilyAdmissionAreLinearized(t *testing.T) {
	tests := []struct {
		name string
		new  func() (Collector, func() error)
	}{
		{name: "counter", new: func() (Collector, func() error) {
			collector := NewCounterCollector("race-counter", nil)
			return collector, func() error { return collector.tryAdd(internalMetricSnapshotSeries, 1) }
		}},
		{name: "labeled", new: func() (Collector, func() error) {
			collector := NewLabeledCounterCollector("race-labeled", nil)
			return collector, func() error { return collector.tryInc(internalMetricSnapshotSeries, "business_result", "ok") }
		}},
		{name: "histogram", new: func() (Collector, func() error) {
			collector := NewHistogramCollector("race-histogram", nil)
			return collector, func() error { return collector.tryObserve(internalMetricSnapshotSeries, 1) }
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for iteration := 0; iteration < 200; iteration++ {
				exporter := newModeScopedManager(t, &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
				collector, add := test.new()
				start := make(chan struct{})
				var registerErr, addErr error
				var wait sync.WaitGroup
				wait.Add(2)
				go func() {
					defer wait.Done()
					<-start
					registerErr = exporter.RegisterCollectorChecked(collector)
				}()
				go func() {
					defer wait.Done()
					<-start
					addErr = add()
				}()
				close(start)
				wait.Wait()

				registered := registerErr == nil
				added := addErr == nil
				if registered == added {
					t.Fatalf("iteration %d register/add errors = %v/%v, want exactly one success", iteration, registerErr, addErr)
				}
				if registerErr != nil && !errors.Is(registerErr, ErrReservedMetricName) {
					t.Fatalf("iteration %d register error = %v", iteration, registerErr)
				}
				if addErr != nil && !errors.Is(addErr, ErrReservedMetricName) {
					t.Fatalf("iteration %d add error = %v", iteration, addErr)
				}
				exporter.Stop()
			}
		})
	}
}

func TestModeScopedCollectorHotPathsDoNotAllocate(t *testing.T) {
	pushCounter := NewCounterCollector("push-counter", nil)
	if err := pushCounter.tryAdd(internalMetricSnapshotSeries, 1); err != nil {
		t.Fatal(err)
	}
	pushLabeled := NewLabeledCounterCollector("push-labeled", nil)
	if err := pushLabeled.tryInc(internalMetricSnapshotBytes, "business_result", "ok"); err != nil {
		t.Fatal(err)
	}
	pushHistogram := NewHistogramCollector("push-histogram", nil)
	if err := pushHistogram.tryObserve(internalMetricSnapshotDuration, 1); err != nil {
		t.Fatal(err)
	}

	exporter := newModeScopedManager(t, &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	exporterCounter := NewCounterCollector("exporter-counter", nil)
	exporterLabeled := NewLabeledCounterCollector("exporter-labeled", nil)
	exporterHistogram := NewHistogramCollector("exporter-histogram", nil)
	for _, collector := range []Collector{exporterCounter, exporterLabeled, exporterHistogram} {
		if err := exporter.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
	}
	if err := exporterCounter.tryAdd("requests_total", 1); err != nil {
		t.Fatal(err)
	}
	if err := exporterLabeled.tryInc("responses_total", "result", "ok"); err != nil {
		t.Fatal(err)
	}
	if err := exporterHistogram.tryObserve("latency_seconds", 1); err != nil {
		t.Fatal(err)
	}

	operations := []struct {
		name string
		run  func() error
	}{
		{name: "push counter", run: func() error { return pushCounter.tryAdd(internalMetricSnapshotSeries, 1) }},
		{name: "push labeled", run: func() error { return pushLabeled.tryInc(internalMetricSnapshotBytes, "business_result", "ok") }},
		{name: "push histogram", run: func() error { return pushHistogram.tryObserve(internalMetricSnapshotDuration, 1) }},
		{name: "exporter counter", run: func() error { return exporterCounter.tryAdd("requests_total", 1) }},
		{name: "exporter labeled", run: func() error { return exporterLabeled.tryInc("responses_total", "result", "ok") }},
		{name: "exporter histogram", run: func() error { return exporterHistogram.tryObserve("latency_seconds", 1) }},
	}
	for _, operation := range operations {
		allocations, measured := measuredAllocsPerRun(1000, func() {
			if err := operation.run(); err != nil {
				panic(err)
			}
		})
		if measured && allocations != 0 {
			t.Errorf("%s allocations = %g, want 0", operation.name, allocations)
		}
	}
}

func TestDirectLimiterActivationReservesInternalFamilies(t *testing.T) {
	limiter := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
	prefilled := NewCounterCollector("prefilled", nil)
	if err := prefilled.tryAdd(internalMetricSnapshotSeries, 1); err != nil {
		t.Fatal(err)
	}
	if err := prefilled.setSeriesLimiter(limiter); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("prefilled limited attachment error = %v, want ErrReservedMetricName", err)
	}
	if prefilled.limiter != nil || prefilled.reserveInternalFamilies.Load() {
		t.Fatal("rejected direct limiter attachment changed ownership")
	}
	assertLimiterEmpty(t, limiter)

	active := NewCounterCollector("active", nil)
	if err := active.setSeriesLimiter(limiter); err != nil {
		t.Fatal(err)
	}
	if err := active.tryAdd(internalMetricSnapshotSeries, 1); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("active direct limiter mutation error = %v, want ErrReservedMetricName", err)
	}
	if len(active.counters) != 0 {
		t.Fatal("active direct limiter self-family rejection mutated collector")
	}
}

func newModeScopedManager(t *testing.T, exporter *PrometheusExporterConfig) *managerImpl {
	t.Helper()
	config := validationTestConfig()
	config.PrometheusExporter = exporter
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)
	return impl
}
