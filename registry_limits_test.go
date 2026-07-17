package monitor

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"sync"
	"testing"
)

func TestDefaultRegistryLimits(t *testing.T) {
	want := RegistryLimits{
		MaxStoredSeries:        1_000_000,
		MaxEstimatedStoreBytes: 256 << 20,
		MaxSnapshotSeries:      1_000_000,
		MaxSnapshotBytes:       128 << 20,
		MaxLabelsPerSeries:     32,
		MaxLabelBytesPerSeries: 16 << 10,
	}
	if got := DefaultRegistryLimits(); !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultRegistryLimits() = %+v, want %+v", got, want)
	}
	if got := DefaultConfig().RegistryLimits; got != nil {
		t.Fatalf("DefaultConfig().RegistryLimits = %+v, want nil", got)
	}
}

func TestRegistryLimitsRejectNegativeFields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*RegistryLimits)
	}{
		{name: "stored series", mutate: func(l *RegistryLimits) { l.MaxStoredSeries = -1 }},
		{name: "store bytes", mutate: func(l *RegistryLimits) { l.MaxEstimatedStoreBytes = -1 }},
		{name: "snapshot series", mutate: func(l *RegistryLimits) { l.MaxSnapshotSeries = -1 }},
		{name: "snapshot bytes", mutate: func(l *RegistryLimits) { l.MaxSnapshotBytes = -1 }},
		{name: "labels", mutate: func(l *RegistryLimits) { l.MaxLabelsPerSeries = -1 }},
		{name: "label bytes", mutate: func(l *RegistryLimits) { l.MaxLabelBytesPerSeries = -1 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := RegistryLimits{}
			test.mutate(&limits)
			config := registryLimitsManagerConfig()
			config.RegistryLimits = &limits
			if manager, err := NewManager(config); err == nil {
				manager.Stop()
				t.Fatal("NewManager accepted negative registry limits")
			}
		})
	}
}

func TestRegistryLimitsAreNormalizedAndCloned(t *testing.T) {
	limits := RegistryLimits{MaxStoredSeries: 7}
	config := registryLimitsManagerConfig()
	config.RegistryLimits = &limits
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)

	want := DefaultRegistryLimits()
	want.MaxStoredSeries = 7
	if impl.registryLimits == nil || !reflect.DeepEqual(*impl.registryLimits, want) {
		t.Fatalf("normalized registry limits = %+v, want %+v", impl.registryLimits, want)
	}
	if impl.config.RegistryLimits == nil || !reflect.DeepEqual(*impl.config.RegistryLimits, want) {
		t.Fatalf("stored config registry limits = %+v, want %+v", impl.config.RegistryLimits, want)
	}
	if impl.registryLimits == &limits || impl.config.RegistryLimits == &limits {
		t.Fatal("manager retained caller registry limits pointer")
	}
	limits.MaxStoredSeries = 99
	if impl.registryLimits.MaxStoredSeries != 7 || impl.config.RegistryLimits.MaxStoredSeries != 7 {
		t.Fatal("caller mutation changed normalized registry limits")
	}
}

