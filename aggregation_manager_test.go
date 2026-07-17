package monitor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"
)

type managerAggregationProvider struct {
	name  string
	calls atomic.Int64
}

func (p *managerAggregationProvider) Name() string { return p.name }

func (p *managerAggregationProvider) GatherSnapshots(context.Context, SnapshotEmitFunc) error {
	p.calls.Add(1)
	return nil
}

func TestNewManagerOwnsAggregationConfigWithoutActivatingProvidersWhenNoTransport(t *testing.T) {
	provider := &managerAggregationProvider{name: "worker"}
	providers := []SnapshotProvider{provider}
	aggregation := &AggregationConfig{
		Providers: providers,
		Limits: AggregationLimits{
			MaxSources: 7,
		},
	}
	customLabels := map[string]string{"environment": "test"}

	created, err := NewManager(Config{
		Namespace:    "local",
		Subsystem:    "api",
		ServiceName:  "master",
		InstanceIP:   "192.0.2.1",
		CustomLabels: customLabels,
		Aggregation:  aggregation,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := created.(*managerImpl)
	defer manager.Stop()

	if manager.config.Aggregation == aggregation {
		t.Fatal("manager retained caller AggregationConfig pointer")
	}
	if manager.config.Aggregation == nil {
		t.Fatal("manager lost normalized AggregationConfig")
	}
	wantDefaults := DefaultAggregationConfig()
	if got := manager.config.Aggregation.SnapshotCacheTTL; got != wantDefaults.SnapshotCacheTTL {
		t.Fatalf("SnapshotCacheTTL = %v, want %v", got, wantDefaults.SnapshotCacheTTL)
	}
	if got := manager.config.Aggregation.GatherTimeout; got != wantDefaults.GatherTimeout {
		t.Fatalf("GatherTimeout = %v, want %v", got, wantDefaults.GatherTimeout)
	}
	if got := manager.config.Aggregation.Limits.MaxSources; got != 7 {
		t.Fatalf("MaxSources = %d, want 7", got)
	}
	if got := manager.config.Aggregation.Limits.MaxSeries; got != DefaultAggregationLimits().MaxSeries {
		t.Fatalf("MaxSeries = %d, want default %d", got, DefaultAggregationLimits().MaxSeries)
	}
	if len(manager.config.Aggregation.Providers) != 1 || manager.config.Aggregation.Providers[0] != provider {
		t.Fatalf("owned providers = %#v, want original provider reference", manager.config.Aggregation.Providers)
	}

	aggregation.SnapshotCacheTTL = 99 * time.Second
	aggregation.GatherTimeout = 99 * time.Second
	aggregation.Limits.MaxSources = 99
	providers[0] = nil
	customLabels["environment"] = "mutated"
	if manager.config.Aggregation.SnapshotCacheTTL != wantDefaults.SnapshotCacheTTL ||
		manager.config.Aggregation.GatherTimeout != wantDefaults.GatherTimeout ||
		manager.config.Aggregation.Limits.MaxSources != 7 ||
		manager.config.Aggregation.Providers[0] != provider {
		t.Fatalf("caller mutation changed owned aggregation config: %+v", manager.config.Aggregation)
	}
	if got := manager.config.CustomLabels["environment"]; got != "test" {
		t.Fatalf("caller mutation changed owned source labels to %q", got)
	}

	if manager.aggregationConfig == nil {
		t.Fatal("manager did not retain private normalized aggregation config")
	}
	if manager.aggregationRunner != nil || manager.snapshotCache != nil || manager.client != nil ||
		manager.exporter != nil || manager.exporterConfig != nil || manager.exporterErrors != nil || manager.limiter != nil {
		t.Fatalf("no-transport aggregation allocated runtime objects: runner=%p cache=%p client=%p exporter=%p exporterConfig=%p dispatcher=%p limiter=%p",
			manager.aggregationRunner, manager.snapshotCache, manager.client, manager.exporter,
			manager.exporterConfig, manager.exporterErrors, manager.limiter)
	}

	snapshot, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Namespace != "local" || snapshot.Subsystem != "api" || !reflect.DeepEqual(snapshot.Families(), []RegistryFamily(nil)) {
		t.Fatalf("local registry snapshot = namespace %q subsystem %q families %#v", snapshot.Namespace, snapshot.Subsystem, snapshot.Families())
	}
	if got := provider.calls.Load(); got != 0 {
		t.Fatalf("provider calls = %d, want 0", got)
	}
}

func TestNewManagerAggregationTransportMatrixUsesOneAggregationCache(t *testing.T) {
	const aggregationTTL = 37 * time.Millisecond
	tests := []struct {
		name       string
		remoteURL  string
		exporter   *PrometheusExporterConfig
		wantClient bool
		wantPull   bool
	}{
		{
			name:       "remote only",
			remoteURL:  "http://127.0.0.1:9090/api/v1/write",
			wantClient: true,
		},
		{
			name:     "pull only",
			exporter: &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", SnapshotCacheTTL: time.Hour},
			wantPull: true,
		},
		{
			name:       "both",
			remoteURL:  "http://127.0.0.1:9090/api/v1/write",
			exporter:   &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", SnapshotCacheTTL: time.Hour},
			wantClient: true,
			wantPull:   true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			created, err := NewManager(Config{
				Namespace:          "local",
				Subsystem:          "api",
				ServiceName:        "master",
				InstanceIP:         "192.0.2.1",
				RemoteWriteURL:     test.remoteURL,
				PrometheusExporter: test.exporter,
				Aggregation: &AggregationConfig{
					SnapshotCacheTTL: aggregationTTL,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			manager := created.(*managerImpl)
			defer manager.Stop()

			if manager.aggregationRunner == nil {
				t.Fatal("transport-active aggregation has no runner")
			}
			if manager.snapshotCache == nil {
				t.Fatal("transport-active aggregation has no cache")
			}
			if got := manager.snapshotCache.ttl; got != aggregationTTL {
				t.Fatalf("cache TTL = %v, want aggregation TTL %v", got, aggregationTTL)
			}
			if got := manager.getClient() != nil; got != test.wantClient {
				t.Fatalf("remote client present = %v, want %v", got, test.wantClient)
			}
			if got := manager.exporterConfig != nil; got != test.wantPull {
				t.Fatalf("exporter config present = %v, want %v", got, test.wantPull)
			}
			if manager.exporter != nil {
				t.Fatal("NewManager started a listener before Start")
			}
		})
	}
}

func TestAggregationRemoteOnlyCacheBuildSkipsExpositionEncoding(t *testing.T) {
	created, err := NewManager(Config{
		Namespace:      "local",
		Subsystem:      "api",
		ServiceName:    "master",
		InstanceIP:     "192.0.2.1",
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation:    &AggregationConfig{},
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := created.(*managerImpl)
	defer manager.Stop()
	if manager.snapshotCache == nil {
		t.Fatal("remote-only aggregation has no cache")
	}

	entry, err := manager.snapshotCache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil || entry.snapshot == nil {
		t.Fatal("remote-only cache returned no canonical snapshot")
	}
	if len(entry.Families) == 0 {
		t.Fatal("remote-only aggregate omitted master internal metrics")
	}
	if len(entry.textPayload) != 0 || len(entry.gzipPayload) != 0 {
		t.Fatalf("remote-only payload sizes = text %d gzip %d, want 0/0", len(entry.textPayload), len(entry.gzipPayload))
	}
}

func TestAggregationPullOnlyCacheBuildEncodesExposition(t *testing.T) {
	created, err := NewManager(Config{
		Namespace:          "local",
		Subsystem:          "api",
		ServiceName:        "master",
		InstanceIP:         "192.0.2.1",
		PrometheusExporter: &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"},
		Aggregation:        &AggregationConfig{},
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := created.(*managerImpl)
	defer manager.Stop()

	payload, release, err := manager.snapshotCache.AcquirePayload(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !bytes.Contains(payload, []byte("local_api_monitor_snapshot_builds_total")) {
		t.Fatalf("pull payload omitted master internal metrics: %q", payload)
	}
	if len(manager.snapshotCache.current.Load().gzipPayload) == 0 {
		t.Fatal("pull cache omitted gzip payload")
	}
}

func TestAggregationBothTransportsShareGenerationWithCompleteSourceLabels(t *testing.T) {
	worker := aggregationTestRegistrySnapshot(t, "worker", "jobs", time.Unix(2, 0), func(app SnapshotAppender) error {
		if err := app.AppendScalar("work_total", Counter, 3, []SnapshotLabel{{Name: "queue", Value: "critical"}}); err != nil {
			return err
		}
		return app.AppendHistogram("latency_seconds", testClassicHistogram(2, false), []SnapshotLabel{{Name: "route", Value: "/jobs"}})
	})
	var providerCalls atomic.Int64
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		providerCalls.Add(1)
		return emit(SourceSnapshotResult{
			Source: SourceDescriptor{
				SourceID:    "worker-1",
				ServiceName: "worker-service",
				InstanceIP:  "192.0.2.2",
				CustomLabels: map[string]string{
					"zone": "west",
				},
			},
			Snapshot: worker,
		})
	}}

	created, err := NewManager(Config{
		Namespace:          "local",
		Subsystem:          "api",
		ServiceName:        "master",
		InstanceIP:         "192.0.2.1",
		CustomLabels:       map[string]string{"environment": "test"},
		RemoteWriteURL:     "http://127.0.0.1:9090/api/v1/write",
		PrometheusExporter: &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"},
		Aggregation:        &AggregationConfig{Providers: []SnapshotProvider{provider}},
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := created.(*managerImpl)
	defer manager.Stop()
	manager.RegisterCollector(snapshotStaticCollector{name: "local", collectTo: func(app SnapshotAppender) error {
		if err := app.AppendScalar("work_total", Counter, 2, []SnapshotLabel{{Name: "route", Value: "/local"}}); err != nil {
			return err
		}
		return app.AppendHistogram("latency_seconds", testClassicHistogram(1, false), []SnapshotLabel{{Name: "route", Value: "/local"}})
	}})

	pushEntry, releasePush, err := manager.snapshotCache.AcquireSnapshot(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePush()
	payload, releasePull, err := manager.snapshotCache.AcquirePayload(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePull()
	current := manager.snapshotCache.current.Load()
	if current == nil || current.generation != pushEntry.generation {
		t.Fatalf("push generation = %d, current pull generation = %#v", pushEntry.generation, current)
	}
	if got := providerCalls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want one shared build", got)
	}
	for _, name := range []string{
		"local_api_work_total",
		"local_api_latency_seconds",
		"worker_jobs_work_total",
		"worker_jobs_latency_seconds",
	} {
		if !bytes.Contains(payload, []byte(name)) {
			t.Fatalf("pull payload omitted family %q", name)
		}
	}

	wantLabels := map[string][]SnapshotLabel{
		"local_api_work_total": {
			{Name: "_instance_", Value: "192.0.2.1"},
			{Name: "_target_", Value: "master"},
			{Name: "environment", Value: "test"},
			{Name: "instance", Value: "192.0.2.1"},
			{Name: "route", Value: "/local"},
		},
		"local_api_latency_seconds": {
			{Name: "_instance_", Value: "192.0.2.1"},
			{Name: "_target_", Value: "master"},
			{Name: "environment", Value: "test"},
			{Name: "instance", Value: "192.0.2.1"},
			{Name: "route", Value: "/local"},
		},
		"worker_jobs_work_total": {
			{Name: "_instance_", Value: "192.0.2.2"},
			{Name: "_target_", Value: "worker-service"},
			{Name: "instance", Value: "192.0.2.2"},
			{Name: "queue", Value: "critical"},
			{Name: "zone", Value: "west"},
		},
		"worker_jobs_latency_seconds": {
			{Name: "_instance_", Value: "192.0.2.2"},
			{Name: "_target_", Value: "worker-service"},
			{Name: "instance", Value: "192.0.2.2"},
			{Name: "route", Value: "/jobs"},
			{Name: "zone", Value: "west"},
		},
	}
	internalFamilies := 0
	for _, family := range pushEntry.Families {
		if strings.Contains(family.Name, "_monitor_") {
			internalFamilies++
			if !strings.HasPrefix(family.Name, "local_api_monitor_") {
				t.Fatalf("non-master internal family %q", family.Name)
			}
		}
		if want, ok := wantLabels[family.Name]; ok {
			if family.SampleCount != 1 {
				t.Fatalf("family %q sample count = %d, want 1", family.Name, family.SampleCount)
			}
			got := aggregationPublishedLabels(pushEntry.snapshot, pushEntry.Samples[family.SampleStart])
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("family %q labels = %#v, want %#v", family.Name, got, want)
			}
		}
	}
	wantInternalFamilies := len(internalMetricFamilyNames) + len(aggregationInternalMetricFamilyNames)
	if internalFamilies != wantInternalFamilies {
		t.Fatalf("internal families = %d, want one master copy of %d", internalFamilies, wantInternalFamilies)
	}
}

func TestAggregationPartialProviderPublishesLocalGeneration(t *testing.T) {
	providerErr := errors.New("worker unavailable")
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		return emit(SourceSnapshotResult{
			Source: SourceDescriptor{SourceID: "worker-1"},
			Err:    providerErr,
		})
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation:    &AggregationConfig{Providers: []SnapshotProvider{provider}},
	})
	defer manager.Stop()
	manager.RegisterCollector(snapshotStaticCollector{name: "local", collectTo: func(app SnapshotAppender) error {
		return app.AppendScalar("ready", Gauge, 1, nil)
	}})

	entry, err := manager.snapshotCache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshotHasFamily(entry.snapshot, "local_api_ready") {
		t.Fatalf("partial generation omitted local family: %v", aggregationFamilyNames(entry.snapshot))
	}
}

func TestAggregationFatalProviderDoesNotReturnExpiredGeneration(t *testing.T) {
	var fail atomic.Bool
	fatalErr := errors.New("provider fatal")
	worker := aggregationTestRegistrySnapshot(t, "worker", "jobs", time.Unix(2, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 1, nil)
	})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		if fail.Load() {
			return fatalErr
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
	fail.Store(true)
	second, err := manager.snapshotCache.Get(context.Background(), cachePush)
	if second != nil || !errors.Is(err, fatalErr) {
		t.Fatalf("fatal rebuild = %#v/%v, want nil/provider fatal", second, err)
	}
	if current := manager.snapshotCache.current.Load(); current != nil {
		t.Fatalf("fatal rebuild restored stale generation %d", current.generation)
	}
}

func TestGatherRegistrySnapshotRemainsLocalBusinessOnlyWithActiveAggregation(t *testing.T) {
	var providerCalls atomic.Int64
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(context.Context, SnapshotEmitFunc) error {
		providerCalls.Add(1)
		return nil
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation:    &AggregationConfig{Providers: []SnapshotProvider{provider}},
	})
	defer manager.Stop()
	manager.RegisterCollector(snapshotStaticCollector{name: "local", collectTo: func(app SnapshotAppender) error {
		return app.AppendScalar("ready", Gauge, 1, nil)
	}})

	local, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := providerCalls.Load(); got != 0 {
		t.Fatalf("public registry gather called providers %d times", got)
	}
	if got := aggregationRegistryFamilyNames(local); !reflect.DeepEqual(got, []string{"ready"}) {
		t.Fatalf("public registry families = %v, want local business only", got)
	}
	for _, name := range aggregationRegistryFamilyNames(local) {
		if strings.HasPrefix(name, "monitor_") {
			t.Fatalf("public registry exposed internal family %q", name)
		}
	}

	if _, err := manager.snapshotCache.Get(context.Background(), cachePush); err != nil {
		t.Fatal(err)
	}
	if got := providerCalls.Load(); got != 1 {
		t.Fatalf("aggregate cache provider calls = %d, want 1", got)
	}
}

func TestAggregationCanonicalLimitsIntersectRegistryWhileExporterOnlyBoundsPayload(t *testing.T) {
	manager := newAggregationManagerForTest(t, Config{
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress:    "127.0.0.1:0",
			MaxSnapshotBytes: 1,
		},
		RegistryLimits: &RegistryLimits{
			MaxSnapshotSeries:      100,
			MaxSnapshotBytes:       2 << 20,
			MaxLabelsPerSeries:     11,
			MaxLabelBytesPerSeries: 1024,
		},
		Aggregation: &AggregationConfig{Limits: AggregationLimits{
			MaxSeries:              101,
			MaxSnapshotBytes:       3 << 20,
			MaxLabelsPerSeries:     13,
			MaxLabelBytesPerSeries: 2048,
		}},
	})
	defer manager.Stop()

	limits := manager.aggregationConfig.limits
	if limits.MaxSeries != 100 || limits.MaxSnapshotBytes != 2<<20 ||
		limits.MaxLabelsPerSeries != 11 || limits.MaxLabelBytesPerSeries != 1024 {
		t.Fatalf("effective canonical limits = %+v", limits)
	}
	if got := manager.config.Aggregation.Limits; !reflect.DeepEqual(got, limits) {
		t.Fatalf("owned public limits = %+v, want effective %+v", got, limits)
	}
	if built, err := manager.buildAggregatedSnapshotUnrecorded(context.Background()); err != nil || built == nil {
		t.Fatalf("canonical build was bounded by exporter payload limit: %#v/%v", built, err)
	}
	if entry, err := manager.snapshotCache.Get(context.Background(), cachePull); entry != nil || !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("encoded build = %#v/%v, want exporter payload ErrSnapshotLimit", entry, err)
	}
}

func TestAggregationGatherTimeoutCoversLocalAndProviderWork(t *testing.T) {
	const gatherTimeout = 100 * time.Millisecond
	var providerRemaining atomic.Int64
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(ctx context.Context, _ SnapshotEmitFunc) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			return errors.New("provider context has no deadline")
		}
		providerRemaining.Store(int64(time.Until(deadline)))
		<-ctx.Done()
		return ctx.Err()
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation: &AggregationConfig{
			Providers:     []SnapshotProvider{provider},
			GatherTimeout: gatherTimeout,
		},
	})
	defer manager.Stop()
	manager.RegisterCollector(snapshotStaticCollector{name: "slow-local", collectTo: func(app SnapshotAppender) error {
		time.Sleep(40 * time.Millisecond)
		return app.AppendScalar("ready", Gauge, 1, nil)
	}})

	started := time.Now()
	entry, err := manager.snapshotCache.Get(context.Background(), cachePush)
	elapsed := time.Since(started)
	if entry != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed aggregate = %#v/%v, want deadline exceeded", entry, err)
	}
	if remaining := time.Duration(providerRemaining.Load()); remaining <= 0 || remaining >= 80*time.Millisecond {
		t.Fatalf("provider remaining deadline = %v, want shared budget after local work", remaining)
	}
	if elapsed < 80*time.Millisecond || elapsed > 160*time.Millisecond {
		t.Fatalf("aggregate elapsed = %v, want one %v budget", elapsed, gatherTimeout)
	}
}

