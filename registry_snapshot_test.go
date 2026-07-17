package monitor

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"
)

var _ RegistrySnapshotGatherer = (*managerImpl)(nil)

type registrySnapshotCollector struct {
	name      string
	collect   func() []Metric
	collectTo func(SnapshotAppender) error
}

func (c registrySnapshotCollector) Name() string { return c.name }

func (c registrySnapshotCollector) Collect() []Metric {
	if c.collect == nil {
		panic("legacy Collect called for SnapshotCollector")
	}
	return c.collect()
}

func (c registrySnapshotCollector) CollectTo(app SnapshotAppender) error {
	return c.collectTo(app)
}

type registryLegacyCollector struct {
	name    string
	collect func() []Metric
}

func (c registryLegacyCollector) Name() string      { return c.name }
func (c registryLegacyCollector) Collect() []Metric { return c.collect() }

func newRegistryOnlyManager(t *testing.T, config Config, collectors ...Collector) *managerImpl {
	t.Helper()
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)
	for _, collector := range collectors {
		if err := impl.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
	}
	return impl
}

func registryFamilyByName(t *testing.T, families []RegistryFamily, name string) RegistryFamily {
	t.Helper()
	for _, family := range families {
		if family.Name == name {
			return family
		}
	}
	t.Fatalf("family %q not found in %#v", name, families)
	return RegistryFamily{}
}

func TestRegistryOnlyManagerGathersWithoutTransportObjects(t *testing.T) {
	counters := NewCounterCollector("counters", nil)
	counters.Inc("requests_total")
	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "registry",
		Subsystem:   "only",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}, counters)

	if manager.client != nil || manager.exporter != nil || manager.exporterConfig != nil ||
		manager.snapshotCache != nil || manager.exporterErrors != nil || manager.limiter != nil {
		t.Fatalf("registry-only manager allocated transport state: client=%v exporter=%v config=%v cache=%v errors=%v limiter=%v",
			manager.client, manager.exporter, manager.exporterConfig, manager.snapshotCache, manager.exporterErrors, manager.limiter)
	}
	if err := manager.Start(); err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	snapshot, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatalf("GatherRegistrySnapshot returned error: %v", err)
	}
	if got := registryFamilyByName(t, snapshot.Families(), "requests_total").Samples[0].Value; got != 1 {
		t.Fatalf("requests_total = %v, want 1", got)
	}
}