func TestRegistryLimitsManagerMatrix(t *testing.T) {
	exporter := &PrometheusExporterConfig{
		ListenAddress:          "127.0.0.1:0",
		MaxStoredSeries:        90,
		MaxEstimatedStoreBytes: 9_000,
		MaxSnapshotBytes:       8_000,
		MaxLabelsPerSeries:     8,
		MaxLabelBytesPerSeries: 800,
	}
	registry := &RegistryLimits{
		MaxStoredSeries:        100,
		MaxEstimatedStoreBytes: 8_000,
		MaxSnapshotSeries:      7,
		MaxSnapshotBytes:       9_000,
		MaxLabelsPerSeries:     7,
		MaxLabelBytesPerSeries: 900,
	}

	tests := []struct {
		name                  string
		registry              *RegistryLimits
		exporter              *PrometheusExporterConfig
		wantLimiter           bool
		wantTransport         bool
		wantReserveInternal   bool
		wantLimiterSeries     int64
		wantLimiterBytes      int64
		wantLimiterLabels     int
		wantLimiterLabelBytes int
		wantQualifiedProfile  bool
	}{
		{name: "unlimited registry only compatibility"},
		{
			name:                  "exporter only compatibility",
			exporter:              exporter,
			wantLimiter:           true,
			wantTransport:         true,
			wantReserveInternal:   true,
			wantLimiterSeries:     90,
			wantLimiterBytes:      9_000,
			wantLimiterLabels:     8,
			wantLimiterLabelBytes: 800,
			wantQualifiedProfile:  true,
		},
		{
			name:                  "registry limits only",
			registry:              registry,
			wantLimiter:           true,
			wantLimiterSeries:     100,
			wantLimiterBytes:      8_000,
			wantLimiterLabels:     7,
			wantLimiterLabelBytes: 900,
		},
		{
			name:                  "registry limits and exporter use minima",
			registry:              registry,
			exporter:              exporter,
			wantLimiter:           true,
			wantTransport:         true,
			wantReserveInternal:   true,
			wantLimiterSeries:     90,
			wantLimiterBytes:      8_000,
			wantLimiterLabels:     7,
			wantLimiterLabelBytes: 800,
			wantQualifiedProfile:  true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := registryLimitsManagerConfig()
			config.RegistryLimits = test.registry
			config.PrometheusExporter = test.exporter
			if test.exporter != nil {
				config.ErrorHandler = func(error) {}
			}
			manager, err := NewManager(config)
			if err != nil {
				t.Fatal(err)
			}
			impl := manager.(*managerImpl)
			t.Cleanup(impl.Stop)

			if got := impl.limiter != nil; got != test.wantLimiter {
				t.Fatalf("limiter present = %t, want %t", got, test.wantLimiter)
			}
			if got := impl.snapshotCache != nil && impl.exporterErrors != nil && impl.exporterConfig != nil; got != test.wantTransport {
				t.Fatalf("transport state present = %t, want %t", got, test.wantTransport)
			}
			if !test.wantTransport && (impl.exporterConfig != nil || impl.snapshotCache != nil || impl.exporterErrors != nil) {
				t.Fatalf("transport state allocated while disabled: config=%v cache=%v errors=%v",
					impl.exporterConfig, impl.snapshotCache, impl.exporterErrors)
			}
			if impl.client != nil || impl.exporter != nil {
				t.Fatalf("manager allocated client/listener before Start: client=%v exporter=%v", impl.client, impl.exporter)
			}
			if impl.registrationToken.limited != test.wantLimiter || impl.registrationToken.reserveInternalFamilies != test.wantReserveInternal {
				t.Fatalf("registration token = %+v, want limited=%t reserveInternal=%t",
					impl.registrationToken, test.wantLimiter, test.wantReserveInternal)
			}
			if !test.wantLimiter {
				if impl.registryLimits != nil {
					t.Fatalf("registry limits = %+v, want nil", impl.registryLimits)
				}
				return
			}
			if impl.limiter.maxSeries != test.wantLimiterSeries || impl.limiter.maxBytes != test.wantLimiterBytes ||
				impl.limiter.maxLabels != test.wantLimiterLabels || impl.limiter.maxLabelBytes != test.wantLimiterLabelBytes {
				t.Fatalf("limiter = %+v", impl.limiter)
			}
			if got := impl.limiter.namespace != "" || impl.limiter.subsystem != "" || len(impl.limiter.commonLabels) != 0; got != test.wantQualifiedProfile {
				t.Fatalf("qualified limiter profile = %t, want %t", got, test.wantQualifiedProfile)
			}
		})
	}
}

func registryLimitsManagerConfig() Config {
	return Config{
		Namespace:   "registry",
		Subsystem:   "worker",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}
}

