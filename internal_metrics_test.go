package monitor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/prometheus/prompb"
)

func TestInternalMetricsUseOnlyFixedLabelValues(t *testing.T) {
	metrics := &internalMetrics{}
	metrics.recordMetricError(errorLabelConflict)
	metrics.recordMetricError(errorLabelConflict)
	metrics.recordSnapshotResult(snapshotSuccess, 10*time.Millisecond, 100, 4096)

	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Now(),
		namespace:  "app",
		subsystem:  "test",
		maxBytes:   4 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := metrics.CollectTo(builder); err != nil {
		t.Fatal(err)
	}
	built, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}

	assertInternalSeriesValue(t, built, "monitor_metric_errors_total", map[string]string{"reason": "label_conflict"}, 2)
	assertInternalSeriesValue(t, built, "monitor_snapshot_builds_total", map[string]string{"result": "success"}, 1)
	assertInternalSeriesValue(t, built, "monitor_snapshot_build_duration_seconds", nil, 0.01)
	assertInternalSeriesValue(t, built, "monitor_snapshot_series", nil, 100)
	assertInternalSeriesValue(t, built, "monitor_snapshot_bytes", map[string]string{"kind": "canonical"}, 4096)
	assertNoUnexpectedInternalLabelValues(t, built)
	if got, want := len(built.Samples), internalMetricSeriesCount; got != want {
		t.Fatalf("internal series count = %d, want %d", got, want)
	}
}

func TestInternalMetricFamilyAllowlistMatchesCollectedFamilies(t *testing.T) {
	wantNames := [11]string{
		"monitor_snapshot_builds_total",
		"monitor_snapshot_build_duration_seconds",
		"monitor_snapshot_series",
		"monitor_snapshot_bytes",
		"monitor_snapshot_cache_requests_total",
		"monitor_exporter_requests_total",
		"monitor_exporter_requests_in_flight",
		"monitor_metric_errors_total",
		"monitor_dropped_series_total",
		"monitor_remote_write_batches_total",
		"monitor_remote_write_batch_series",
	}
	if !reflect.DeepEqual(internalMetricFamilyNames, wantNames) {
		t.Fatalf("internal family allowlist = %#v, want %#v", internalMetricFamilyNames, wantNames)
	}
	seen := make(map[string]struct{}, len(internalMetricFamilyNames))
	for _, name := range internalMetricFamilyNames {
		if !isInternalMetricFamily(name) {
			t.Fatalf("allowlisted family %q was not recognized", name)
		}
		if _, duplicate := seen[name]; duplicate {
			t.Fatalf("duplicate internal family %q", name)
		}
		seen[name] = struct{}{}
	}

	metrics := &internalMetrics{}
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Now(),
		namespace:  "app",
		subsystem:  "test",
		maxBytes:   4 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := metrics.CollectTo(builder); err != nil {
		t.Fatal(err)
	}
	built, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(built.Families), len(internalMetricFamilyNames); got != want {
		t.Fatalf("collected family count = %d, want %d", got, want)
	}
	if got, want := len(built.Samples), internalMetricSeriesCount; got != want {
		t.Fatalf("collected series count = %d, want %d", got, want)
	}
	for _, family := range built.Families {
		baseName := strings.TrimPrefix(family.Name, "app_test_")
		if _, ok := seen[baseName]; !ok {
			t.Fatalf("collected family %q missing from allowlist", baseName)
		}
	}
	if isInternalMetricFamily("monitor_snapshot_builds_total_business") || isInternalMetricFamily("business_monitor_snapshot_builds_total") {
		t.Fatal("adjacent business family was treated as internal")
	}
}