func TestGatherRegistrySnapshotPreservesBusinessStructureAndMetadata(t *testing.T) {
	counters := NewCounterCollector("counters", nil)
	counters.Add("requests_total", 3)
	counters.Set("workers", 7)

	labeled := NewLabeledCounterCollector("labeled", nil)
	labeled.SetTTL(0)
	labeled.Inc("jobs_total", "queue", "critical")

	histograms := NewHistogramCollector("histograms", nil)
	histograms.RegisterHistogram("latency_seconds", []float64{1, 2})
	histograms.Observe("latency_seconds", 0.5)
	histograms.Observe("latency_seconds", 1.5)
	histograms.Observe("latency_seconds", 3)

	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "business",
		Subsystem:   "worker",
		ServiceName: "transport-target",
		InstanceIP:  "192.0.2.10",
		CustomLabels: map[string]string{
			"environment": "staging",
		},
	}, counters, labeled, histograms)

	snapshot, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.SchemaVersion != RegistrySnapshotSchemaVersionV1 {
		t.Fatalf("SchemaVersion = %q, want %q", snapshot.SchemaVersion, RegistrySnapshotSchemaVersionV1)
	}
	if snapshot.CapturedAt.IsZero() {
		t.Fatal("CapturedAt is zero")
	}
	if snapshot.Namespace != "business" || snapshot.Subsystem != "worker" {
		t.Fatalf("namespace/subsystem = %q/%q, want business/worker", snapshot.Namespace, snapshot.Subsystem)
	}

	families := snapshot.Families()
	if got := registryFamilyByName(t, families, "requests_total"); got.MetricType != Counter || len(got.Samples) != 1 || got.Samples[0].Value != 3 {
		t.Fatalf("requests_total = %#v", got)
	}
	if got := registryFamilyByName(t, families, "workers"); got.MetricType != Gauge || len(got.Samples) != 1 || got.Samples[0].Value != 7 {
		t.Fatalf("workers = %#v", got)
	}
	jobs := registryFamilyByName(t, families, "jobs_total")
	if jobs.MetricType != Counter || len(jobs.Samples) != 1 || jobs.Samples[0].Value != 1 ||
		!reflect.DeepEqual(jobs.Samples[0].Labels, []SnapshotLabel{{Name: "queue", Value: "critical"}}) {
		t.Fatalf("jobs_total = %#v", jobs)
	}
	latency := registryFamilyByName(t, families, "latency_seconds")
	if latency.MetricType != Histogram || len(latency.Samples) != 1 || latency.Samples[0].Histogram == nil {
		t.Fatalf("latency_seconds = %#v", latency)
	}
	wantHistogram := &RegistryHistogram{
		Count: 3,
		Sum:   5,
		Buckets: []RegistryHistogramBucket{
			{UpperBound: 1, CumulativeCount: 1},
			{UpperBound: 2, CumulativeCount: 2},
		},
	}
	if got := latency.Samples[0].Histogram; !reflect.DeepEqual(got, wantHistogram) {
		t.Fatalf("histogram = %#v, want %#v", got, wantHistogram)
	}

	for _, family := range families {
		if strings.HasPrefix(family.Name, "business_worker_") {
			t.Fatalf("family name was transport-qualified: %q", family.Name)
		}
		if strings.HasPrefix(family.Name, "monitor_") {
			t.Fatalf("registry snapshot contains transport self metric %q", family.Name)
		}
		for _, sample := range family.Samples {
			for _, label := range sample.Labels {
				switch label.Name {
				case "_instance_", "instance", "_target_", "environment":
					t.Fatalf("registry snapshot contains transport/common label %#v", label)
				}
			}
		}
	}
	if snapshot.snapshot == nil || len(snapshot.snapshot.CommonLabels) != 0 ||
		len(snapshot.snapshot.textPayload) != 0 || len(snapshot.snapshot.gzipPayload) != 0 ||
		snapshot.snapshot.legacyRemoteWrite || len(snapshot.snapshot.legacyTimestamps) != 0 {
		t.Fatalf("registry snapshot retained transport data: %#v", snapshot.snapshot)
	}
}

func TestRegistrySnapshotFamiliesReturnsDeepCopy(t *testing.T) {
	histograms := NewHistogramCollector("histograms", nil)
	histograms.RegisterHistogram("latency_seconds", []float64{1})
	histograms.Observe("latency_seconds", 0.5)
	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "copy",
		Subsystem:   "view",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}, histograms)
	snapshot, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	view := snapshot.Families()
	view[0].Name = "mutated"
	view[0].Samples[0].Labels = append(view[0].Samples[0].Labels, SnapshotLabel{Name: "mutated", Value: "true"})
	view[0].Samples[0].Histogram.Buckets[0].UpperBound = 99

	fresh := snapshot.Families()
	if fresh[0].Name != "latency_seconds" || len(fresh[0].Samples[0].Labels) != 0 || fresh[0].Samples[0].Histogram.Buckets[0].UpperBound != 1 {
		t.Fatalf("caller mutated snapshot through Families view: %#v", fresh)
	}
}