func TestRegistryOnlyStoreLimitsUseBusinessProfile(t *testing.T) {
	const metricName = "requests_total"
	labels := []string{"route", "/api"}
	exactBytes := int64(256 + len(metricName) + 32 + len(labels[0]) + len(labels[1]))

	t.Run("exact bytes excludes qualified name and common labels", func(t *testing.T) {
		config := registryLimitsManagerConfig()
		config.CustomLabels = map[string]string{"region": "west"}
		config.RegistryLimits = &RegistryLimits{
			MaxEstimatedStoreBytes: exactBytes,
			MaxLabelsPerSeries:     1,
			MaxLabelBytesPerSeries: len(labels[0]) + len(labels[1]),
		}
		manager, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		impl := manager.(*managerImpl)
		t.Cleanup(impl.Stop)
		collector := NewLabeledCounterCollector("labeled", nil)
		collector.SetTTL(0)
		if err := impl.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
		if err := collector.tryInc(metricName, labels...); err != nil {
			t.Fatalf("exact registry store charge rejected: %v", err)
		}
		if got := impl.limiter.bytes.Load(); got != exactBytes {
			t.Fatalf("registry-only bytes = %d, want %d", got, exactBytes)
		}
	})

	t.Run("one over bytes rejected transactionally", func(t *testing.T) {
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxEstimatedStoreBytes: exactBytes - 1}
		manager, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		impl := manager.(*managerImpl)
		t.Cleanup(impl.Stop)
		collector := NewLabeledCounterCollector("labeled", nil)
		if err := impl.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
		if err := collector.tryInc(metricName, labels...); !errors.Is(err, ErrSeriesLimit) {
			t.Fatalf("one-over byte error = %v, want ErrSeriesLimit", err)
		}
		if impl.limiter.series.Load() != 0 || impl.limiter.bytes.Load() != 0 || collector.seriesCount != 0 {
			t.Fatalf("rejected series mutated state: series=%d bytes=%d collector=%d",
				impl.limiter.series.Load(), impl.limiter.bytes.Load(), collector.seriesCount)
		}
	})
}

func TestRegistryOnlyStoreSeriesAndLabelLimitsAreExact(t *testing.T) {
	config := registryLimitsManagerConfig()
	config.RegistryLimits = &RegistryLimits{
		MaxStoredSeries:        1,
		MaxLabelsPerSeries:     1,
		MaxLabelBytesPerSeries: len("kind") + len("ok"),
	}
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)
	collector := NewLabeledCounterCollector("labeled", nil)
	collector.SetTTL(0)
	if err := impl.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryInc("first_total", "kind", "ok"); err != nil {
		t.Fatalf("exact series/labels rejected: %v", err)
	}
	if err := collector.tryInc("second_total", "kind", "ok"); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("one-over series error = %v, want ErrSeriesLimit", err)
	}

	for _, test := range []struct {
		name   string
		limits RegistryLimits
		labels []string
	}{
		{name: "label count", limits: RegistryLimits{MaxLabelsPerSeries: 1}, labels: []string{"a", "b", "c", "d"}},
		{name: "label bytes", limits: RegistryLimits{MaxLabelBytesPerSeries: 5}, labels: []string{"kind", "ok"}},
	} {
		t.Run(test.name+" one over", func(t *testing.T) {
			config := registryLimitsManagerConfig()
			config.RegistryLimits = &test.limits
			manager, err := NewManager(config)
			if err != nil {
				t.Fatal(err)
			}
			impl := manager.(*managerImpl)
			t.Cleanup(impl.Stop)
			collector := NewLabeledCounterCollector("labeled", nil)
			if err := impl.RegisterCollectorChecked(collector); err != nil {
				t.Fatal(err)
			}
			if err := collector.tryInc("requests_total", test.labels...); !errors.Is(err, ErrSeriesLimit) {
				t.Fatalf("one-over %s error = %v, want ErrSeriesLimit", test.name, err)
			}
		})
	}
}

func TestRegistryOnlyRegistrationChecksCommonLabelsWithoutReservingInternalFamilies(t *testing.T) {
	config := registryLimitsManagerConfig()
	config.CustomLabels = map[string]string{"region": "west"}
	config.RegistryLimits = &RegistryLimits{}
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)

	labeled := NewLabeledCounterCollector("labeled", nil)
	counter := NewCounterCollector("counter", nil)
	if err := impl.RegisterCollectorChecked(labeled); err != nil {
		t.Fatal(err)
	}
	if err := impl.RegisterCollectorChecked(counter); err != nil {
		t.Fatal(err)
	}
	if err := labeled.tryInc("requests_total", "region", "east"); !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("common-label conflict error = %v, want ErrLabelConflict", err)
	}
	if err := counter.tryAdd(internalMetricSnapshotSeries, 1); err != nil {
		t.Fatalf("registry-only raw monitor family rejected: %v", err)
	}
	if counter.reserveInternalFamilies.Load() {
		t.Fatal("registry-only registration reserved internal families")
	}
}