func TestInternalMetricLabelAllowlistAndAllowedCommonLabels(t *testing.T) {
	wantNames := [5]string{"result", "kind", "consumer", "code", "reason"}
	if internalMetricLabelNames != wantNames {
		t.Fatalf("internal label allowlist = %#v, want %#v", internalMetricLabelNames, wantNames)
	}
	for _, name := range internalMetricLabelNames {
		if !isInternalMetricLabelName(name) {
			t.Fatalf("allowlisted internal label %q was not recognized", name)
		}
	}

	manager, err := NewManager(Config{
		Namespace:    "app",
		Subsystem:    "test",
		ServiceName:  "svc",
		InstanceIP:   "127.0.0.1",
		CustomLabels: map[string]string{"region": "west"},
	})
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	defer impl.Stop()
	built, err := impl.buildSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := encodeExposition(built, 8<<20); err != nil {
		t.Fatal(err)
	}
	family := parseExposition(t, built.textPayload)["app_test_"+internalMetricSnapshotBuilds]
	if family == nil || len(family.Metric) != int(snapshotResultCount) {
		t.Fatalf("snapshot build family = %#v", family)
	}
	for _, metric := range family.Metric {
		labels := make(map[string]string, len(metric.Label))
		for _, label := range metric.Label {
			labels[label.GetName()] = label.GetValue()
		}
		if labels["region"] != "west" {
			t.Fatalf("self metric labels = %#v, want region=west", labels)
		}
	}
}

func TestInternalMetricRecordersAreZeroAllocation(t *testing.T) {
	metrics := &internalMetrics{}
	allocations, measured := measuredAllocsPerRun(1000, func() {
		metrics.recordMetricError(errorInvalidName)
		metrics.recordDroppedSeries(dropSeriesLimit)
		metrics.recordSnapshotResult(snapshotSuccess, time.Millisecond, 10, 1024)
		metrics.recordSnapshotEncoding(2048, 512, nil)
		metrics.recordCacheRequest(cachePush, cacheHit)
		metrics.recordExporterRequest(exporter200)
		metrics.addExporterInFlight(1)
		metrics.addExporterInFlight(-1)
		metrics.recordRemoteWriteBatch(remoteWriteSuccess, 10)
	})
	if measured && allocations != 0 {
		t.Fatalf("record allocations = %g, want 0", allocations)
	}
}

func TestInternalMetricsCollectToIsZeroAllocation(t *testing.T) {
	metrics := &internalMetrics{}
	appender := discardInternalSnapshotAppender{}
	allocations, measured := measuredAllocsPerRun(1000, func() {
		if err := metrics.CollectTo(appender); err != nil {
			panic(err)
		}
	})
	if measured && allocations != 0 {
		t.Fatalf("CollectTo allocations = %g, want 0", allocations)
	}
}

func TestSnapshotMetricsUpdateOnlyTheNextBuild(t *testing.T) {
	manager := newSnapshotOnlyManager(t)
	defer manager.Stop()

	first, err := manager.buildSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertInternalSeriesValue(t, first, "monitor_snapshot_builds_total", map[string]string{"result": "success"}, 0)

	second, err := manager.buildSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertInternalSeriesValue(t, second, "monitor_snapshot_builds_total", map[string]string{"result": "success"}, 1)
	assertInternalSeriesValue(t, second, "monitor_snapshot_series", nil, float64(len(first.Samples)))
	assertInternalSeriesValue(t, second, "monitor_snapshot_bytes", map[string]string{"kind": "canonical"}, float64(first.EstimatedBytes))
	if got := manager.internal.snapshotBuilds[snapshotSuccess].Load(); got != 2 {
		t.Fatalf("recorded snapshot builds = %d, want 2", got)
	}
}

func TestSnapshotFailureAppearsInNextSuccessfulBuild(t *testing.T) {
	collector := &toggleSnapshotErrorCollector{}
	manager := newSnapshotOnlyManager(t, collector)
	defer manager.Stop()

	collector.fail.Store(true)
	if _, err := manager.buildSnapshot(context.Background()); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("build error = %v, want ErrDuplicateSeries", err)
	}
	collector.fail.Store(false)
	built, err := manager.buildSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertInternalSeriesValue(t, built, "monitor_snapshot_builds_total", map[string]string{"result": "validation_failure"}, 1)
	assertInternalSeriesValue(t, built, "monitor_metric_errors_total", map[string]string{"reason": "snapshot"}, 1)
	if got := classifySnapshotError(ErrRetiredPayloadBusy); got != snapshotLimitFailure {
		t.Fatalf("retired payload classification = %d, want limit failure", got)
	}
}