func TestAggregationStopClosesCacheBeforeWaitingForExporter(t *testing.T) {
	entered := make(chan struct{})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(ctx context.Context, _ SnapshotEmitFunc) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}}
	manager := newAggregationManagerForTest(t, Config{
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress:   "127.0.0.1:0",
			ShutdownTimeout: 300 * time.Millisecond,
		},
		Aggregation: &AggregationConfig{Providers: []SnapshotProvider{provider}},
	})

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	listener := newAggregationPipeListener(serverConn)
	exporter := &exporterServer{
		config:        *manager.exporterConfig,
		listener:      listener,
		cache:         manager.snapshotCache,
		semaphore:     make(chan struct{}, manager.exporterConfig.MaxConcurrentScrapes),
		internal:      manager.internal,
		onError:       func(error) {},
		onOutputError: func(error) {},
	}
	exporter.server = &http.Server{Handler: exporter}
	exporter.listening.Store(true)
	manager.exporter = exporter
	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		_ = exporter.server.Serve(listener)
	}()

	requestWritten := make(chan error, 1)
	go func() {
		_, _ = io.Copy(io.Discard, clientConn)
	}()
	go func() {
		_, err := clientConn.Write([]byte("GET /metrics HTTP/1.1\r\nHost: monitor\r\nConnection: close\r\n\r\n"))
		requestWritten <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("provider did not enter exporter cache build")
	}

	started := time.Now()
	manager.Stop()
	elapsed := time.Since(started)
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("Stop elapsed = %v, cache was not canceled before exporter shutdown wait", elapsed)
	}
	select {
	case err := <-requestWritten:
		if err != nil {
			t.Fatalf("write request: %v", err)
		}
	default:
	}
}