func TestCombinedLimitsCreateOneExporterProfileReservation(t *testing.T) {
	config := registryLimitsManagerConfig()
	config.RegistryLimits = &RegistryLimits{MaxStoredSeries: 1}
	config.PrometheusExporter = &PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		MaxStoredSeries: 2,
	}
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)
	collector := NewCounterCollector("counter", nil)
	if err := impl.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryAdd("requests_total", 1); err != nil {
		t.Fatal(err)
	}
	wantBytes, _, _ := impl.limiter.seriesCharge("requests_total", nil)
	entry := collector.counters["requests_total"]
	if impl.limiter.series.Load() != 1 || impl.limiter.bytes.Load() != wantBytes ||
		!entry.reservation.active || entry.reservation.owner != impl.limiter || entry.reservation.bytes != wantBytes {
		t.Fatalf("combined reservation: series=%d bytes=%d entry=%+v, want one/%d",
			impl.limiter.series.Load(), impl.limiter.bytes.Load(), entry.reservation, wantBytes)
	}
	if err := collector.tryAdd("second_total", 1); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("combined min series error = %v, want ErrSeriesLimit", err)
	}
}

func TestSnapshotBuilderMaxSeriesCannotBeBypassed(t *testing.T) {
	t.Run("capacity hint is rejected before allocation", func(t *testing.T) {
		builder, err := newSnapshotBuilder(snapshotBuildConfig{
			namespace: "registry",
			subsystem: "worker",
			maxSeries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		beforeSamples := cap(builder.samples)
		beforeSeries := builder.seriesCapacity
		if err := builder.reserveSnapshotCapacity(snapshotCapacityHint{sampleCount: 2}); !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("capacity hint error = %v, want ErrSnapshotLimit", err)
		}
		if cap(builder.samples) != beforeSamples || builder.seriesCapacity != beforeSeries {
			t.Fatalf("rejected hint allocated capacity: samples=%d series=%d", cap(builder.samples), builder.seriesCapacity)
		}
	})

	t.Run("append without hint checks every sample", func(t *testing.T) {
		builder, err := newSnapshotBuilder(snapshotBuildConfig{
			namespace: "registry",
			subsystem: "worker",
			maxSeries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := builder.AppendScalar("first", Gauge, 1, nil); err != nil {
			t.Fatal(err)
		}
		beforeSamples := cap(builder.samples)
		beforeSeries := builder.seriesCapacity
		if err := builder.AppendScalar("second", Gauge, 2, nil); !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("second append error = %v, want ErrSnapshotLimit", err)
		}
		if len(builder.samples) != 1 || cap(builder.samples) != beforeSamples || builder.seriesCapacity != beforeSeries {
			t.Fatalf("rejected append mutated capacity/state: len=%d cap=%d series=%d",
				len(builder.samples), cap(builder.samples), builder.seriesCapacity)
		}
	})

	t.Run("histogram is one logical series", func(t *testing.T) {
		builder, err := newSnapshotBuilder(snapshotBuildConfig{
			namespace: "registry",
			subsystem: "worker",
			maxSeries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := builder.AppendHistogram("latency_seconds", testClassicHistogram(8, false), nil); err != nil {
			t.Fatalf("one histogram rejected: %v", err)
		}
		if err := builder.AppendScalar("other", Gauge, 1, nil); !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("series after histogram error = %v, want ErrSnapshotLimit", err)
		}
	})
}

func TestRegistrySnapshotLimitsApplyToGatherAndManagerProfiles(t *testing.T) {
	twoSeries := registrySnapshotCollector{name: "two", collectTo: func(app SnapshotAppender) error {
		if err := app.AppendScalar("first", Gauge, 1, nil); err != nil {
			return err
		}
		return app.AppendScalar("second", Gauge, 2, nil)
	}}

	t.Run("registry gather", func(t *testing.T) {
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxSnapshotSeries: 1}
		manager := newRegistryOnlyManager(t, config, twoSeries)
		if snapshot, err := manager.GatherRegistrySnapshot(context.Background()); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
		}
	})

	t.Run("combined pull profile", func(t *testing.T) {
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxSnapshotSeries: 1}
		config.PrometheusExporter = &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"}
		manager, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		impl := manager.(*managerImpl)
		t.Cleanup(impl.Stop)
		if snapshot, err := impl.buildSnapshotUnrecorded(context.Background()); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
		}
	})

	t.Run("legacy remote write only", func(t *testing.T) {
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxSnapshotSeries: 1}
		manager := newRegistryOnlyManager(t, config, twoSeries)
		if snapshot, err := manager.buildLegacyRemoteWriteSnapshot(context.Background()); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
		}
	})

	t.Run("nil applies finite gather defaults but preserves unlimited legacy snapshots", func(t *testing.T) {
		labels := make([]SnapshotLabel, DefaultRegistryLimits().MaxLabelsPerSeries+1)
		for i := range labels {
			labels[i] = SnapshotLabel{Name: "label_" + strconv.Itoa(i), Value: "value"}
		}
		manager := newRegistryOnlyManager(t, registryLimitsManagerConfig(), registrySnapshotCollector{
			name: "many-labels",
			collectTo: func(app SnapshotAppender) error {
				return app.AppendScalar("requests_total", Counter, 1, labels)
			},
		})
		if snapshot, err := manager.buildLegacyRemoteWriteSnapshot(context.Background()); err != nil || len(snapshot.Samples) != 1 {
			t.Fatalf("legacy snapshot/error = %#v/%v, want one series", snapshot, err)
		}
		if snapshot, err := manager.GatherRegistrySnapshot(context.Background()); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("registry snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
		}
	})
}