func TestInternalMetricsCacheRequestsAreExact(t *testing.T) {
	metrics := &internalMetrics{}
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		return &snapshot{CapturedAt: time.Now()}, nil
	})
	defer cache.Close()
	cache.onRequest = metrics.recordCacheRequest
	now := time.Unix(1_700_000_000, 0)
	cache.now = func() time.Time { return now }

	if _, err := cache.Get(context.Background(), cachePush); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Get(context.Background(), cachePush); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Get(context.Background(), cachePull); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := cache.Get(context.Background(), cachePull); err != nil {
		t.Fatal(err)
	}

	if got := metrics.cacheRequests[cachePush][cacheMiss].Load(); got != 1 {
		t.Fatalf("push misses = %d, want 1", got)
	}
	if got := metrics.cacheRequests[cachePush][cacheHit].Load(); got != 1 {
		t.Fatalf("push hits = %d, want 1", got)
	}
	if got := metrics.cacheRequests[cachePull][cacheHit].Load(); got != 1 {
		t.Fatalf("pull hits = %d, want 1", got)
	}
	if got := metrics.cacheRequests[cachePull][cacheMiss].Load(); got != 1 {
		t.Fatalf("pull misses = %d, want 1", got)
	}
}

func TestSnapshotCachePublicationLimitRecordsOneBuildResult(t *testing.T) {
	metrics := &internalMetrics{}
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		return &snapshot{CapturedAt: time.Now(), textPayload: []byte("payload")}, nil
	})
	defer cache.Close()
	now := time.Unix(1_700_000_000, 0)
	cache.now = func() time.Time { return now }

	first, err := cache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFirst()

	now = now.Add(2 * time.Hour)
	second, err := cache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSecond()

	cache.onBuildResult = metrics.recordSnapshotBuild
	now = now.Add(2 * time.Hour)
	if _, err := cache.Get(context.Background(), cachePush); !errors.Is(err, ErrRetiredPayloadBusy) {
		t.Fatalf("third generation error = %v, want ErrRetiredPayloadBusy", err)
	}
	if got := metrics.snapshotBuilds[snapshotLimitFailure].Load(); got != 1 {
		t.Fatalf("limit builds = %d, want 1", got)
	}
	if got := metrics.snapshotBuilds[snapshotSuccess].Load(); got != 0 {
		t.Fatalf("successful builds = %d, want 0", got)
	}
	if got := metrics.metricErrors[errorSnapshot].Load(); got != 1 {
		t.Fatalf("snapshot errors = %d, want 1", got)
	}
}

func TestSnapshotEncodingBytesAppearNextAndFailuresClearStaleValues(t *testing.T) {
	collector := &toggleSnapshotErrorCollector{}
	manager, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:    "127.0.0.1:0",
		SnapshotCacheTTL: time.Hour,
	}))
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	defer impl.Stop()
	impl.RegisterCollector(collector)
	now := time.Unix(1_700_000_000, 0)
	impl.snapshotCache.now = func() time.Time { return now }

	first, err := impl.snapshotCache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatal(err)
	}
	assertInternalSeriesValue(t, first.snapshot, "monitor_snapshot_bytes", map[string]string{"kind": "text"}, 0)
	assertInternalSeriesValue(t, first.snapshot, "monitor_snapshot_bytes", map[string]string{"kind": "gzip"}, 0)
	firstText, firstGzip := int64(len(first.textPayload)), int64(len(first.gzipPayload))
	if firstText == 0 || firstGzip == 0 {
		t.Fatalf("encoded payload lengths = %d/%d, want non-zero", firstText, firstGzip)
	}

	now = now.Add(2 * time.Hour)
	second, err := impl.snapshotCache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatal(err)
	}
	assertInternalSeriesValue(t, second.snapshot, "monitor_snapshot_bytes", map[string]string{"kind": "text"}, float64(firstText))
	assertInternalSeriesValue(t, second.snapshot, "monitor_snapshot_bytes", map[string]string{"kind": "gzip"}, float64(firstGzip))

	collector.fail.Store(true)
	now = now.Add(2 * time.Hour)
	if _, err := impl.snapshotCache.Get(context.Background(), cachePull); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("failed build error = %v, want ErrDuplicateSeries", err)
	}
	if got := impl.internal.snapshotBytes[snapshotText].Load(); got != 0 {
		t.Fatalf("text bytes after failure = %d, want 0", got)
	}
	if got := impl.internal.snapshotBytes[snapshotGzip].Load(); got != 0 {
		t.Fatalf("gzip bytes after failure = %d, want 0", got)
	}

	collector.fail.Store(false)
	third, err := impl.snapshotCache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatal(err)
	}
	assertInternalSeriesValue(t, third.snapshot, "monitor_snapshot_bytes", map[string]string{"kind": "text"}, 0)
	assertInternalSeriesValue(t, third.snapshot, "monitor_snapshot_bytes", map[string]string{"kind": "gzip"}, 0)
}