func TestGatherRegistrySnapshotUsesLegacyAdapterAndValidation(t *testing.T) {
	t.Run("legacy labels", func(t *testing.T) {
		manager := newRegistryOnlyManager(t, Config{
			Namespace:   "legacy",
			Subsystem:   "adapter",
			ServiceName: "svc",
			InstanceIP:  "127.0.0.1",
		}, registryLegacyCollector{name: "legacy", collect: func() []Metric {
			return []Metric{{Name: "temperature", Value: 21.5, MetricType: Gauge, Labels: map[string]string{"room": "lab"}}}
		}})
		snapshot, err := manager.GatherRegistrySnapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		got := registryFamilyByName(t, snapshot.Families(), "temperature")
		if got.MetricType != Gauge || got.Samples[0].Value != 21.5 || !reflect.DeepEqual(got.Samples[0].Labels, []SnapshotLabel{{Name: "room", Value: "lab"}}) {
			t.Fatalf("legacy metric = %#v", got)
		}
	})

	for _, test := range []struct {
		name       string
		collectors []Collector
		want       error
	}{
		{
			name: "duplicate",
			collectors: []Collector{
				registryLegacyCollector{name: "one", collect: func() []Metric { return []Metric{{Name: "value", MetricType: Gauge}} }},
				registrySnapshotCollector{name: "two", collectTo: func(app SnapshotAppender) error { return app.AppendScalar("value", Gauge, 2, nil) }},
			},
			want: ErrDuplicateSeries,
		},
		{
			name: "type conflict",
			collectors: []Collector{
				registrySnapshotCollector{name: "counter", collectTo: func(app SnapshotAppender) error { return app.AppendScalar("value", Counter, 1, nil) }},
				registrySnapshotCollector{name: "gauge", collectTo: func(app SnapshotAppender) error {
					return app.AppendScalar("value", Gauge, 2, []SnapshotLabel{{Name: "kind", Value: "other"}})
				}},
			},
			want: ErrMetricTypeConflict,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := newRegistryOnlyManager(t, Config{
				Namespace:   "validation",
				Subsystem:   "registry",
				ServiceName: "svc",
				InstanceIP:  "127.0.0.1",
			}, test.collectors...)
			if snapshot, err := manager.GatherRegistrySnapshot(context.Background()); snapshot != nil || !errors.Is(err, test.want) {
				t.Fatalf("snapshot/error = %#v/%v, want nil/%v", snapshot, err, test.want)
			}
		})
	}
}

func TestGatherRegistrySnapshotHonorsCallerCancellation(t *testing.T) {
	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "cancel",
		Subsystem:   "caller",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}, registryLegacyCollector{name: "unused", collect: func() []Metric {
		t.Fatal("collector ran for pre-cancelled gather")
		return nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if snapshot, err := manager.GatherRegistrySnapshot(ctx); snapshot != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancel snapshot/error = %#v/%v", snapshot, err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	var laterRan atomic.Bool
	manager = newRegistryOnlyManager(t, Config{
		Namespace:   "cancel",
		Subsystem:   "during",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	},
		registrySnapshotCollector{name: "cancel", collectTo: func(app SnapshotAppender) error {
			if err := app.AppendScalar("value", Gauge, 1, nil); err != nil {
				return err
			}
			cancel()
			return nil
		}},
		registryLegacyCollector{name: "later", collect: func() []Metric {
			laterRan.Store(true)
			return nil
		}},
	)
	if snapshot, err := manager.GatherRegistrySnapshot(ctx); snapshot != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("during-cancel snapshot/error = %#v/%v", snapshot, err)
	}
	if laterRan.Load() {
		t.Fatal("collector after cancellation ran")
	}
}

func TestStopCancelsRegistryGatherAndRejectsNewGather(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "stop",
		Subsystem:   "cancel",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}, registrySnapshotCollector{name: "blocking", collectTo: func(app SnapshotAppender) error {
		once.Do(func() { close(started) })
		<-release
		return app.AppendScalar("value", Gauge, 1, nil)
	}})

	result := make(chan error, 1)
	go func() {
		_, err := manager.GatherRegistrySnapshot(context.Background())
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("gather did not enter collector")
	}
	manager.Stop()
	close(release)
	select {
	case err := <-result:
		if !errors.Is(err, ErrManagerStopped) && !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight gather error = %v, want ErrManagerStopped or context cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight gather did not exit after Stop")
	}
	if snapshot, err := manager.GatherRegistrySnapshot(context.Background()); snapshot != nil || !errors.Is(err, ErrManagerStopped) {
		t.Fatalf("post-Stop snapshot/error = %#v/%v, want nil/ErrManagerStopped", snapshot, err)
	}
}