func TestGatherRegistrySnapshotUsesRegistryByteAndLabelLimits(t *testing.T) {
	labelCollector := registrySnapshotCollector{name: "labels", collectTo: func(app SnapshotAppender) error {
		return app.AppendScalar("requests_total", Counter, 1, []SnapshotLabel{{Name: "route", Value: "/v1"}})
	}}

	for _, test := range []struct {
		name   string
		limits RegistryLimits
		want   error
	}{
		{name: "labels exact", limits: RegistryLimits{MaxLabelsPerSeries: 1}},
		{name: "label bytes exact", limits: RegistryLimits{MaxLabelBytesPerSeries: len("route") + len("/v1")}},
		{name: "label bytes one over", limits: RegistryLimits{MaxLabelBytesPerSeries: len("route") + len("/v1") - 1}, want: ErrSnapshotLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := registryLimitsManagerConfig()
			config.RegistryLimits = &test.limits
			manager := newRegistryOnlyManager(t, config, labelCollector)
			snapshot, err := manager.GatherRegistrySnapshot(context.Background())
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if test.want != nil && snapshot != nil {
				t.Fatalf("limited gather returned partial snapshot: %#v", snapshot)
			}
		})
	}

	t.Run("label count one over", func(t *testing.T) {
		collector := registrySnapshotCollector{name: "labels", collectTo: func(app SnapshotAppender) error {
			return app.AppendScalar("requests_total", Counter, 1, []SnapshotLabel{
				{Name: "route", Value: "/v1"},
				{Name: "method", Value: "GET"},
			})
		}}
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxLabelsPerSeries: 1}
		manager := newRegistryOnlyManager(t, config, collector)
		if snapshot, err := manager.GatherRegistrySnapshot(context.Background()); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
		}
	})

	t.Run("legacy collector byte budget exact and one under", func(t *testing.T) {
		collector := registryLegacyCollector{name: "legacy", collect: func() []Metric {
			return []Metric{{Name: "temperature", Value: 21.5, MetricType: Gauge, Labels: map[string]string{"room": "lab"}}}
		}}
		gather := func(maxBytes int64) (*RegistrySnapshot, error) {
			config := registryLimitsManagerConfig()
			config.RegistryLimits = &RegistryLimits{MaxSnapshotBytes: maxBytes}
			manager, err := NewManager(config)
			if err != nil {
				return nil, err
			}
			impl := manager.(*managerImpl)
			defer impl.Stop()
			if err := impl.RegisterCollectorChecked(collector); err != nil {
				return nil, err
			}
			return impl.GatherRegistrySnapshot(context.Background())
		}

		low, high := int64(1), int64(1<<20)
		if _, err := gather(high); err != nil {
			t.Fatalf("high snapshot byte budget rejected: %v", err)
		}
		for low < high {
			middle := low + (high-low)/2
			if _, err := gather(middle); err == nil {
				high = middle
			} else if errors.Is(err, ErrSnapshotLimit) {
				low = middle + 1
			} else {
				t.Fatalf("budget %d returned unexpected error: %v", middle, err)
			}
		}
		exact := low
		if snapshot, err := gather(exact); err != nil || snapshot == nil {
			t.Fatalf("exact budget %d snapshot/error = %#v/%v", exact, snapshot, err)
		}
		if snapshot, err := gather(exact - 1); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("one-under budget %d snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", exact-1, snapshot, err)
		}
	})
}