func TestAggregationTransportRejectsLocalBusinessConflictsWithoutEnablingStoreLimiter(t *testing.T) {
	t.Run("internal family", func(t *testing.T) {
		manager := newAggregationManagerForTest(t, Config{
			RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
			Aggregation:    &AggregationConfig{},
		})
		defer manager.Stop()
		if manager.limiter != nil || manager.registrationToken.limited {
			t.Fatal("aggregation-only remote transport enabled local store limiter")
		}
		manager.RegisterCollector(snapshotStaticCollector{name: "collision", collectTo: func(app SnapshotAppender) error {
			return app.AppendScalar(internalMetricSnapshotSeries, Gauge, 1, nil)
		}})
		if entry, err := manager.snapshotCache.Get(context.Background(), cachePush); entry != nil || !errors.Is(err, ErrReservedMetricName) {
			t.Fatalf("internal-family collision = %#v/%v, want ErrReservedMetricName", entry, err)
		}
	})

	t.Run("source label", func(t *testing.T) {
		manager := newAggregationManagerForTest(t, Config{
			CustomLabels:   map[string]string{"environment": "test"},
			RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
			Aggregation:    &AggregationConfig{},
		})
		defer manager.Stop()
		manager.RegisterCollector(snapshotStaticCollector{name: "collision", collectTo: func(app SnapshotAppender) error {
			return app.AppendScalar("ready", Gauge, 1, []SnapshotLabel{{Name: "environment", Value: "business"}})
		}})
		if entry, err := manager.snapshotCache.Get(context.Background(), cachePush); entry != nil || !errors.Is(err, ErrLabelConflict) {
			t.Fatalf("source/business label collision = %#v/%v, want ErrLabelConflict", entry, err)
		}
	})
}