func TestLegacyStopCancelsManagerContextAfterExporterCleanupCompletes(t *testing.T) {
	manager, err := NewManager(Config{
		Namespace:   "stop",
		Subsystem:   "ordering",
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
	cache := impl.snapshotCache
	cache.mu.Lock()
	cacheLocked := true
	stopDone := make(chan struct{})
	go func() {
		manager.Stop()
		close(stopDone)
	}()
	defer func() {
		if cacheLocked {
			cache.mu.Unlock()
		}
		select {
		case <-stopDone:
		case <-time.After(5 * time.Second):
			t.Error("Stop did not finish after exporter cleanup resumed")
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		cache.buildGate.RLock()
		cleanupStarted := cache.closed
		cache.buildGate.RUnlock()
		if cleanupStarted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Stop did not enter exporter cleanup")
		}
		runtime.Gosched()
	}
	select {
	case <-impl.ctx.Done():
		t.Fatal("legacy manager context canceled before exporter cleanup completed")
	default:
	}
	cache.mu.Unlock()
	cacheLocked = false
	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not finish after exporter cleanup resumed")
	}
	select {
	case <-impl.ctx.Done():
	default:
		t.Fatal("legacy manager context remained active after Stop completed")
	}
}

func TestGatherRegistrySnapshotRejectsPublicationAfterStoppingBegins(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "stop",
		Subsystem:   "publication",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}, registrySnapshotCollector{name: "blocking", collectTo: func(app SnapshotAppender) error {
		close(started)
		<-release
		return app.AppendScalar("value", Gauge, 1, nil)
	}})

	result := make(chan struct {
		snapshot *RegistrySnapshot
		err      error
	}, 1)
	go func() {
		snapshot, err := manager.GatherRegistrySnapshot(context.Background())
		result <- struct {
			snapshot *RegistrySnapshot
			err      error
		}{snapshot: snapshot, err: err}
	}()
	<-started
	manager.lifecycleMu.Lock()
	manager.stopping = true
	manager.lifecycleMu.Unlock()
	close(release)

	select {
	case got := <-result:
		if got.snapshot != nil || !errors.Is(got.err, ErrManagerStopped) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/ErrManagerStopped", got.snapshot, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gather did not finish")
	}
}

func TestRegistrySnapshotOwnershipIsIndependentOfCollectorAndManager(t *testing.T) {
	counters := NewCounterCollector("counters", nil)
	counters.Set("workers", 7)
	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "owned",
		Subsystem:   "snapshot",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}, counters)

	first, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	counters.Set("workers", 9)
	second, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	manager.Stop()

	if got := registryFamilyByName(t, first.Families(), "workers").Samples[0].Value; got != 7 {
		t.Fatalf("first snapshot workers = %v, want 7", got)
	}
	if got := registryFamilyByName(t, second.Families(), "workers").Samples[0].Value; got != 9 {
		t.Fatalf("second snapshot workers = %v, want 9", got)
	}
}

func TestRegistrySnapshotOwnsUnqualifiedFamilyNameBacking(t *testing.T) {
	snapshot, sourceBacking := gatherRegistrySnapshotFromLargeFamilyNameBacking(t)
	for range 3 {
		runtime.GC()
	}
	if sourceBacking.Value() != nil {
		t.Fatal("registry snapshot retained a large collector family-name backing through a short substring")
	}
	if got := registryFamilyByName(t, snapshot.Families(), "retained_family").Name; got != "retained_family" {
		t.Fatalf("family name = %q, want retained_family", got)
	}
	runtime.KeepAlive(snapshot)
}

func gatherRegistrySnapshotFromLargeFamilyNameBacking(t *testing.T) (*RegistrySnapshot, weak.Pointer[byte]) {
	t.Helper()
	const familyName = "retained_family"
	source := make([]byte, 8<<20)
	copy(source, familyName)
	sourceBacking := weak.Make(unsafe.SliceData(source))
	collector := &registrySnapshotCollector{
		name: "large-family-backing",
		collectTo: func(app SnapshotAppender) error {
			name := unsafe.String(unsafe.SliceData(source), len(familyName))
			return app.AppendScalar(name, Gauge, 1, nil)
		},
	}
	manager, err := NewManager(Config{
		Namespace:   "owned",
		Subsystem:   "family",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	if err := impl.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	snapshot, err := impl.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	collector.collectTo = nil
	impl.mutex.Lock()
	impl.collectors = nil
	impl.mutex.Unlock()
	impl.Stop()
	return snapshot, sourceBacking
}

func TestGatherRegistrySnapshotGlobalHelper(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	if snapshot, err := GatherRegistrySnapshot(context.Background()); snapshot != nil || err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("uninitialized snapshot/error = %#v/%v", snapshot, err)
	}

	if err := Init(Config{
		Namespace:   "global",
		Subsystem:   "registry",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}); err != nil {
		t.Fatal(err)
	}
	IncrementCounter("requests_total")
	snapshot, err := GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := registryFamilyByName(t, snapshot.Families(), "requests_total").Samples[0].Value; got != 1 {
		t.Fatalf("global requests_total = %v, want 1", got)
	}
}