func TestRegistryLimitsTightenExporterAndLegacySnapshotProfiles(t *testing.T) {
	t.Run("combined labels use minimum", func(t *testing.T) {
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxLabelsPerSeries: 3}
		config.PrometheusExporter = &PrometheusExporterConfig{
			ListenAddress:      "127.0.0.1:0",
			MaxLabelsPerSeries: 10,
		}
		manager := newRegistryOnlyManager(t, config, registrySnapshotCollector{name: "business", collectTo: func(app SnapshotAppender) error {
			return app.AppendScalar("requests_total", Counter, 1, []SnapshotLabel{{Name: "route", Value: "/v1"}})
		}})
		if snapshot, err := manager.buildSnapshotUnrecorded(context.Background()); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
		}
	})

	t.Run("legacy remote write uses registry label cap", func(t *testing.T) {
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxLabelsPerSeries: 3}
		manager := newRegistryOnlyManager(t, config, registryLegacyCollector{name: "legacy", collect: func() []Metric {
			return []Metric{{Name: "requests_total", MetricType: Counter, Labels: map[string]string{"route": "/v1"}}}
		}})
		if snapshot, err := manager.buildLegacyRemoteWriteSnapshot(context.Background()); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
		}
	})

	t.Run("combined bytes use minimum", func(t *testing.T) {
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxSnapshotBytes: 1}
		config.PrometheusExporter = &PrometheusExporterConfig{
			ListenAddress:    "127.0.0.1:0",
			MaxSnapshotBytes: 1 << 20,
		}
		manager, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		impl := manager.(*managerImpl)
		t.Cleanup(impl.Stop)
		if snapshot, err := impl.buildSnapshotUnrecorded(context.Background()); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
		}
	})
}

func TestRegistryLimitedBuiltinsReleaseAndTransactionallyRebind(t *testing.T) {
	tests := []struct {
		name       string
		collector  func(t *testing.T) Collector
		assertData func(t *testing.T, collector Collector)
	}{
		{
			name: "counter",
			collector: func(t *testing.T) Collector {
				collector := NewCounterCollector("counter", nil)
				if err := collector.tryAdd("requests_total", 3); err != nil {
					t.Fatal(err)
				}
				return collector
			},
			assertData: func(t *testing.T, collector Collector) {
				metrics := collector.(*CounterCollector).Collect()
				if len(metrics) != 1 || metrics[0].Value != 3 {
					t.Fatalf("counter data = %#v, want value 3", metrics)
				}
			},
		},
		{
			name: "labeled",
			collector: func(t *testing.T) Collector {
				collector := NewLabeledCounterCollector("labeled", nil)
				collector.SetTTL(0)
				if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
					t.Fatal(err)
				}
				return collector
			},
			assertData: func(t *testing.T, collector Collector) {
				if got := collector.(*LabeledCounterCollector).Get("requests_total", "route", "/v1"); got != 1 {
					t.Fatalf("labeled value = %d, want 1", got)
				}
			},
		},
		{
			name: "histogram",
			collector: func(t *testing.T) Collector {
				collector := NewHistogramCollector("histogram", nil)
				if err := collector.tryRegisterHistogram("latency_seconds", []float64{1, 2}); err != nil {
					t.Fatal(err)
				}
				if err := collector.tryObserve("latency_seconds", 1.5); err != nil {
					t.Fatal(err)
				}
				return collector
			},
			assertData: func(t *testing.T, collector Collector) {
				metrics := collector.(*HistogramCollector).Collect()
				for _, metric := range metrics {
					if metric.Name == "latency_seconds_count" && metric.Value == 1 {
						return
					}
				}
				t.Fatalf("histogram data = %#v, want count 1", metrics)
			},
		},
	}

	newManager := func(t *testing.T, maxBytes int64) *managerImpl {
		t.Helper()
		config := registryLimitsManagerConfig()
		config.RegistryLimits = &RegistryLimits{MaxEstimatedStoreBytes: maxBytes}
		manager, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		return manager.(*managerImpl)
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			collector := test.collector(t)
			first := newManager(t, 0)
			if err := first.RegisterCollectorChecked(collector); err != nil {
				t.Fatal(err)
			}
			if first.limiter.series.Load() != 1 {
				t.Fatalf("first limiter series = %d, want 1", first.limiter.series.Load())
			}
			first.Stop()
			assertLimiterEmpty(t, first.limiter)
			test.assertData(t, collector)

			rejected := newManager(t, 1)
			if err := rejected.RegisterCollectorChecked(collector); !errors.Is(err, ErrSeriesLimit) {
				t.Fatalf("one-byte rebind error = %v, want ErrSeriesLimit", err)
			}
			assertRejectedCollectorRegistrationUnchanged(t, rejected, collector)
			rejected.Stop()
			test.assertData(t, collector)

			third := newManager(t, 0)
			if err := third.RegisterCollectorChecked(collector); err != nil {
				t.Fatalf("third-manager rebind: %v", err)
			}
			if third.limiter.series.Load() != 1 {
				t.Fatalf("third limiter series = %d, want 1", third.limiter.series.Load())
			}
			test.assertData(t, collector)
			third.Stop()
			assertLimiterEmpty(t, third.limiter)
		})
	}
}