func TestInternalMetricsExporterRecordsEveryStatusOnce(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		buildError error
		wantCode   exporterCode
	}{
		{name: "not found", method: http.MethodGet, path: "/other", wantCode: exporter404},
		{name: "method", method: http.MethodPost, path: "/metrics", wantCode: exporter405},
		{name: "build failure", method: http.MethodGet, path: "/metrics", buildError: errors.New("invalid snapshot"), wantCode: exporter500},
		{name: "snapshot limit", method: http.MethodGet, path: "/metrics", buildError: ErrSnapshotLimit, wantCode: exporter503},
		{name: "retired payload", method: http.MethodGet, path: "/metrics", buildError: ErrRetiredPayloadBusy, wantCode: exporter503},
		{name: "get", method: http.MethodGet, path: "/metrics", wantCode: exporter200},
		{name: "head", method: http.MethodHead, path: "/metrics", wantCode: exporter200},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			metrics := &internalMetrics{}
			cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
				if test.buildError != nil {
					return nil, test.buildError
				}
				return &snapshot{CapturedAt: time.Now(), textPayload: []byte("ok"), gzipPayload: []byte("gzip")}, nil
			})
			defer cache.Close()
			exporter := &exporterServer{
				config:    PrometheusExporterConfig{Path: "/metrics"},
				cache:     cache,
				semaphore: make(chan struct{}, 1),
				internal:  metrics,
			}
			request := httptest.NewRequest(test.method, "http://example.test"+test.path, nil)
			response := httptest.NewRecorder()
			exporter.ServeHTTP(response, request)
			if got := metrics.exporterRequests[test.wantCode].Load(); got != 1 {
				t.Fatalf("code count = %d, want 1 (status=%d)", got, response.Code)
			}
			if got := sumAtomicCounters(metrics.exporterRequests[:]); got != 1 {
				t.Fatalf("total exporter request counts = %d, want 1", got)
			}
			if got := metrics.exporterInFlight.Load(); got != 0 {
				t.Fatalf("internal in-flight = %d, want 0", got)
			}
			if got := exporter.inFlight.Load(); got != 0 {
				t.Fatalf("exporter in-flight = %d, want 0", got)
			}
		})
	}
}

func TestInternalMetricsExporterConcurrentLimitAndInFlight(t *testing.T) {
	metrics := &internalMetrics{}
	started := make(chan struct{})
	release := make(chan struct{})
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		close(started)
		<-release
		return &snapshot{CapturedAt: time.Now(), textPayload: []byte("ok")}, nil
	})
	defer cache.Close()
	exporter := &exporterServer{
		config:    PrometheusExporterConfig{Path: "/metrics"},
		cache:     cache,
		semaphore: make(chan struct{}, 1),
		internal:  metrics,
	}

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		exporter.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://example.test/metrics", nil))
		firstDone <- response
	}()
	<-started
	if got := metrics.exporterInFlight.Load(); got != 1 {
		t.Fatalf("accepted request in-flight = %d, want 1", got)
	}

	overLimit := httptest.NewRecorder()
	exporter.ServeHTTP(overLimit, httptest.NewRequest(http.MethodGet, "http://example.test/metrics", nil))
	if overLimit.Code != http.StatusServiceUnavailable {
		t.Fatalf("over-limit status = %d, want 503", overLimit.Code)
	}
	if got := metrics.exporterInFlight.Load(); got != 1 {
		t.Fatalf("over-limit request changed in-flight to %d", got)
	}
	close(release)
	first := <-firstDone
	if first.Code != http.StatusOK {
		t.Fatalf("accepted status = %d, want 200", first.Code)
	}
	if got := metrics.exporterInFlight.Load(); got != 0 {
		t.Fatalf("final in-flight = %d, want 0", got)
	}
	if got := metrics.exporterRequests[exporter200].Load(); got != 1 {
		t.Fatalf("200 count = %d, want 1", got)
	}
	if got := metrics.exporterRequests[exporter503].Load(); got != 1 {
		t.Fatalf("503 count = %d, want 1", got)
	}
}

