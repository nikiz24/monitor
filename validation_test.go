package monitor

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestValidateLabelPairsRejectsInvalidAndConflictingLabels(t *testing.T) {
	invalidUTF8 := string([]byte{0xff})
	tests := []struct {
		name   string
		pairs  []string
		custom map[string]string
		want   error
	}{
		{name: "odd pair count", pairs: []string{"route"}, want: ErrInvalidLabels},
		{name: "duplicate key", pairs: []string{"route", "/a", "route", "/b"}, want: ErrLabelConflict},
		{name: "invalid key", pairs: []string{"route-name", "/a"}, want: ErrInvalidLabels},
		{name: "invalid value UTF-8", pairs: []string{"route", invalidUTF8}, want: ErrInvalidLabels},
		{name: "custom conflict", pairs: []string{"region", "us"}, custom: map[string]string{"region": "cn"}, want: ErrLabelConflict},
	}
	for _, reserved := range []string{"__name__", "_instance_", "instance", "_target_", "le", "quantile"} {
		tests = append(tests, struct {
			name   string
			pairs  []string
			custom map[string]string
			want   error
		}{name: "reserved " + reserved, pairs: []string{reserved, "value"}, want: ErrLabelConflict})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateLabelPairs(tt.pairs, tt.custom)
			if !errors.Is(err, tt.want) {
				t.Fatalf("validateLabelPairs(%#v) error = %v, want %v", tt.pairs, err, tt.want)
			}
		})
	}
}

func TestValidateLabelPairsValidCallDoesNotAllocate(t *testing.T) {
	pairs := []string{"method", "GET", "status", "200"}
	custom := map[string]string{"region": "cn"}
	if err := validateLabelPairs(pairs, custom); err != nil {
		t.Fatal(err)
	}

	allocs, measured := measuredAllocsPerRun(1000, func() {
		if err := validateLabelPairs(pairs, custom); err != nil {
			panic(err)
		}
	})
	if measured && allocs != 0 {
		t.Fatalf("validateLabelPairs allocated %.2f times per valid call, want 0", allocs)
	}
}

func TestValidateMetricNameUsesTraditionalPrometheusGrammar(t *testing.T) {
	for _, name := range []string{"requests_total", ":internal_metric", "_private", "a:b"} {
		if err := validateMetricName(name); err != nil {
			t.Fatalf("validateMetricName(%q) returned %v", name, err)
		}
	}
	for _, name := range []string{"", "9metric", "bad-name", "latency.seconds", "\u00e9"} {
		if err := validateMetricName(name); !errors.Is(err, ErrInvalidMetricName) {
			t.Fatalf("validateMetricName(%q) error = %v, want ErrInvalidMetricName", name, err)
		}
	}
}

func TestValidateCustomLabelsRejectsReservedInvalidAndNonUTF8(t *testing.T) {
	invalidUTF8 := string([]byte{0xff})
	tests := []struct {
		name   string
		labels map[string]string
		want   error
	}{
		{name: "reserved", labels: map[string]string{"_target_": "override"}, want: ErrLabelConflict},
		{name: "invalid name", labels: map[string]string{"bad-label": "value"}, want: ErrInvalidLabels},
		{name: "invalid value", labels: map[string]string{"region": invalidUTF8}, want: ErrInvalidLabels},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateCustomLabels(tt.labels); !errors.Is(err, tt.want) {
				t.Fatalf("validateCustomLabels(%#v) error = %v, want %v", tt.labels, err, tt.want)
			}
		})
	}
}

func TestNewManagerScopesInternalMetricCommonLabelNamesToExporter(t *testing.T) {
	for _, exporterEnabled := range []bool{false, true} {
		for _, name := range internalMetricLabelNames {
			t.Run(name+map[bool]string{false: "/push-only", true: "/exporter"}[exporterEnabled], func(t *testing.T) {
				config := validationTestConfig()
				config.CustomLabels = map[string]string{name: "business-value"}
				if exporterEnabled {
					config.PrometheusExporter = &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"}
				}
				manager, err := NewManager(config)
				if !exporterEnabled {
					if err != nil {
						t.Fatalf("push-only NewManager error = %v", err)
					}
					manager.Stop()
					return
				}
				if !errors.Is(err, ErrLabelConflict) || !strings.Contains(err.Error(), "monitor self-metrics") {
					t.Fatalf("exporter NewManager error = %v, want clear ErrLabelConflict", err)
				}
			})
		}
	}
}