func TestRegistryLimitedBuiltinExistingSeriesHotPathsDoNotAllocate(t *testing.T) {
	config := registryLimitsManagerConfig()
	config.RegistryLimits = &RegistryLimits{}
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)

	counter := NewCounterCollector("counter", nil)
	labeled := NewLabeledCounterCollector("labeled", nil)
	labeled.SetTTL(0)
	histogram := NewHistogramCollector("histogram", nil)
	for _, collector := range []Collector{counter, labeled, histogram} {
		if err := impl.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
	}
	if err := counter.tryAdd(internalMetricSnapshotSeries, 1); err != nil {
		t.Fatal(err)
	}
	if err := labeled.tryInc(internalMetricSnapshotBytes, "business_result", "ok"); err != nil {
		t.Fatal(err)
	}
	if err := histogram.tryObserve(internalMetricSnapshotDuration, 1); err != nil {
		t.Fatal(err)
	}

	operations := []struct {
		name string
		run  func() error
	}{
		{name: "counter", run: func() error { return counter.tryAdd(internalMetricSnapshotSeries, 1) }},
		{name: "labeled", run: func() error { return labeled.tryInc(internalMetricSnapshotBytes, "business_result", "ok") }},
		{name: "histogram", run: func() error { return histogram.tryObserve(internalMetricSnapshotDuration, 1) }},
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

func TestRegistryLimitedManagerConcurrentRegisterAndStopReleasesReservation(t *testing.T) {
	newCollectors := []struct {
		name string
		new  func(t *testing.T) Collector
	}{
		{name: "counter", new: func(t *testing.T) Collector {
			collector := NewCounterCollector("counter", nil)
			if err := collector.tryAdd("requests_total", 1); err != nil {
				t.Fatal(err)
			}
			return collector
		}},
		{name: "labeled", new: func(t *testing.T) Collector {
			collector := NewLabeledCounterCollector("labeled", nil)
			collector.SetTTL(0)
			if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
				t.Fatal(err)
			}
			return collector
		}},
		{name: "histogram", new: func(t *testing.T) Collector {
			collector := NewHistogramCollector("histogram", nil)
			if err := collector.tryRegisterHistogram("latency_seconds", []float64{1}); err != nil {
				t.Fatal(err)
			}
			return collector
		}},
	}

	for _, test := range newCollectors {
		t.Run(test.name, func(t *testing.T) {
			for iteration := 0; iteration < 100; iteration++ {
				config := registryLimitsManagerConfig()
				config.RegistryLimits = &RegistryLimits{}
				manager, err := NewManager(config)
				if err != nil {
					t.Fatal(err)
				}
				impl := manager.(*managerImpl)
				collector := test.new(t)

				start := make(chan struct{})
				var registerErr error
				var wait sync.WaitGroup
				wait.Add(2)
				go func() {
					defer wait.Done()
					<-start
					registerErr = impl.RegisterCollectorChecked(collector)
				}()
				go func() {
					defer wait.Done()
					<-start
					impl.Stop()
				}()
				close(start)
				wait.Wait()

				if registerErr != nil && !errors.Is(registerErr, ErrManagerStopped) {
					t.Fatalf("iteration %d registration error = %v", iteration, registerErr)
				}
				assertLimiterEmpty(t, impl.limiter)
				if err := impl.RegisterCollectorChecked(collector); !errors.Is(err, ErrManagerStopped) {
					t.Fatalf("iteration %d post-Stop registration error = %v, want ErrManagerStopped", iteration, err)
				}
			}
		})
	}
}