func TestAggregationProviderCannotInjectInternalMetricFamily(t *testing.T) {
	injected := aggregationTestRegistrySnapshot(t, "local", "api", time.Unix(2, 0), func(app SnapshotAppender) error {
		return app.AppendScalar(internalMetricSnapshotSeries, Gauge, 99, nil)
	})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		return emit(SourceSnapshotResult{
			Source: SourceDescriptor{
				SourceID:     "worker-1",
				ServiceName:  "worker",
				InstanceIP:   "192.0.2.2",
				CustomLabels: map[string]string{"role": "worker"},
			},
			Snapshot: injected,
		})
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation:    &AggregationConfig{Providers: []SnapshotProvider{provider}},
	})
	defer manager.Stop()

	entry, err := manager.snapshotCache.Get(context.Background(), cachePush)
	if entry != nil || !errors.Is(err, ErrReservedMetricName) {
		t.Fatalf("provider internal injection = %#v/%v, want ErrReservedMetricName", entry, err)
	}
}

func TestAggregationProviderCannotAliasMasterInternalMetricSchema(t *testing.T) {
	tests := []struct {
		name       string
		familyName string
		histogram  bool
	}{
		{name: "scalar family", familyName: "snapshot_series"},
		{name: "histogram family", familyName: "snapshot_series", histogram: true},
		{name: "histogram bucket family", familyName: "snapshot_series_bucket"},
		{name: "histogram sum family", familyName: "snapshot_series_sum"},
		{name: "histogram count family", familyName: "snapshot_series_count"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			injected := aggregationTestRegistrySnapshot(t, "local", "api_monitor", time.Unix(2, 0), func(app SnapshotAppender) error {
				if test.histogram {
					return app.AppendHistogram(test.familyName, testClassicHistogram(1, false), nil)
				}
				return app.AppendScalar(test.familyName, Gauge, 99, nil)
			})
			provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
				return emit(SourceSnapshotResult{
					Source: SourceDescriptor{
						SourceID:    "worker-1",
						ServiceName: "worker",
						InstanceIP:  "192.0.2.2",
					},
					Snapshot: injected,
				})
			}}
			manager := newAggregationManagerForTest(t, Config{
				RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
				Aggregation:    &AggregationConfig{Providers: []SnapshotProvider{provider}},
			})
			defer manager.Stop()

			entry, err := manager.snapshotCache.Get(context.Background(), cachePush)
			if entry != nil || !errors.Is(err, ErrReservedMetricName) {
				t.Fatalf("provider canonical internal alias = %#v/%v, want ErrReservedMetricName", entry, err)
			}
		})
	}
}