func TestInternalMetricLabelNamesRemainValidBusinessSpecificLabels(t *testing.T) {
	for _, name := range internalMetricLabelNames {
		if err := validateLabelPairs([]string{name, "business-value"}, nil); err != nil {
			t.Fatalf("business-specific label %q rejected: %v", name, err)
		}
	}
}

func TestBuiltInCollectorsRejectReservedFamiliesBeforeMutation(t *testing.T) {
	const adjacent = internalMetricSnapshotBuilds + "_business"
	manager := newModeScopedManager(t, &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})

	counters := NewCounterCollector("counter", nil)
	if err := manager.RegisterCollectorChecked(counters); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []struct {
		name string
		run  func() error
	}{
		{name: "add", run: func() error { return counters.tryAdd(internalMetricSnapshotBuilds, 1) }},
		{name: "set", run: func() error { return counters.trySet(internalMetricSnapshotBuilds, 1) }},
	} {
		if err := operation.run(); !errors.Is(err, ErrReservedMetricName) {
			t.Fatalf("counter %s error = %v, want ErrReservedMetricName", operation.name, err)
		}
	}
	if len(counters.counters) != 0 || len(counters.types) != 0 {
		t.Fatalf("reserved counter mutated collector: %#v/%#v", counters.counters, counters.types)
	}
	if err := counters.tryAdd(adjacent, 1); err != nil {
		t.Fatalf("adjacent counter rejected: %v", err)
	}

	labeled := NewLabeledCounterCollector("labeled", nil)
	if err := manager.RegisterCollectorChecked(labeled); err != nil {
		t.Fatal(err)
	}
	if err := labeled.tryInc(internalMetricSnapshotBuilds, "result", "success"); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("labeled increment error = %v, want ErrReservedMetricName", err)
	}
	if err := labeled.trySet(internalMetricSnapshotBuilds, 1, "result", "success"); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("labeled set error = %v, want ErrReservedMetricName", err)
	}
	if labeled.seriesCount != 0 || len(labeled.values) != 0 {
		t.Fatalf("reserved labeled update mutated collector: count=%d values=%#v", labeled.seriesCount, labeled.values)
	}
	if err := labeled.tryInc(adjacent, "result", "success"); err != nil {
		t.Fatalf("adjacent labeled counter rejected: %v", err)
	}

	histograms := NewHistogramCollector("histogram", nil)
	if err := manager.RegisterCollectorChecked(histograms); err != nil {
		t.Fatal(err)
	}
	if err := histograms.tryRegisterHistogram(internalMetricSnapshotBuilds, []float64{1}); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("histogram register error = %v, want ErrReservedMetricName", err)
	}
	if err := histograms.tryObserve(internalMetricSnapshotBuilds, 1); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("histogram observe error = %v, want ErrReservedMetricName", err)
	}
	if len(histograms.histograms) != 0 {
		t.Fatalf("reserved histogram update mutated collector: %#v", histograms.histograms)
	}
	if err := histograms.tryObserve(adjacent, 1); err != nil {
		t.Fatalf("adjacent histogram rejected: %v", err)
	}
}