func TestInternalMetricsExactPathWrapperRecords404(t *testing.T) {
	metrics := &internalMetrics{}
	handler := exactExporterPathHandler{
		path:     "/metrics",
		next:     http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected next handler") }),
		internal: metrics,
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://example.test/metrics/", nil))
	if response.Code != http.StatusNotFound || metrics.exporterRequests[exporter404].Load() != 1 {
		t.Fatalf("status/count = %d/%d, want 404/1", response.Code, metrics.exporterRequests[exporter404].Load())
	}
}

func TestInternalMetricsRemoteWriteRecordsTerminalBatchResults(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		recorder := newRemoteWriteRecorder(t, nil)
		defer recorder.Close()
		manager := newRemoteWriteManager(t, recorder.URL(), 2, nil)
		if err := manager.writeSnapshot(context.Background(), sequenceSnapshot(5)); err != nil {
			t.Fatal(err)
		}
		if got := manager.internal.remoteWriteBatches[remoteWriteSuccess].Load(); got != 3 {
			t.Fatalf("successful batches = %d, want 3", got)
		}
		if got := manager.internal.remoteWriteBatches[remoteWriteFailure].Load(); got != 0 {
			t.Fatalf("failed batches = %d, want 0", got)
		}
		if got := manager.internal.remoteWriteBatchSeries.Load(); got != 1 {
			t.Fatalf("last batch series = %d, want 1", got)
		}
	})

	t.Run("terminal retry failure", func(t *testing.T) {
		recorder := newRemoteWriteRecorder(t, func(_ int, _ *prompb.WriteRequest) int {
			return http.StatusInternalServerError
		})
		defer recorder.Close()
		manager := newRemoteWriteManager(t, recorder.URL(), 2, nil)
		if err := manager.writeSnapshot(context.Background(), sequenceSnapshot(2)); err == nil {
			t.Fatal("writeSnapshot unexpectedly succeeded")
		}
		if got := len(recorder.Requests()); got != 2 {
			t.Fatalf("requests including retry = %d, want 2", got)
		}
		if got := manager.internal.remoteWriteBatches[remoteWriteFailure].Load(); got != 1 {
			t.Fatalf("terminal failed batches = %d, want 1", got)
		}
		if got := manager.internal.remoteWriteBatches[remoteWriteSuccess].Load(); got != 0 {
			t.Fatalf("successful batches = %d, want 0", got)
		}
		if got := manager.internal.remoteWriteBatchSeries.Load(); got != 2 {
			t.Fatalf("failed batch series = %d, want 2", got)
		}
	})

	t.Run("empty snapshot", func(t *testing.T) {
		manager := newPushOnlyRemoteWriteManager(t, "", nil)
		if err := manager.writeSnapshot(context.Background(), &snapshot{}); err != nil {
			t.Fatal(err)
		}
		if got := sumAtomicCounters(manager.internal.remoteWriteBatches[:]); got != 0 {
			t.Fatalf("empty snapshot batch count = %d, want 0", got)
		}
	})
}