func TestAggregationWithoutTransportPreservesRegistryInternalFamilySemantics(t *testing.T) {
	manager := newAggregationManagerForTest(t, Config{Aggregation: &AggregationConfig{}})
	defer manager.Stop()
	manager.RegisterCollector(snapshotStaticCollector{name: "business", collectTo: func(app SnapshotAppender) error {
		return app.AppendScalar(internalMetricSnapshotSeries, Gauge, 7, nil)
	}})

	value, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := aggregationRegistryFamilyNames(value); !reflect.DeepEqual(got, []string{internalMetricSnapshotSeries}) {
		t.Fatalf("registry-only internal-shaped business family = %v", got)
	}
}

func TestAggregationWithoutTransportStopCancelsManagerContext(t *testing.T) {
	manager := newAggregationManagerForTest(t, Config{Aggregation: &AggregationConfig{}})
	if manager.snapshotCache != nil || manager.aggregationRunner != nil {
		t.Fatal("no-transport aggregation unexpectedly has runtime objects")
	}
	manager.Stop()
	select {
	case <-manager.ctx.Done():
	default:
		t.Fatal("no-transport aggregation Stop left manager context active")
	}
}

func TestAggregationConcurrentPushAndPullUseOneCacheBuild(t *testing.T) {
	entered := make(chan struct{})
	releaseProvider := make(chan struct{})
	var providerCalls atomic.Int64
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(context.Context, SnapshotEmitFunc) error {
		if providerCalls.Add(1) == 1 {
			close(entered)
		}
		<-releaseProvider
		return nil
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL:     "http://127.0.0.1:9090/api/v1/write",
		PrometheusExporter: &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"},
		Aggregation:        &AggregationConfig{Providers: []SnapshotProvider{provider}},
	})
	defer manager.Stop()

	const requests = 32
	start := make(chan struct{})
	errs := make(chan error, requests)
	generations := make(chan uint64, requests)
	var wait sync.WaitGroup
	for index := range requests {
		wait.Add(1)
		go func(pull bool) {
			defer wait.Done()
			<-start
			if pull {
				payload, release, err := manager.snapshotCache.AcquirePayload(context.Background(), false)
				if err == nil {
					if len(payload) == 0 {
						err = errors.New("empty pull payload")
					}
					release()
				}
				if current := manager.snapshotCache.current.Load(); current != nil {
					generations <- current.generation
				}
				errs <- err
				return
			}
			entry, release, err := manager.snapshotCache.AcquireSnapshot(context.Background(), cachePush)
			if err == nil {
				generations <- entry.generation
				release()
			}
			errs <- err
		}(index%2 == 0)
	}
	close(start)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("shared provider build did not start")
	}
	close(releaseProvider)
	wait.Wait()
	close(errs)
	close(generations)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := providerCalls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want one concurrent build", got)
	}
	var generation uint64
	count := 0
	for got := range generations {
		count++
		if generation == 0 {
			generation = got
		}
		if got != generation {
			t.Fatalf("generation = %d, want shared %d", got, generation)
		}
	}
	if count != requests {
		t.Fatalf("generation results = %d, want %d", count, requests)
	}
}