func TestBuiltInCollectorsRejectReservedExistingFastUpdates(t *testing.T) {
	manager := newModeScopedManager(t, &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	counters := NewCounterCollector("counter", nil)
	if err := manager.RegisterCollectorChecked(counters); err != nil {
		t.Fatal(err)
	}
	counters.counters[internalMetricSnapshotBuilds] = prefilledReservedCounterCollector(7).counters[internalMetricSnapshotBuilds]
	counters.types[internalMetricSnapshotBuilds] = Counter
	if err := counters.tryAdd(internalMetricSnapshotBuilds, 2); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("counter fast update error = %v, want ErrReservedMetricName", err)
	}
	if got := counters.counters[internalMetricSnapshotBuilds].value.Load(); got != 7 {
		t.Fatalf("reserved counter value = %d, want 7", got)
	}

	labeled := NewLabeledCounterCollector("labeled", nil)
	if err := manager.RegisterCollectorChecked(labeled); err != nil {
		t.Fatal(err)
	}
	labels := []string{"result", "success"}
	labeledEntry := &labeledCounterValue{metricName: internalMetricSnapshotBuilds, labelPairs: labels}
	labeledEntry.set(7, Counter)
	labeled.setValueEntryLocked(internalMetricSnapshotBuilds, hashLabels(labels), labeledEntry)
	if err := labeled.tryInc(internalMetricSnapshotBuilds, "result", "success"); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("labeled fast update error = %v, want ErrReservedMetricName", err)
	}
	entry, ok := labeled.getValueEntryLocked(internalMetricSnapshotBuilds, hashLabels([]string{"result", "success"}), []string{"result", "success"})
	if !ok || entry.getValue() != 7 {
		t.Fatalf("reserved labeled value = %v/%v, want 7/true", entry, ok)
	}

	histograms := NewHistogramCollector("histogram", nil)
	if err := manager.RegisterCollectorChecked(histograms); err != nil {
		t.Fatal(err)
	}
	histograms.histograms[internalMetricSnapshotBuilds] = prefilledReservedHistogramCollector(1).histograms[internalMetricSnapshotBuilds]
	if err := histograms.tryObserve(internalMetricSnapshotBuilds, 1); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("histogram fast update error = %v, want ErrReservedMetricName", err)
	}
	metric, err := writePrometheusHistogram(internalMetricSnapshotBuilds, histograms.histograms[internalMetricSnapshotBuilds])
	if err != nil {
		t.Fatal(err)
	}
	if got := metric.GetSampleCount(); got != 1 {
		t.Fatalf("reserved histogram count = %d, want 1", got)
	}
}

func TestCounterTryAddValidatesReservedNameBeforeNegativeDelta(t *testing.T) {
	counters := NewCounterCollector("counter", nil)
	manager := newModeScopedManager(t, &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	if err := manager.RegisterCollectorChecked(counters); err != nil {
		t.Fatal(err)
	}
	if err := counters.tryAdd(internalMetricSnapshotBuilds, -1); !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("reserved negative add error = %v, want ErrReservedMetricName", err)
	}
	if len(counters.counters) != 0 || len(counters.types) != 0 {
		t.Fatalf("reserved negative add mutated collector: %#v/%#v", counters.counters, counters.types)
	}

	if err := counters.tryAdd("requests_total", -1); !errors.Is(err, ErrNonMonotonicCounter) {
		t.Fatalf("ordinary negative add error = %v, want ErrNonMonotonicCounter", err)
	}
	if len(counters.counters) != 0 || len(counters.types) != 0 {
		t.Fatalf("ordinary negative add mutated collector: %#v/%#v", counters.counters, counters.types)
	}
}

func TestGlobalBuiltInAPIsRejectReservedFamiliesAndReportVoidErrors(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	config := validationTestConfig()
	config.PrometheusExporter = &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"}
	if err := Init(config); err != nil {
		t.Fatal(err)
	}
	impl := getGlobalManager().(*managerImpl)

	for name, operation := range map[string]func() error{
		"counter":     func() error { return TryAddCounter(internalMetricSnapshotBuilds, 1) },
		"labeled inc": func() error { return TryIncrementLabeledCounter(internalMetricSnapshotBuilds, "result", "success") },
		"labeled set": func() error { return TrySetLabeledCounter(internalMetricSnapshotBuilds, 1, "result", "success") },
	} {
		if err := operation(); !errors.Is(err, ErrReservedMetricName) {
			t.Fatalf("%s error = %v, want ErrReservedMetricName", name, err)
		}
	}

	IncrementCounter(internalMetricSnapshotBuilds)
	SetCounter(internalMetricSnapshotBuilds, 1)
	IncrementLabeledCounter(internalMetricSnapshotBuilds, "result", "success")
	SetLabeledCounter(internalMetricSnapshotBuilds, 1, "result", "success")
	ObserveHistogram(internalMetricSnapshotBuilds, 1)
	RegisterHistogramBuckets(internalMetricSnapshotBuilds, []float64{1})

	if got := impl.internal.metricErrors[errorInvalidName].Load(); got != 6 {
		t.Fatalf("void invalid-name errors = %d, want 6", got)
	}
	if len(getGlobalCounters().counters) != 0 || len(getGlobalLabeledCounters().values) != 0 || len(getGlobalHistograms().histograms) != 0 {
		t.Fatal("reserved void API mutated a built-in collector")
	}
}