func TestManagerStatusAndHealthDelegation(t *testing.T) {
	t.Run("global nil", func(t *testing.T) {
		withGlobalManager(t, nil)
		if err := HealthCheck(); err == nil {
			t.Fatal("HealthCheck succeeded without a global manager")
		}
		want := map[string]interface{}{"initialized": false, "error": "monitor system not initialized"}
		if status := GetStatus(); !reflect.DeepEqual(status, want) {
			t.Fatalf("status = %#v, want %#v", status, want)
		}
	})

	t.Run("other manager", func(t *testing.T) {
		withGlobalManager(t, stubManager{})
		if err := HealthCheck(); err != nil {
			t.Fatalf("HealthCheck = %v", err)
		}
		if got, want := GetStatus(), map[string]interface{}{"initialized": true}; !reflect.DeepEqual(got, want) {
			t.Fatalf("status = %#v, want %#v", got, want)
		}
	})

	t.Run("default off", func(t *testing.T) {
		manager := newSnapshotOnlyManager(t)
		defer manager.Stop()
		if err := manager.healthCheck(); err != nil {
			t.Fatalf("healthCheck = %v", err)
		}
		status := manager.status()
		for key, want := range map[string]interface{}{
			"initialized":           true,
			"exporter_enabled":      false,
			"exporter_listening":    false,
			"exporter_address":      "",
			"snapshot_cached":       false,
			"stored_series":         int64(0),
			"estimated_store_bytes": int64(0),
		} {
			if got := status[key]; got != want {
				t.Fatalf("status[%q] = %#v, want %#v in %#v", key, got, want, status)
			}
		}
	})

	t.Run("bind failure", func(t *testing.T) {
		manager, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "not-a-listen-address"}))
		if err != nil {
			t.Fatal(err)
		}
		impl := manager.(*managerImpl)
		defer impl.Stop()
		startErr := impl.Start()
		if startErr == nil {
			t.Fatal("Start accepted invalid bind address")
		}
		if err := impl.healthCheck(); err == nil || !strings.Contains(err.Error(), startErr.Error()) {
			t.Fatalf("health/start errors = %v/%v", err, startErr)
		}
		status := impl.status()
		if status["exporter_listening"] != false || status["last_exporter_error"] != startErr.Error() {
			t.Fatalf("status = %#v", status)
		}
	})
}

func TestExporterRuntimeFailureDoesNotCancelManagerOrRemoteWrite(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	manager := newRemoteWriteManager(t, recorder.URL(), 2, nil)
	if err := manager.Start(); err != nil {
		t.Fatal(err)
	}
	runtimeErr := errors.New("serve failed")
	if !manager.exporter.rememberFailure(runtimeErr) {
		t.Fatal("runtime exporter failure was not recorded")
	}
	status := manager.status()
	if status["exporter_listening"] != false || status["last_exporter_error"] != runtimeErr.Error() {
		t.Fatalf("status = %#v", status)
	}
	if err := manager.healthCheck(); err == nil || !strings.Contains(err.Error(), runtimeErr.Error()) {
		t.Fatalf("healthCheck = %v", err)
	}
	if manager.ctx.Err() != nil {
		t.Fatalf("manager context = %v, want active", manager.ctx.Err())
	}
	if err := manager.writeSnapshot(context.Background(), sequenceSnapshot(1)); err != nil {
		t.Fatalf("remote write after exporter failure = %v", err)
	}
}

func TestInternalMetricsRemainVisibleAtHardSeriesLimit(t *testing.T) {
	withGlobalManager(t, nil)
	config := exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		MaxStoredSeries: 1,
	})
	if err := Init(config); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Shutdown)
	if err := TryAddCounter("accepted_total", 1); err != nil {
		t.Fatal(err)
	}
	IncrementCounter("dropped_total")

	manager := getGlobalManager().(*managerImpl)
	built, err := manager.buildSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertInternalSeriesValue(t, built, "monitor_dropped_series_total", map[string]string{"reason": "series_limit"}, 1)
	assertInternalSeriesValue(t, built, "monitor_metric_errors_total", map[string]string{"reason": "series_limit"}, 1)
	if got := manager.limiter.series.Load(); got != 1 {
		t.Fatalf("business stored series = %d, want 1", got)
	}
}

func TestInternalMetricsConcurrentRecordingCollectionStatusHTTPAndRemoteWrite(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	manager := newRemoteWriteManager(t, recorder.URL(), 10, nil)
	cache := manager.snapshotCache
	exporter := &exporterServer{
		config:    PrometheusExporterConfig{Path: "/metrics"},
		cache:     cache,
		semaphore: make(chan struct{}, 4),
		internal:  manager.internal,
	}

	var group sync.WaitGroup
	group.Add(4)
	go func() {
		defer group.Done()
		for range 100 {
			manager.internal.recordMetricError(errorInvalidLabels)
			manager.internal.recordCacheRequest(cachePush, cacheHit)
		}
	}()
	go func() {
		defer group.Done()
		for range 20 {
			_, _ = manager.buildSnapshot(context.Background())
			_ = manager.status()
		}
	}()
	go func() {
		defer group.Done()
		for range 20 {
			response := httptest.NewRecorder()
			exporter.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://example.test/metrics", nil))
		}
	}()
	go func() {
		defer group.Done()
		for range 20 {
			_ = manager.writeSnapshot(context.Background(), sequenceSnapshot(1))
		}
	}()
	group.Wait()
	if got := manager.internal.exporterInFlight.Load(); got != 0 {
		t.Fatalf("in-flight = %d, want 0", got)
	}
}