func TestAggregationLocalCanonicalNamesAndLabelsMatchSingleManager(t *testing.T) {
	base := Config{
		Namespace:    "local",
		Subsystem:    "api",
		ServiceName:  "master",
		InstanceIP:   "192.0.2.1",
		CustomLabels: map[string]string{"environment": "test"},
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress: "127.0.0.1:0",
		},
	}
	single := newAggregationManagerForTest(t, base)
	defer single.Stop()
	aggregatedConfig := base
	aggregatedConfig.Aggregation = &AggregationConfig{}
	aggregated := newAggregationManagerForTest(t, aggregatedConfig)
	defer aggregated.Stop()
	for _, manager := range []*managerImpl{single, aggregated} {
		manager.RegisterCollector(snapshotStaticCollector{name: "business", collectTo: func(app SnapshotAppender) error {
			if err := app.AppendScalar("work_total", Counter, 4, []SnapshotLabel{{Name: "route", Value: "/v1"}}); err != nil {
				return err
			}
			return app.AppendHistogram("latency_seconds", testClassicHistogram(2, false), []SnapshotLabel{{Name: "route", Value: "/v1"}})
		}})
	}

	want, err := single.buildSnapshotUnrecorded(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, err := aggregated.buildAggregatedSnapshotUnrecorded(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotFamilies, wantFamilies := len(got.Families), len(want.Families)+len(aggregationInternalMetricFamilyNames); gotFamilies != wantFamilies {
		t.Fatalf("aggregate families = %d, want single %d + aggregation self %d",
			gotFamilies, len(want.Families), len(aggregationInternalMetricFamilyNames))
	}
	if gotSamples, wantSamples := len(got.Samples), len(want.Samples)+aggregationInternalMetricSeriesCount; gotSamples != wantSamples {
		t.Fatalf("aggregate samples = %d, want single %d + aggregation self %d",
			gotSamples, len(want.Samples), aggregationInternalMetricSeriesCount)
	}
	gotFamilies := make(map[string]snapshotFamily, len(got.Families))
	for _, family := range got.Families {
		gotFamilies[family.Name] = family
	}
	for familyIndex := range want.Families {
		wantFamily := want.Families[familyIndex]
		gotFamily, exists := gotFamilies[wantFamily.Name]
		if !exists {
			t.Fatalf("aggregate omitted single-manager family %q", wantFamily.Name)
		}
		if wantFamily.Name != gotFamily.Name || wantFamily.MetricType != gotFamily.MetricType || wantFamily.SampleCount != gotFamily.SampleCount {
			t.Fatalf("family %d aggregate=%+v single=%+v", familyIndex, gotFamily, wantFamily)
		}
		for offset := range wantFamily.SampleCount {
			wantSample := want.Samples[wantFamily.SampleStart+offset]
			gotSample := got.Samples[gotFamily.SampleStart+offset]
			wantLabels := aggregationPublishedLabels(want, wantSample)
			gotLabels := aggregationPublishedLabels(got, gotSample)
			if !reflect.DeepEqual(gotLabels, wantLabels) {
				t.Fatalf("family %q sample %d labels = %#v, want %#v", gotFamily.Name, offset, gotLabels, wantLabels)
			}
		}
	}
}

func TestAggregationManagerCollectsLocalMetricsIntoLiveAggregateBuilder(t *testing.T) {
	collector := &aggregationDirectBuilderTrackingCollector{}
	provider := &aggregationRunnerTestProvider{name: "builder-check", gather: func(context.Context, SnapshotEmitFunc) error {
		runtime.GC()
		if !collector.direct.Load() {
			return errors.New("local collector did not receive direct aggregate appender")
		}
		if collector.builder.Value() == nil {
			return errors.New("direct aggregate builder was not retained through provider collection")
		}
		return nil
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation:    &AggregationConfig{Providers: []SnapshotProvider{provider}},
	})
	defer manager.Stop()
	manager.RegisterCollector(collector)

	built, err := manager.buildAggregatedSnapshotUnrecorded(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snapshotHasFamily(built, "local_api_ready") {
		t.Fatalf("direct aggregate omitted local family: %v", aggregationFamilyNames(built))
	}
	builder := collector.builder
	built = nil
	deadline := time.Now().Add(5 * time.Second)
	for builder.Value() != nil && time.Now().Before(deadline) {
		runtime.GC()
		runtime.Gosched()
	}
	if builder.Value() != nil {
		t.Fatal("completed direct aggregation retained its builder")
	}
}

func TestAggregationPropagatesCustomSourceLabelConflictWithInternalMetrics(t *testing.T) {
	manager := newAggregationManagerForTest(t, Config{
		CustomLabels:   map[string]string{internalMetricLabelResult: "source"},
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation:    &AggregationConfig{},
	})
	defer manager.Stop()
	if entry, err := manager.snapshotCache.Get(context.Background(), cachePush); entry != nil || !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("custom/internal label conflict = %#v/%v, want ErrLabelConflict", entry, err)
	}
}

func TestAggregationStopWaitsForProviderThatIgnoresContext(t *testing.T) {
	entered := make(chan struct{})
	releaseProvider := make(chan struct{})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(context.Context, SnapshotEmitFunc) error {
		close(entered)
		<-releaseProvider
		return nil
	}}
	manager := newAggregationManagerForTest(t, Config{
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		Aggregation:    &AggregationConfig{Providers: []SnapshotProvider{provider}},
	})
	buildDone := make(chan error, 1)
	go func() {
		_, err := manager.snapshotCache.Get(context.Background(), cachePush)
		buildDone <- err
	}()
	<-entered
	stopDone := make(chan struct{})
	go func() {
		manager.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
		t.Fatal("Stop returned while provider ignored canceled context")
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseProvider)
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return after ignored-context provider completed")
	}
	if err := <-buildDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled build error = %v, want context.Canceled", err)
	}
}