func TestRegisterCollectorCheckedRejectsPrefilledReservedBuiltInsBeforeAttach(t *testing.T) {
	tests := []struct {
		name string
		new  func() (Collector, func() bool)
	}{
		{
			name: "counter",
			new: func() (Collector, func() bool) {
				collector := prefilledReservedCounterCollector(1)
				return collector, func() bool {
					return collector.limiter != nil || collectorHasRegistrations(&collector.registrations)
				}
			},
		},
		{
			name: "labeled",
			new: func() (Collector, func() bool) {
				collector := prefilledReservedLabeledCollector(1)
				return collector, func() bool {
					return collector.limiter != nil || collectorHasRegistrations(&collector.registrations)
				}
			},
		},
		{
			name: "histogram",
			new: func() (Collector, func() bool) {
				collector := prefilledReservedHistogramCollector(1)
				return collector, func() bool {
					return collector.limiter != nil || collectorHasRegistrations(&collector.registrations)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager, err := NewManager(Config{
				Namespace:   "app",
				Subsystem:   "test",
				ServiceName: "svc",
				InstanceIP:  "127.0.0.1",
				PrometheusExporter: &PrometheusExporterConfig{
					ListenAddress: "127.0.0.1:0",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			impl := manager.(*managerImpl)
			defer impl.Stop()
			collector, attached := test.new()
			if err := impl.RegisterCollectorChecked(collector); !errors.Is(err, ErrReservedMetricName) {
				t.Fatalf("RegisterCollectorChecked error = %v, want ErrReservedMetricName", err)
			}
			if attached() {
				t.Fatal("rejected collector attached a limiter or registration token")
			}
			if len(impl.collectors) != 0 {
				t.Fatalf("manager collector count = %d, want 0", len(impl.collectors))
			}
			assertLimiterEmpty(t, impl.limiter)
		})
	}
}

func TestValidateBusinessMetricFamilyFastPathDoesNotAllocate(t *testing.T) {
	for _, name := range []string{"requests_total", internalMetricSnapshotBuilds + "_business"} {
		if err := validateBusinessMetricFamily(name); err != nil {
			t.Fatal(err)
		}
		allocations, measured := measuredAllocsPerRun(1000, func() {
			if err := validateBusinessMetricFamily(name); err != nil {
				panic(err)
			}
		})
		if measured && allocations != 0 {
			t.Fatalf("validateBusinessMetricFamily(%q) allocations = %g, want 0", name, allocations)
		}
	}
}

func prefilledReservedCounterCollector(value int64) *CounterCollector {
	collector := NewCounterCollector("prefilled-counter", nil)
	entry := &counterValue{}
	entry.value.Store(value)
	collector.counters[internalMetricSnapshotBuilds] = entry
	collector.types[internalMetricSnapshotBuilds] = Counter
	return collector
}

func prefilledReservedLabeledCollector(value float64) *LabeledCounterCollector {
	collector := NewLabeledCounterCollector("prefilled-labeled", nil)
	labels := []string{"result", "success"}
	entry := &labeledCounterValue{metricName: internalMetricSnapshotBuilds, labelPairs: labels}
	entry.set(value, Counter)
	collector.setValueEntryLocked(internalMetricSnapshotBuilds, hashLabels(labels), entry)
	return collector
}

func prefilledReservedHistogramCollector(value float64) *HistogramCollector {
	collector := NewHistogramCollector("prefilled-histogram", nil)
	entry := &histogramEntry{metric: newPrometheusHistogram(internalMetricSnapshotBuilds, []float64{1})}
	entry.metric.Observe(value)
	collector.histograms[internalMetricSnapshotBuilds] = entry
	return collector
}

func TestNewManagerRejectsInvalidCustomLabelsAndMetricPrefix(t *testing.T) {
	invalidUTF8 := string([]byte{0xff})
	tests := []struct {
		name   string
		mutate func(*Config)
		want   error
	}{
		{name: "reserved custom label", mutate: func(c *Config) { c.CustomLabels = map[string]string{"instance": "override"} }, want: ErrLabelConflict},
		{name: "invalid custom label", mutate: func(c *Config) { c.CustomLabels = map[string]string{"bad-label": "value"} }, want: ErrInvalidLabels},
		{name: "invalid custom value", mutate: func(c *Config) { c.CustomLabels = map[string]string{"region": invalidUTF8} }, want: ErrInvalidLabels},
		{name: "invalid namespace", mutate: func(c *Config) { c.Namespace = "bad-namespace" }, want: ErrInvalidMetricName},
		{name: "invalid subsystem", mutate: func(c *Config) { c.Subsystem = "bad.subsystem" }, want: ErrInvalidMetricName},
		{name: "invalid instance value", mutate: func(c *Config) { c.InstanceIP = invalidUTF8 }, want: ErrInvalidLabels},
		{name: "invalid target value", mutate: func(c *Config) { c.ServiceName = invalidUTF8 }, want: ErrInvalidLabels},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validationTestConfig()
			tt.mutate(&cfg)
			_, err := NewManager(cfg)
			if !errors.Is(err, tt.want) {
				t.Fatalf("NewManager error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestValidateExportedCommonLabelsAreExactSortedAndIndependent(t *testing.T) {
	cfg := validationTestConfig()
	cfg.Version = "1.2.3"
	cfg.BuildCommit = "abcdef"
	cfg.BuildTime = "tomorrow"
	cfg.CustomLabels = map[string]string{"z_zone": "z", "a_env": "test"}

	labels, err := exportedCommonLabels(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := []SnapshotLabel{
		{Name: "_instance_", Value: "127.0.0.1"},
		{Name: "_target_", Value: "svc"},
		{Name: "a_env", Value: "test"},
		{Name: "instance", Value: "127.0.0.1"},
		{Name: "z_zone", Value: "z"},
	}
	if !reflect.DeepEqual(labels, want) {
		t.Fatalf("exportedCommonLabels() = %#v, want %#v", labels, want)
	}

	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	if !reflect.DeepEqual(impl.commonLabels, want) {
		t.Fatalf("manager commonLabels = %#v, want %#v", impl.commonLabels, want)
	}
	cfg.CustomLabels["a_env"] = "mutated"
	if !reflect.DeepEqual(impl.commonLabels, want) {
		t.Fatalf("manager commonLabels changed after caller mutation: %#v", impl.commonLabels)
	}
}

func TestTryIncrementLabeledCounterReturnsConflictWithoutCreatingSeries(t *testing.T) {
	initValidationTestManager(t, map[string]string{"region": "cn"}, nil, nil)

	err := TryIncrementLabeledCounter("requests_total", "region", "us")
	if !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("TryIncrementLabeledCounter error = %v, want ErrLabelConflict", err)
	}
	if metrics := getGlobalLabeledCounters().Collect(); len(metrics) != 0 {
		t.Fatalf("conflicting call created %d series: %#v", len(metrics), metrics)
	}
}

func TestTryIncrementLabeledCounterReturnsUninitializedError(t *testing.T) {
	Shutdown()
	if err := TryIncrementLabeledCounter("requests_total"); err == nil || err.Error() != "monitor system not initialized" {
		t.Fatalf("TryIncrementLabeledCounter error = %v", err)
	}
}

func TestTryAddAndDecrementCounterRejectNonMonotonicOperations(t *testing.T) {
	initValidationTestManager(t, nil, nil, nil)

	if err := TryAddCounter("requests_total", 5); err != nil {
		t.Fatal(err)
	}
	if err := TryAddCounter("requests_total", -2); !errors.Is(err, ErrNonMonotonicCounter) {
		t.Fatalf("TryAddCounter error = %v, want ErrNonMonotonicCounter", err)
	}
	if got := GetCounter("requests_total"); got != 5 {
		t.Fatalf("counter changed after rejected negative add: got %d, want 5", got)
	}

	if err := TryIncrementLabeledCounter("labeled_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}
	if err := TryDecrementLabeledCounter("labeled_total", "route", "/v1"); !errors.Is(err, ErrNonMonotonicCounter) {
		t.Fatalf("TryDecrementLabeledCounter error = %v, want ErrNonMonotonicCounter", err)
	}
	if got := GetLabeledCounter("labeled_total", "route", "/v1"); got != 1 {
		t.Fatalf("labeled counter changed after rejected decrement: got %d, want 1", got)
	}
	if err := TryDecrementLabeledCounter("missing_total", "route", "/missing"); !errors.Is(err, ErrNonMonotonicCounter) {
		t.Fatalf("missing-series decrement error = %v, want ErrNonMonotonicCounter", err)
	}
	if metrics := getGlobalLabeledCounters().Collect(); len(metrics) != 1 {
		t.Fatalf("checked decrement created a missing series: %#v", metrics)
	}
}

func TestNonMonotonicLegacyCounterOperationsPreserveValuesAndRecordErrors(t *testing.T) {
	initValidationTestManager(t, nil, nil, nil)

	AddCounter("requests_total", -2)
	DecrementCounter("requests_total")
	IncrementLabeledCounter("labeled_total", "route", "/v1")
	DecrementLabeledCounter("labeled_total", "route", "/v1")
	DecrementLabeledCounter("missing_total", "route", "/missing")

	if got := GetCounter("requests_total"); got != -3 {
		t.Fatalf("legacy simple counter value = %d, want -3", got)
	}
	if got := GetLabeledCounter("labeled_total", "route", "/v1"); got != 0 {
		t.Fatalf("legacy labeled counter value = %d, want 0", got)
	}
	if metrics := getGlobalLabeledCounters().Collect(); len(metrics) != 1 {
		t.Fatalf("legacy decrement created missing series: %#v", metrics)
	}

	for _, metric := range getGlobalCounters().Collect() {
		if metric.Name == "requests_total" && metric.MetricType != Counter {
			t.Fatalf("legacy negative add changed type to %v, want Counter", metric.MetricType)
		}
	}
	for _, metric := range getGlobalLabeledCounters().Collect() {
		if metric.Name == "labeled_total" && metric.MetricType != Counter {
			t.Fatalf("legacy decrement changed type to %v, want Counter", metric.MetricType)
		}
	}

	impl := getGlobalManager().(*managerImpl)
	if got := impl.internal.metricErrors[errorNonMonotonicCounter].Load(); got != 4 {
		t.Fatalf("non-monotonic internal error count = %d, want 4", got)
	}
}

func TestLabeledCounterValidAPIsRemainCompatible(t *testing.T) {
	initValidationTestManager(t, nil, nil, nil)

	IncrementCounter("requests_total")
	AddCounter("requests_total", 2)
	if got := GetCounter("requests_total"); got != 3 {
		t.Fatalf("simple counter = %d, want 3", got)
	}

	IncrementLabeledCounter("requests_total", "method", "GET")
	IncrementLabeledCounter("requests_total", "method", "GET")
	if got := GetLabeledCounter("requests_total", "method", "GET"); got != 2 {
		t.Fatalf("labeled counter = %d, want 2", got)
	}
	if err := TrySetLabeledCounter("temperature", 21.75, "room", "lab"); err != nil {
		t.Fatal(err)
	}

	var foundGauge bool
	for _, metric := range getGlobalLabeledCounters().Collect() {
		if metric.Name == "temperature" {
			foundGauge = true
			if metric.Value != 21.75 || metric.MetricType != Gauge {
				t.Fatalf("temperature metric = %#v, want Gauge value 21.75", metric)
			}
		}
	}
	if !foundGauge {
		t.Fatal("temperature gauge was not collected")
	}
}

func TestValidateVoidAPIsRejectAndRateLimitErrors(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	var errorHandlerCalls atomic.Int64
	initValidationTestManager(t, map[string]string{"region": "cn"}, zap.New(core), func(error) {
		errorHandlerCalls.Add(1)
	})

	IncrementLabeledCounter("requests_total", "region", "us")
	IncrementLabeledCounter("requests_total", "region", "us")
	if metrics := getGlobalLabeledCounters().Collect(); len(metrics) != 0 {
		t.Fatalf("void conflict created series: %#v", metrics)
	}

	impl := getGlobalManager().(*managerImpl)
	if got := impl.internal.metricErrors[errorLabelConflict].Load(); got != 2 {
		t.Fatalf("label-conflict internal error count = %d, want 2", got)
	}
	if got := logs.FilterMessage("monitor metric rejected").Len(); got != 1 {
		t.Fatalf("rejection log count = %d, want 1", got)
	}
	if got := errorHandlerCalls.Load(); got != 0 {
		t.Fatalf("hot-path metric errors invoked ErrorHandler %d times", got)
	}
}

func TestValidateMalformedDeleteIsNoOpAndReported(t *testing.T) {
	initValidationTestManager(t, nil, nil, nil)
	IncrementLabeledCounter("requests_total", "route", "/v1")

	DeleteLabeledCounter("requests_total", "route")
	if got := GetLabeledCounter("requests_total", "route", "/v1"); got != 1 {
		t.Fatalf("malformed delete changed valid series to %d", got)
	}
	impl := getGlobalManager().(*managerImpl)
	if got := impl.internal.metricErrors[errorInvalidLabels].Load(); got != 1 {
		t.Fatalf("invalid-label internal error count = %d, want 1", got)
	}
}

func TestValidateCollectorsRejectInvalidNamesWithoutCreatingSeries(t *testing.T) {
	counters := NewCounterCollector("counter", nil)
	counters.Inc("bad-name")
	if metrics := counters.Collect(); len(metrics) != 0 {
		t.Fatalf("counter collector created invalid series: %#v", metrics)
	}

	labeled := NewLabeledCounterCollector("labeled", nil)
	labeled.Set("bad-name", 1, "route", "/v1")
	if metrics := labeled.Collect(); len(metrics) != 0 {
		t.Fatalf("labeled collector created invalid series: %#v", metrics)
	}

	histograms := NewHistogramCollector("histogram", nil)
	histograms.Observe("bad-name", 1)
	if metrics := histograms.Collect(); len(metrics) != 0 {
		t.Fatalf("histogram collector created invalid series: %#v", metrics)
	}
}

func TestValidateInternalMetricErrorReasonIsFixedCardinality(t *testing.T) {
	internal := &internalMetrics{}
	internal.recordMetricError(errorInvalidName)
	internal.recordMetricError(metricErrorReasonCount)
	internal.recordMetricError(metricErrorReason(255))
	if got := internal.metricErrors[errorInvalidName].Load(); got != 1 {
		t.Fatalf("valid error reason count = %d, want 1", got)
	}
	if got := len(internal.metricErrors); got != int(metricErrorReasonCount) {
		t.Fatalf("metric error slots = %d, want %d", got, metricErrorReasonCount)
	}
}

func TestConcurrentSameSeriesFirstCreationCounter(t *testing.T) {
	collector := NewCounterCollector("concurrent_counter", nil)
	const workers = 32
	const increments = 100

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < increments; j++ {
				collector.Inc("requests_total")
			}
		}()
	}
	close(start)
	wg.Wait()

	if got, want := collector.Get("requests_total"), int64(workers*increments); got != want {
		t.Fatalf("counter value = %d, want %d", got, want)
	}
	if metrics := collector.Collect(); len(metrics) != 1 {
		t.Fatalf("counter cardinality = %d, want 1: %#v", len(metrics), metrics)
	}
}

func TestConcurrentSameSeriesFirstCreationLabeledCounter(t *testing.T) {
	collector := NewLabeledCounterCollector("concurrent_labeled", nil)
	const workers = 32
	const increments = 100

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < increments; j++ {
				collector.Inc("requests_total", "route", "/v1")
			}
		}()
	}
	close(start)
	wg.Wait()

	if got, want := collector.Get("requests_total", "route", "/v1"), int64(workers*increments); got != want {
		t.Fatalf("labeled counter value = %d, want %d", got, want)
	}
	if metrics := collector.Collect(); len(metrics) != 1 {
		t.Fatalf("labeled counter cardinality = %d, want 1: %#v", len(metrics), metrics)
	}
}

func TestConcurrentSameSeriesFirstCreationHistogram(t *testing.T) {
	collector := NewHistogramCollector("concurrent_histogram", nil)
	const workers = 32
	const observations = 100

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < observations; j++ {
				collector.Observe("latency_seconds", 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	collector.mutex.RLock()
	stored := len(collector.histograms)
	hist := collector.histograms["latency_seconds"]
	collector.mutex.RUnlock()
	if stored != 1 || hist == nil {
		t.Fatalf("stored histograms = %d, latency entry = %v; want one entry", stored, hist != nil)
	}
	metric, err := writePrometheusHistogram("latency_seconds", hist)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := metric.GetSampleCount(), uint64(workers*observations); got != want {
		t.Fatalf("histogram count = %d, want %d", got, want)
	}
	if got, want := metric.GetSampleSum(), float64(workers*observations); got != want {
		t.Fatalf("histogram sum = %v, want %v", got, want)
	}
}

func validationTestConfig() Config {
	return Config{
		Namespace:   "app",
		Subsystem:   "test",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}
}

func initValidationTestManager(t *testing.T, customLabels map[string]string, logger *zap.Logger, errorHandler func(error)) {
	t.Helper()
	Shutdown()
	t.Cleanup(Shutdown)
	cfg := validationTestConfig()
	cfg.CustomLabels = customLabels
	cfg.Logger = logger
	cfg.ErrorHandler = errorHandler
	if err := Init(cfg); err != nil {
		t.Fatal(err)
	}
}