type toggleSnapshotErrorCollector struct {
	fail atomic.Bool
}

func (*toggleSnapshotErrorCollector) Name() string      { return "toggle-error" }
func (*toggleSnapshotErrorCollector) Collect() []Metric { return nil }

func (c *toggleSnapshotErrorCollector) CollectTo(SnapshotAppender) error {
	if c.fail.Load() {
		return ErrDuplicateSeries
	}
	return nil
}

type stubManager struct{}

func (stubManager) Start() error                { return nil }
func (stubManager) Stop()                       {}
func (stubManager) RegisterCollector(Collector) {}
func (stubManager) GetMetrics() []Metric        { return nil }

type discardInternalSnapshotAppender struct{}

func (discardInternalSnapshotAppender) AppendScalar(string, MetricType, float64, []SnapshotLabel) error {
	return nil
}

func (discardInternalSnapshotAppender) AppendHistogram(string, *dto.Histogram, []SnapshotLabel) error {
	return nil
}

func withGlobalManager(t *testing.T, manager Manager) {
	t.Helper()
	globalMu.Lock()
	previous := globalManager
	globalManager = manager
	globalMu.Unlock()
	t.Cleanup(func() {
		globalMu.Lock()
		globalManager = previous
		globalMu.Unlock()
	})
}

func sequenceSnapshot(count int) *snapshot {
	built := &snapshot{
		CapturedAt: time.Unix(1_700_000_000, 0),
		Families: []snapshotFamily{{
			Name:        "app_test_value",
			MetricType:  Gauge,
			SampleCount: uint32(count),
		}},
		Samples: make([]snapshotSample, count),
		Labels:  make([]snapshotLabel, count),
	}
	for index := range count {
		built.Samples[index] = snapshotSample{Value: float64(index), LabelStart: uint32(index), LabelCount: 1}
		built.Labels[index] = snapshotLabel{Name: "id", Value: fmt.Sprint(index)}
	}
	return built
}

func assertInternalSeriesValue(t *testing.T, built *snapshot, baseName string, wantLabels map[string]string, want float64) {
	t.Helper()
	familyName := "app_test_" + baseName
	for _, family := range built.Families {
		if family.Name != familyName {
			continue
		}
		for index := int(family.SampleStart); index < int(family.SampleStart+family.SampleCount); index++ {
			sample := built.Samples[index]
			var labels map[string]string
			if sample.LabelCount != 0 {
				labels = make(map[string]string, sample.LabelCount)
			}
			start := int(sample.LabelStart)
			for _, label := range built.Labels[start : start+int(sample.LabelCount)] {
				labels[label.Name] = label.Value
			}
			if reflect.DeepEqual(labels, wantLabels) {
				if sample.Value != want {
					t.Fatalf("%s%v = %g, want %g", familyName, wantLabels, sample.Value, want)
				}
				return
			}
		}
	}
	t.Fatalf("series %s%v not found", familyName, wantLabels)
}

func assertNoUnexpectedInternalLabelValues(t *testing.T, built *snapshot) {
	t.Helper()
	allowed := map[string]map[string]bool{
		"reason": {
			"invalid_name": true, "invalid_labels": true, "label_conflict": true,
			"non_monotonic_counter": true, "snapshot": true, "series_limit": true,
		},
		"result": {
			"success": true, "validation_failure": true, "limit_failure": true,
			"hit": true, "miss": true, "failure": true,
		},
		"consumer": {"push": true, "pull": true},
		"kind":     {"canonical": true, "text": true, "gzip": true},
		"code":     {"200": true, "404": true, "405": true, "500": true, "503": true},
	}
	for _, label := range built.Labels {
		values, constrained := allowed[label.Name]
		if constrained && !values[label.Value] {
			t.Fatalf("unexpected internal label %s=%q", label.Name, label.Value)
		}
	}
}

func sumAtomicCounters(counters []atomic.Uint64) uint64 {
	var total uint64
	for index := range counters {
		total += counters[index].Load()
	}
	return total
}