func newAggregationManagerForTest(t *testing.T, config Config) *managerImpl {
	t.Helper()
	if config.Namespace == "" {
		config.Namespace = "local"
	}
	if config.Subsystem == "" {
		config.Subsystem = "api"
	}
	if config.ServiceName == "" {
		config.ServiceName = "master"
	}
	if config.InstanceIP == "" {
		config.InstanceIP = "192.0.2.1"
	}
	created, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	return created.(*managerImpl)
}

func snapshotHasFamily(value *snapshot, name string) bool {
	for _, family := range value.Families {
		if family.Name == name {
			return true
		}
	}
	return false
}

func aggregationRegistryFamilyNames(value *RegistrySnapshot) []string {
	families := value.Families()
	names := make([]string, len(families))
	for index, family := range families {
		names[index] = family.Name
	}
	return names
}

type aggregationPipeListener struct {
	conn     net.Conn
	accepted chan struct{}
	closed   chan struct{}
	once     sync.Once
}

type aggregationDirectBuilderTrackingCollector struct {
	builder weak.Pointer[snapshotBuilder]
	direct  atomic.Bool
}

func (*aggregationDirectBuilderTrackingCollector) Name() string { return "direct-builder" }
func (*aggregationDirectBuilderTrackingCollector) Collect() []Metric {
	panic("legacy Collect called for direct builder tracker")
}

func (c *aggregationDirectBuilderTrackingCollector) CollectTo(app SnapshotAppender) error {
	switch typed := app.(type) {
	case aggregationDirectSourceAppender:
		c.direct.Store(true)
		c.builder = weak.Make(typed.merger.builder)
	case businessSnapshotAppender:
		c.builder = weak.Make(typed.builder)
	}
	return app.AppendScalar("ready", Gauge, 1, nil)
}

func newAggregationPipeListener(conn net.Conn) *aggregationPipeListener {
	return &aggregationPipeListener{
		conn:     conn,
		accepted: make(chan struct{}),
		closed:   make(chan struct{}),
	}
}

func (l *aggregationPipeListener) Accept() (net.Conn, error) {
	select {
	case <-l.accepted:
		<-l.closed
		return nil, net.ErrClosed
	default:
		close(l.accepted)
		return l.conn, nil
	}
}

func (l *aggregationPipeListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
	})
	return nil
}

func (*aggregationPipeListener) Addr() net.Addr { return aggregationPipeAddr{} }

type aggregationPipeAddr struct{}

func (aggregationPipeAddr) Network() string { return "pipe" }
func (aggregationPipeAddr) String() string  { return "monitor-pipe" }