func TestRegistryLimitedHistogramReplacementRollsBackReservation(t *testing.T) {
	config := registryLimitsManagerConfig()
	config.RegistryLimits = &RegistryLimits{}
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)
	collector := NewHistogramCollector("histogram", nil)
	if err := impl.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryRegisterHistogram("latency_seconds", []float64{1}); err != nil {
		t.Fatal(err)
	}
	before := collector.histograms["latency_seconds"]
	beforeBytes := impl.limiter.bytes.Load()
	wantLargeBytes := testHistogramReservationBytes(t, impl.limiter, "latency_seconds", 8)
	impl.limiter.maxBytes = wantLargeBytes - 1
	if err := collector.tryRegisterHistogram("latency_seconds", []float64{1, 2, 3, 4, 5, 6, 7, 8}); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("one-under replacement error = %v, want ErrSeriesLimit", err)
	}
	if got := collector.histograms["latency_seconds"]; got != before || impl.limiter.bytes.Load() != beforeBytes || impl.limiter.series.Load() != 1 {
		t.Fatalf("rejected growth mutated histogram: entry changed=%t series=%d bytes=%d/%d",
			got != before, impl.limiter.series.Load(), impl.limiter.bytes.Load(), beforeBytes)
	}

	impl.limiter.maxBytes = DefaultRegistryLimits().MaxEstimatedStoreBytes
	if err := collector.tryRegisterHistogram("latency_seconds", []float64{2, 1, 1}); err == nil {
		t.Fatal("invalid replacement returned nil error")
	}
	if got := collector.histograms["latency_seconds"]; got != before || impl.limiter.bytes.Load() != beforeBytes || impl.limiter.series.Load() != 1 {
		t.Fatalf("invalid replacement mutated histogram: entry changed=%t series=%d bytes=%d/%d",
			got != before, impl.limiter.series.Load(), impl.limiter.bytes.Load(), beforeBytes)
	}
}

func TestCombinedRegistrySnapshotByteLimitCoversExporterEncoding(t *testing.T) {
	const highBudget = int64(64 << 20)
	collector := registrySnapshotCollector{name: "business", collectTo: func(app SnapshotAppender) error {
		return app.AppendScalar("business_value", Gauge, 1, []SnapshotLabel{{Name: "payload", Value: "business"}})
	}}
	newManager := func(t *testing.T, registryBytes int64) *managerImpl {
		t.Helper()
		config := registryLimitsManagerConfig()
		config.PrometheusExporter = &PrometheusExporterConfig{
			ListenAddress:    "127.0.0.1:0",
			MaxSnapshotBytes: highBudget,
		}
		if registryBytes > 0 {
			config.RegistryLimits = &RegistryLimits{MaxSnapshotBytes: registryBytes}
		}
		manager, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		impl := manager.(*managerImpl)
		t.Cleanup(impl.Stop)
		if err := impl.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
		return impl
	}

	high := newManager(t, 0)
	built, err := high.buildSnapshotUnrecorded(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planExposition(built, highBudget)
	if err != nil {
		t.Fatal(err)
	}
	limited := newManager(t, plan.requiredBytes-1)
	if raw, err := limited.buildSnapshotUnrecorded(context.Background()); err != nil || raw == nil {
		t.Fatalf("canonical snapshot must fit below encoding boundary: snapshot=%v error=%v", raw != nil, err)
	}
	if snapshot, err := limited.snapshotCache.Get(context.Background(), cachePull); snapshot != nil || !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("encoded snapshot/error = %#v/%v, want nil/ErrSnapshotLimit", snapshot, err)
	}
}
