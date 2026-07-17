package monitor

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func TestManagerWithoutExporterStartsNoHTTPServer(t *testing.T) {
	mgr, err := NewManager(exporterManagerConfig(nil))
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Stop)

	if impl.exporter != nil {
		t.Fatal("exporter started by default")
	}
	if impl.snapshotCache != nil {
		t.Fatal("default-off manager allocated a snapshot cache")
	}
	if err := mgr.Start(); err != nil {
		t.Fatalf("repeated default-off Start returned error: %v", err)
	}
}

func TestAcceptsGzip(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		want   bool
	}{
		{name: "absent"},
		{name: "plain", values: []string{"gzip"}, want: true},
		{name: "case insensitive", values: []string{"GZiP; Q=0.25"}, want: true},
		{name: "zero", values: []string{"gzip;q=0"}},
		{name: "wildcard", values: []string{"br, *;q=0.5"}, want: true},
		{name: "wildcard zero", values: []string{"*;q=0"}},
		{name: "explicit zero overrides wildcard", values: []string{"*;q=1, gzip;q=0"}},
		{name: "explicit positive overrides wildcard zero", values: []string{"*;q=0, gzip;q=.5"}, want: true},
		{name: "multiple header lines", values: []string{"br", "gzip;q=1"}, want: true},
		{name: "malformed", values: []string{"gzip;q=wat"}},
		{name: "negative", values: []string{"gzip;q=-0.1"}},
		{name: "too large", values: []string{"gzip;q=1.1"}},
		{name: "nan", values: []string{"gzip;q=NaN"}},
		{name: "infinite", values: []string{"gzip;q=Inf"}},
		{name: "unrelated", values: []string{"br, deflate"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := make(http.Header)
			for _, value := range tt.values {
				header.Add("Accept-Encoding", value)
			}
			if got := acceptsGzip(header); got != tt.want {
				t.Fatalf("acceptsGzip(%q) = %t, want %t", tt.values, got, tt.want)
			}
		})
	}
}

func TestExporterServesMetricsOverRealSocket(t *testing.T) {
	cfg := PrometheusExporterConfig{
		ListenAddress:     "127.0.0.1:0",
		ReadHeaderTimeout: 137 * time.Millisecond,
		WriteTimeout:      239 * time.Millisecond,
		IdleTimeout:       347 * time.Millisecond,
	}
	mgr := newStartedExporterManager(t, cfg)
	defer mgr.Stop()
	impl := mgr.(*managerImpl)

	counters := NewCounterCollector("counter", nil)
	counters.Inc("requests_total")
	mgr.RegisterCollector(counters)
	histograms := NewHistogramCollector("histogram", nil)
	histograms.RegisterHistogram("latency_seconds", []float64{0.1, 1})
	histograms.Observe("latency_seconds", 0.05)
	histograms.Observe("latency_seconds", 2)
	mgr.RegisterCollector(histograms)

	if got := impl.exporter.server.ReadHeaderTimeout; got != cfg.ReadHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout = %s, want %s", got, cfg.ReadHeaderTimeout)
	}
	if got := impl.exporter.server.WriteTimeout; got != cfg.WriteTimeout {
		t.Fatalf("WriteTimeout = %s, want %s", got, cfg.WriteTimeout)
	}
	if got := impl.exporter.server.IdleTimeout; got != cfg.IdleTimeout {
		t.Fatalf("IdleTimeout = %s, want %s", got, cfg.IdleTimeout)
	}
	if impl.exporter.server.Handler == http.DefaultServeMux {
		t.Fatal("exporter uses http.DefaultServeMux")
	}

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	plainResponse := doExporterRequest(t, client, http.MethodGet, impl.exporter.URL(), "")
	plain := readResponseBody(t, plainResponse)
	if plainResponse.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, body=%q", plainResponse.StatusCode, plain)
	}
	const contentType = "text/plain; version=0.0.4; charset=utf-8"
	if got := plainResponse.Header.Get("Content-Type"); got != contentType {
		t.Fatalf("Content-Type = %q, want %q", got, contentType)
	}
	if got := plainResponse.Header.Get("Content-Length"); got != strconv.Itoa(len(plain)) {
		t.Fatalf("GET Content-Length = %q, want %d", got, len(plain))
	}
	if plainResponse.Header.Get("Content-Encoding") != "" {
		t.Fatalf("identity GET Content-Encoding = %q", plainResponse.Header.Get("Content-Encoding"))
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(plain))
	if err != nil {
		t.Fatalf("parse exporter response: %v\n%s", err, plain)
	}
	if got := families["app_test_requests_total"].Metric[0].GetCounter().GetValue(); got != 1 {
		t.Fatalf("counter value = %v, want 1", got)
	}
	histogram := families["app_test_latency_seconds"].Metric[0].GetHistogram()
	if histogram.GetSampleCount() != 2 || histogram.GetSampleSum() != 2.05 {
		t.Fatalf("histogram = %+v, want count=2 sum=2.05", histogram)
	}

	gzipResponse := doExporterRequest(t, client, http.MethodGet, impl.exporter.URL(), "gzip")
	compressed := readResponseBody(t, gzipResponse)
	if gzipResponse.StatusCode != http.StatusOK {
		t.Fatalf("gzip GET status = %d", gzipResponse.StatusCode)
	}
	if got := gzipResponse.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("gzip Content-Encoding = %q", got)
	}
	if got := gzipResponse.Header.Get("Content-Length"); got != strconv.Itoa(len(compressed)) {
		t.Fatalf("gzip Content-Length = %q, want %d", got, len(compressed))
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	decompressed, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decompressed, plain) {
		t.Fatal("gzip payload does not decompress to the identity payload")
	}

	headResponse := doExporterRequest(t, client, http.MethodHead, impl.exporter.URL(), "gzip")
	headBody := readResponseBody(t, headResponse)
	if headResponse.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Fatalf("HEAD status/body = %d/%d, want 200/0", headResponse.StatusCode, len(headBody))
	}
	if got := headResponse.Header.Get("Content-Type"); got != gzipResponse.Header.Get("Content-Type") {
		t.Fatalf("HEAD Content-Type = %q, GET = %q", got, gzipResponse.Header.Get("Content-Type"))
	}
	if got := headResponse.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("HEAD Content-Encoding = %q", got)
	}
	if got := headResponse.Header.Get("Content-Length"); got != strconv.Itoa(len(compressed)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", got, len(compressed))
	}

	notFound := doExporterRequest(t, client, http.MethodGet, "http://"+impl.exporter.listener.Addr().String()+"/not-metrics", "")
	io.Copy(io.Discard, notFound.Body)
	notFound.Body.Close()
	if notFound.StatusCode != http.StatusNotFound {
		t.Fatalf("other path status = %d, want 404", notFound.StatusCode)
	}

	method := doExporterRequest(t, client, http.MethodPost, impl.exporter.URL(), "")
	io.Copy(io.Discard, method.Body)
	method.Body.Close()
	if method.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", method.StatusCode)
	}
	if got := method.Header.Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow = %q, want %q", got, "GET, HEAD")
	}
}

func TestExporterRejectsRequestsBeyondConcurrencyLimitWithoutBuilding(t *testing.T) {
	for _, maxConcurrent := range []int{0, 2} {
		maxConcurrent := maxConcurrent
		t.Run(strconv.Itoa(maxConcurrent), func(t *testing.T) {
			mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{
				ListenAddress:        "127.0.0.1:0",
				MaxConcurrentScrapes: maxConcurrent,
			}))
			if err != nil {
				t.Fatal(err)
			}
			collector := &countingSnapshotCollector{}
			mgr.RegisterCollector(collector)
			if err := mgr.Start(); err != nil {
				t.Fatal(err)
			}
			defer mgr.Stop()
			impl := mgr.(*managerImpl)
			limit := maxConcurrent
			if limit == 0 {
				limit = 4
			}

			block := make(chan struct{})
			impl.exporter.setBeforeWrite(func() { <-block })
			client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
			var wg sync.WaitGroup
			for range limit {
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp, requestErr := client.Get(impl.exporter.URL())
					if requestErr == nil {
						io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
					}
				}()
			}
			waitForInFlight(t, impl.exporter, int64(limit))

			start := time.Now()
			resp, err := client.Get(impl.exporter.URL())
			if err != nil {
				close(block)
				wg.Wait()
				t.Fatal(err)
			}
			body := readResponseBody(t, resp)
			if resp.StatusCode != http.StatusServiceUnavailable {
				close(block)
				wg.Wait()
				t.Fatalf("excess status = %d, body=%q", resp.StatusCode, body)
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				close(block)
				wg.Wait()
				t.Fatalf("excess scrape took %s, want immediate rejection", elapsed)
			}
			if got := collector.builds.Load(); got != 1 {
				close(block)
				wg.Wait()
				t.Fatalf("snapshot builds = %d, want one shared build", got)
			}

			close(block)
			wg.Wait()
			waitForInFlight(t, impl.exporter, 0)
			impl.exporter.setBeforeWrite(nil)
		})
	}
}

func TestExporterBindFailureAllowsSameManagerRetry(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: address}))
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	if err := mgr.Start(); err == nil {
		listener.Close()
		mgr.Stop()
		t.Fatal("Start accepted occupied port")
	}
	if impl.exporter != nil {
		listener.Close()
		mgr.Stop()
		t.Fatal("bind failure retained an exporter server")
	}
	if err := listener.Close(); err != nil {
		mgr.Stop()
		t.Fatal(err)
	}
	if err := mgr.Start(); err != nil {
		mgr.Stop()
		t.Fatalf("same-manager retry after releasing port: %v", err)
	}
	defer mgr.Stop()
	if impl.exporter == nil || !impl.exporter.listening.Load() {
		t.Fatal("retry did not start exporter")
	}
	resp, err := http.Get(impl.exporter.URL())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestExporterBindFailureMakesInitRollbackAndAllowsRetry(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	cfg := exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: address})
	if err := Init(cfg); err == nil {
		listener.Close()
		t.Fatal("Init accepted occupied port")
	}
	if getGlobalManager() != nil || getGlobalCounters() != nil || getGlobalHistograms() != nil || getGlobalLabeledCounters() != nil {
		listener.Close()
		t.Fatal("failed Init published partial globals")
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Init(cfg); err != nil {
		t.Fatalf("Init retry after releasing port: %v", err)
	}
	impl := getGlobalManager().(*managerImpl)
	if impl.exporter == nil || !impl.exporter.listening.Load() {
		t.Fatal("Init retry did not start exporter")
	}
}

func TestExporterMapsSnapshotFailuresWithoutPartialOrStaleOutput(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{name: "validation", err: errors.New("invalid custom metric"), wantStatus: http.StatusInternalServerError},
		{name: "snapshot limit", err: ErrSnapshotLimit, wantStatus: http.StatusServiceUnavailable},
		{name: "retired payload", err: ErrRetiredPayloadBusy, wantStatus: http.StatusServiceUnavailable},
		{name: "publish error", err: &snapshotPublishError{snapshot: &snapshot{}, cause: ErrRetiredPayloadBusy}, wantStatus: http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"}))
			if err != nil {
				t.Fatal(err)
			}
			impl := mgr.(*managerImpl)
			setSnapshotCacheBuild(impl.snapshotCache, func(context.Context) (*snapshot, error) {
				return nil, tt.err
			})
			if err := mgr.Start(); err != nil {
				t.Fatal(err)
			}
			defer mgr.Stop()

			resp, err := http.Get(impl.exporter.URL())
			if err != nil {
				t.Fatal(err)
			}
			body := readResponseBody(t, resp)
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d, body=%q", resp.StatusCode, tt.wantStatus, body)
			}
			if bytes.Contains(body, []byte("# TYPE")) {
				t.Fatalf("failure response contains partial exposition: %q", body)
			}
			if impl.snapshotCache.current.Load() != nil {
				t.Fatal("failed build published a current snapshot")
			}
		})
	}

	t.Run("expired snapshot is not fallback", func(t *testing.T) {
		mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{
			ListenAddress:    "127.0.0.1:0",
			SnapshotCacheTTL: time.Hour,
		}))
		if err != nil {
			t.Fatal(err)
		}
		collector := &countingSnapshotCollector{}
		mgr.RegisterCollector(collector)
		if err := mgr.Start(); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()
		impl := mgr.(*managerImpl)

		warm, err := http.Get(impl.exporter.URL())
		if err != nil {
			t.Fatal(err)
		}
		warmBody := readResponseBody(t, warm)
		if warm.StatusCode != http.StatusOK || !bytes.Contains(warmBody, []byte("app_test_builds_total")) {
			t.Fatalf("warm response status/body = %d/%q", warm.StatusCode, warmBody)
		}
		current := impl.snapshotCache.current.Load()
		if current == nil {
			t.Fatal("warm scrape did not publish a snapshot")
		}
		impl.snapshotCache.expire(current.generation)
		setSnapshotCacheBuild(impl.snapshotCache, func(context.Context) (*snapshot, error) {
			return nil, errors.New("replacement failed")
		})

		failed, err := http.Get(impl.exporter.URL())
		if err != nil {
			t.Fatal(err)
		}
		failedBody := readResponseBody(t, failed)
		if failed.StatusCode != http.StatusInternalServerError {
			t.Fatalf("failed replacement status = %d, body=%q", failed.StatusCode, failedBody)
		}
		if bytes.Contains(failedBody, []byte("app_test_builds_total")) {
			t.Fatalf("failed replacement served expired payload: %q", failedBody)
		}
	})
}

func TestExporterSnapshotFailureCallsErrorHandlerSafely(t *testing.T) {
	var callbackCalls atomic.Int64
	cfg := exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	cfg.ErrorHandler = func(err error) {
		if !strings.Contains(err.Error(), "snapshot exploded") {
			t.Errorf("ErrorHandler error = %v", err)
		}
		callbackCalls.Add(1)
		panic("callback panic must be recovered")
	}
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	setSnapshotCacheBuild(impl.snapshotCache, func(context.Context) (*snapshot, error) {
		return nil, errors.New("snapshot exploded")
	})
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}

	response, err := http.Get(impl.exporter.URL())
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("snapshot failure status = %d, want 500", response.StatusCode)
	}
	waitForAtomicAtLeast(t, &callbackCalls, 1)
	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("ErrorHandler calls = %d, want one", got)
	}
	mgr.Stop()
	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("normal Stop changed ErrorHandler calls to %d", got)
	}
}

func TestExporterWriteFailureReportsAsynchronouslyWithoutChangingHealth(t *testing.T) {
	sentinel := errors.New("response writer disconnected")
	callbackStarted := make(chan error, 1)
	releaseCallback := make(chan struct{})
	callbackDone := make(chan struct{})
	var callbackCalls atomic.Int64
	dispatcher := newExporterErrorDispatcher(func(err error) {
		callbackCalls.Add(1)
		callbackStarted <- err
		<-releaseCallback
		close(callbackDone)
		panic("output ErrorHandler panic must be recovered")
	})
	manager := &managerImpl{
		config:         Config{},
		exporterConfig: &PrometheusExporterConfig{},
		exporterErrors: dispatcher,
		internal:       &internalMetrics{},
	}
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		return nil, errors.New("unexpected cache build")
	})
	refs := publishWeakTrackedOutputSnapshot(t, cache)
	exporter := &exporterServer{
		config:        PrometheusExporterConfig{Path: "/metrics"},
		cache:         cache,
		semaphore:     make(chan struct{}, 1),
		internal:      manager.internal,
		onOutputError: manager.reportExporterOutputError,
	}
	exporter.listening.Store(true)
	manager.exporter = exporter
	if err := manager.healthCheck(); err != nil {
		t.Fatalf("health before write = %v", err)
	}

	writer := &failingResponseWriter{header: make(http.Header), err: sentinel}
	serveDone := make(chan struct{})
	go func() {
		exporter.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "http://example.test/metrics", nil))
		close(serveDone)
	}()
	select {
	case <-serveDone:
	case <-time.After(time.Second):
		close(releaseCallback)
		t.Fatal("ServeHTTP blocked on output ErrorHandler")
	}
	var callbackErr error
	select {
	case callbackErr = <-callbackStarted:
	case <-time.After(time.Second):
		close(releaseCallback)
		t.Fatal("output error was not delivered")
	}
	if !errors.Is(callbackErr, sentinel) {
		close(releaseCallback)
		t.Fatalf("ErrorHandler error = %v, want sentinel", callbackErr)
	}
	if writer.status != http.StatusOK {
		close(releaseCallback)
		t.Fatalf("committed status = %d, want 200", writer.status)
	}
	if got := manager.internal.exporterRequests[exporter200].Load(); got != 1 {
		close(releaseCallback)
		t.Fatalf("200 count = %d, want 1", got)
	}
	if got := manager.internal.exporterRequests[exporter500].Load(); got != 0 {
		close(releaseCallback)
		t.Fatalf("500 count = %d, want 0", got)
	}
	if got := manager.internal.metricErrors[errorSnapshot].Load(); got != 1 {
		close(releaseCallback)
		t.Fatalf("snapshot error count = %d, want 1", got)
	}
	if exporter.inFlight.Load() != 0 || manager.internal.exporterInFlight.Load() != 0 {
		close(releaseCallback)
		t.Fatalf("in-flight values = %d/%d, want 0/0", exporter.inFlight.Load(), manager.internal.exporterInFlight.Load())
	}
	if err := manager.healthCheck(); err != nil {
		close(releaseCallback)
		t.Fatalf("write failure changed health: %v", err)
	}

	cache.Close()
	forceTwoGCs()
	assertWeakSnapshotStorageCleared(t, refs)
	stopDone := make(chan struct{})
	go func() {
		dispatcher.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		close(releaseCallback)
		t.Fatal("dispatcher Stop blocked on output ErrorHandler")
	}
	close(releaseCallback)
	select {
	case <-callbackDone:
	case <-time.After(time.Second):
		t.Fatal("blocking output ErrorHandler did not finish")
	}
	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("ErrorHandler calls = %d, want 1", got)
	}
}

func TestExporterShortWriteReportsAsynchronouslyWithoutChangingHealth(t *testing.T) {
	callbackErrors := make(chan error, 1)
	dispatcher := newExporterErrorDispatcher(func(err error) {
		callbackErrors <- err
	})
	defer dispatcher.Stop()
	manager := &managerImpl{
		config:         Config{},
		exporterConfig: &PrometheusExporterConfig{},
		exporterErrors: dispatcher,
		internal:       &internalMetrics{},
	}
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		return nil, errors.New("unexpected cache build")
	})
	defer cache.Close()
	_ = publishWeakTrackedOutputSnapshot(t, cache)
	exporter := &exporterServer{
		config:        PrometheusExporterConfig{Path: "/metrics"},
		cache:         cache,
		semaphore:     make(chan struct{}, 1),
		internal:      manager.internal,
		onOutputError: manager.reportExporterOutputError,
	}
	exporter.listening.Store(true)
	manager.exporter = exporter

	writer := &failingResponseWriter{header: make(http.Header)}
	exporter.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "http://example.test/metrics", nil))

	select {
	case err := <-callbackErrors:
		if !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("ErrorHandler error = %v, want io.ErrShortWrite", err)
		}
	case <-time.After(time.Second):
		t.Fatal("short write error was not delivered")
	}
	if writer.status != http.StatusOK {
		t.Fatalf("committed status = %d, want 200", writer.status)
	}
	if got := manager.internal.exporterRequests[exporter200].Load(); got != 1 {
		t.Fatalf("200 count = %d, want 1", got)
	}
	if got := manager.internal.exporterRequests[exporter500].Load(); got != 0 {
		t.Fatalf("500 count = %d, want 0", got)
	}
	if got := manager.internal.metricErrors[errorSnapshot].Load(); got != 1 {
		t.Fatalf("snapshot error count = %d, want 1", got)
	}
	if exporter.inFlight.Load() != 0 || manager.internal.exporterInFlight.Load() != 0 {
		t.Fatalf("in-flight values = %d/%d, want 0/0", exporter.inFlight.Load(), manager.internal.exporterInFlight.Load())
	}
	if err := manager.healthCheck(); err != nil {
		t.Fatalf("short write changed health: %v", err)
	}
}

func TestExporterOutputErrorHandlerCanStopManagerReentrantly(t *testing.T) {
	sentinel := errors.New("reentrant writer failure")
	callbackDone := make(chan struct{})
	callbackErr := make(chan error, 1)
	var manager Manager
	config := exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		ShutdownTimeout: 200 * time.Millisecond,
	})
	config.ErrorHandler = func(err error) {
		callbackErr <- err
		manager.Stop()
		close(callbackDone)
	}
	var err error
	manager, err = NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(); err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	writer := &failingResponseWriter{header: make(http.Header), err: sentinel}
	started := time.Now()
	impl.exporter.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "http://example.test/metrics", nil))
	select {
	case <-callbackDone:
	case <-time.After(time.Second):
		t.Fatal("reentrant output ErrorHandler did not return")
	}
	if elapsed := time.Since(started); elapsed >= impl.exporter.config.ShutdownTimeout/2 {
		t.Fatalf("reentrant output ErrorHandler took %s", elapsed)
	}
	if got := <-callbackErr; !errors.Is(got, sentinel) {
		t.Fatalf("ErrorHandler error = %v, want sentinel", got)
	}
}

func TestExporterSharedBuildFailureCallsErrorHandlerOnce(t *testing.T) {
	collector := newBlockingErrorCollector(errors.New("shared build failed"))
	var callbackCalls atomic.Int64
	cfg := exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	cfg.ErrorHandler = func(error) { callbackCalls.Add(1) }
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterCollector(collector)
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	impl := mgr.(*managerImpl)

	results := make(chan exporterHTTPResult, 4)
	for range 4 {
		go func() {
			response, requestErr := http.Get(impl.exporter.URL())
			result := exporterHTTPResult{err: requestErr}
			if response != nil {
				result.status = response.StatusCode
				result.body, _ = io.ReadAll(response.Body)
				response.Body.Close()
			}
			results <- result
		}()
	}
	<-collector.started
	waitForInFlight(t, impl.exporter, 4)
	close(collector.release)
	for range 4 {
		result := <-results
		if result.err != nil || result.status != http.StatusInternalServerError {
			t.Fatalf("shared failure result = status %d err %v body %q", result.status, result.err, result.body)
		}
	}
	if got := collector.builds.Load(); got != 1 {
		t.Fatalf("snapshot builds = %d, want one", got)
	}
	waitForAtomicAtLeast(t, &callbackCalls, 1)
	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("ErrorHandler calls = %d, want one shared callback", got)
	}
}

func TestExporterSharedPublicationFailureCallsErrorHandlerOnce(t *testing.T) {
	collector := newThirdBuildBlockingCollector()
	var callbackCalls atomic.Int64
	cfg := exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:    "127.0.0.1:0",
		SnapshotCacheTTL: time.Hour,
	})
	cfg.ErrorHandler = func(error) { callbackCalls.Add(1) }
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterCollector(collector)
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	impl := mgr.(*managerImpl)

	_, releaseFirst, err := impl.snapshotCache.AcquirePayload(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	impl.snapshotCache.expire(impl.snapshotCache.current.Load().generation)
	second, err := impl.snapshotCache.Get(context.Background(), cachePush)
	if err != nil {
		releaseFirst()
		t.Fatal(err)
	}
	impl.snapshotCache.expire(second.generation)
	defer releaseFirst()

	results := make(chan exporterHTTPResult, 4)
	for range 4 {
		go func() {
			response, requestErr := http.Get(impl.exporter.URL())
			result := exporterHTTPResult{err: requestErr}
			if response != nil {
				result.status = response.StatusCode
				result.body, _ = io.ReadAll(response.Body)
				response.Body.Close()
			}
			results <- result
		}()
	}
	<-collector.thirdStarted
	waitForInFlight(t, impl.exporter, 4)
	competing, err := impl.snapshotCache.publish(&snapshot{textPayload: []byte("competing")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseCompeting, err := impl.snapshotCache.acquirePayload(competing, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseCompeting()
	close(collector.thirdRelease)
	for range 4 {
		result := <-results
		if result.err != nil || result.status != http.StatusServiceUnavailable {
			t.Fatalf("publication failure result = status %d err %v body %q", result.status, result.err, result.body)
		}
	}
	waitForAtomicAtLeast(t, &callbackCalls, 1)
	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("ErrorHandler calls = %d, want one shared callback", got)
	}
}

func TestExporterBusyPullPreflightReturns503WithoutBuild(t *testing.T) {
	collector := newThirdBuildBlockingCollector()
	var callbackCalls atomic.Int64
	cfg := exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:    "127.0.0.1:0",
		SnapshotCacheTTL: time.Hour,
	})
	cfg.ErrorHandler = func(error) { callbackCalls.Add(1) }
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterCollector(collector)
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	impl := mgr.(*managerImpl)

	_, releaseFirst, err := impl.snapshotCache.AcquirePayload(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFirst()
	impl.snapshotCache.expire(impl.snapshotCache.current.Load().generation)
	_, releaseSecond, err := impl.snapshotCache.AcquirePayload(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSecond()
	impl.snapshotCache.expire(impl.snapshotCache.current.Load().generation)

	buildsBefore := collector.builds.Load()
	response, err := http.Get(impl.exporter.URL())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(body, []byte(ErrRetiredPayloadBusy.Error())) {
		t.Fatalf("busy preflight response = status %d body %q, want 503 ErrRetiredPayloadBusy", response.StatusCode, body)
	}
	if got := collector.builds.Load() - buildsBefore; got != 0 {
		t.Fatalf("busy preflight request builds = %d, want 0", got)
	}
	if got := callbackCalls.Load(); got != 0 {
		t.Fatalf("busy preflight ErrorHandler calls = %d, want 0 without a build", got)
	}

	releaseFirst()
	close(collector.thirdRelease)
	response, err = http.Get(impl.exporter.URL())
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("recovery response status = %d, want 200", response.StatusCode)
	}
	if got := collector.builds.Load(); got != 3 {
		t.Fatalf("recovery builds = %d, want 3", got)
	}
}

func TestExporterErrorHandlerCanStopManagerWithoutShutdownTimeout(t *testing.T) {
	const shutdownTimeout = 200 * time.Millisecond
	var mgr Manager
	callbackDone := make(chan struct{})
	cfg := exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		ShutdownTimeout: shutdownTimeout,
	})
	cfg.ErrorHandler = func(error) {
		mgr.Stop()
		close(callbackDone)
	}
	var err error
	mgr, err = NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	setSnapshotCacheBuild(impl.snapshotCache, func(context.Context) (*snapshot, error) {
		return nil, errors.New("trigger reentrant stop")
	})
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, _ := http.Get(impl.exporter.URL())
		if response != nil {
			response.Body.Close()
		}
	}()
	select {
	case <-callbackDone:
	case <-time.After(time.Second):
		t.Fatal("reentrant ErrorHandler did not return")
	}
	if elapsed := time.Since(started); elapsed >= shutdownTimeout/2 {
		t.Fatalf("reentrant ErrorHandler took %s, indicating handler self-wait", elapsed)
	}
	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("request did not exit after reentrant Stop")
	}
}

func TestExporterAllCanceledWaitersSuppressAbandonedPublicationFailure(t *testing.T) {
	collector := newThirdBuildBlockingCollector()
	var callbackCalls atomic.Int64
	cfg := exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:    "127.0.0.1:0",
		SnapshotCacheTTL: time.Hour,
	})
	cfg.ErrorHandler = func(error) { callbackCalls.Add(1) }
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterCollector(collector)
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	impl := mgr.(*managerImpl)

	_, releaseFirst, err := impl.snapshotCache.AcquirePayload(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	impl.snapshotCache.expire(impl.snapshotCache.current.Load().generation)
	second, err := impl.snapshotCache.Get(context.Background(), cachePush)
	if err != nil {
		releaseFirst()
		t.Fatal(err)
	}
	impl.snapshotCache.expire(second.generation)
	defer releaseFirst()

	cancels := make([]context.CancelFunc, 0, 4)
	results := make(chan error, 4)
	for range 4 {
		requestCtx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, impl.exporter.URL(), nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			response, requestErr := http.DefaultClient.Do(request)
			if response != nil {
				response.Body.Close()
			}
			results <- requestErr
		}()
	}
	<-collector.thirdStarted
	waitForInFlight(t, impl.exporter, 4)
	competing, err := impl.snapshotCache.publish(&snapshot{textPayload: []byte("competing")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseCompeting, err := impl.snapshotCache.acquirePayload(competing, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseCompeting()
	for _, cancel := range cancels {
		cancel()
	}
	for range 4 {
		if err := <-results; err == nil {
			t.Fatal("canceled waiter unexpectedly succeeded")
		}
	}
	waitForInFlight(t, impl.exporter, 0)
	close(collector.thirdRelease)
	impl.snapshotCache.builds.Wait()
	if got := callbackCalls.Load(); got != 0 {
		t.Fatalf("ErrorHandler calls = %d, want abandoned cancellation suppressed", got)
	}
	if current := impl.snapshotCache.current.Load(); current != competing {
		t.Fatalf("abandoned build replaced competing generation: current %p, want %p", current, competing)
	}
}

func TestExporterBindFailureReportsErrorAsynchronously(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	cfg := exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: listener.Addr().String()})
	cfg.ErrorHandler = func(error) {
		close(callbackStarted)
		<-releaseCallback
	}
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	startResult := make(chan error, 1)
	go func() { startResult <- mgr.Start() }()
	select {
	case err := <-startResult:
		if err == nil {
			close(releaseCallback)
			mgr.Stop()
			t.Fatal("Start accepted occupied port")
		}
	case <-time.After(100 * time.Millisecond):
		close(releaseCallback)
		mgr.Stop()
		t.Fatal("Start waited for ErrorHandler")
	}
	select {
	case <-callbackStarted:
	case <-time.After(time.Second):
		close(releaseCallback)
		mgr.Stop()
		t.Fatal("bind failure did not invoke ErrorHandler")
	}
	close(releaseCallback)
	mgr.Stop()
}

func TestExporterErrorHandlerDispatchHasOneCallbackInFlight(t *testing.T) {
	var active atomic.Int64
	var maximum atomic.Int64
	var callbackCalls atomic.Int64
	var builds atomic.Int64
	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	var startOnce sync.Once
	cfg := exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	cfg.ErrorHandler = func(error) {
		callbackCalls.Add(1)
		current := active.Add(1)
		for {
			old := maximum.Load()
			if current <= old || maximum.CompareAndSwap(old, current) {
				break
			}
		}
		startOnce.Do(func() { close(callbackStarted) })
		<-releaseCallback
		active.Add(-1)
	}
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	setSnapshotCacheBuild(impl.snapshotCache, func(context.Context) (*snapshot, error) {
		return nil, fmt.Errorf("independent failure %d", builds.Add(1))
	})
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	first, err := http.Get(impl.exporter.URL())
	if err != nil {
		t.Fatal(err)
	}
	first.Body.Close()
	<-callbackStarted
	for range 32 {
		response, err := http.Get(impl.exporter.URL())
		if err != nil {
			close(releaseCallback)
			t.Fatal(err)
		}
		response.Body.Close()
	}
	if got := maximum.Load(); got != 1 {
		close(releaseCallback)
		t.Fatalf("concurrent ErrorHandler calls = %d, want one", got)
	}
	close(releaseCallback)
	waitForAtomicAtLeast(t, &callbackCalls, 33)
	if got := callbackCalls.Load(); got != 33 {
		t.Fatalf("ErrorHandler calls = %d, want one for each of 33 independent failures", got)
	}
	if got := builds.Load(); got != 33 {
		t.Fatalf("snapshot builds = %d, want 33 independent operations", got)
	}
}

func TestExporterRuntimeFailureIsDeliveredWhenSnapshotQueueIsBusy(t *testing.T) {
	firstCallback := make(chan struct{})
	releaseCallback := make(chan struct{})
	runtimeCallback := make(chan struct{}, 1)
	var callbackOnce sync.Once
	var active atomic.Int64
	var maximum atomic.Int64
	cfg := exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	cfg.ErrorHandler = func(err error) {
		current := active.Add(1)
		for {
			old := maximum.Load()
			if current <= old || maximum.CompareAndSwap(old, current) {
				break
			}
		}
		callbackOnce.Do(func() { close(firstCallback) })
		<-releaseCallback
		if strings.Contains(err.Error(), "accept tcp") || strings.Contains(err.Error(), "use of closed network connection") {
			select {
			case runtimeCallback <- struct{}{}:
			default:
			}
		}
		active.Add(-1)
	}
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	setSnapshotCacheBuild(impl.snapshotCache, func(context.Context) (*snapshot, error) {
		return nil, errors.New("queued snapshot failure")
	})
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}

	first, err := http.Get(impl.exporter.URL())
	if err != nil {
		t.Fatal(err)
	}
	first.Body.Close()
	<-firstCallback
	second, err := http.Get(impl.exporter.URL())
	if err != nil {
		close(releaseCallback)
		mgr.Stop()
		t.Fatal(err)
	}
	second.Body.Close()
	if err := impl.exporter.listener.Close(); err != nil {
		close(releaseCallback)
		mgr.Stop()
		t.Fatal(err)
	}
	waitForListening(t, impl.exporter, false)
	stopped := make(chan struct{})
	go func() {
		mgr.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		close(releaseCallback)
		t.Fatal("Stop blocked on ErrorHandler")
	}
	close(releaseCallback)
	select {
	case <-runtimeCallback:
	case <-time.After(time.Second):
		t.Fatal("runtime Serve failure was dropped behind snapshot errors")
	}
	if got := maximum.Load(); got != 1 {
		t.Fatalf("concurrent ErrorHandler calls = %d, want one", got)
	}
}

func TestExporterClientCancellationDoesNotCancelSharedBuild(t *testing.T) {
	collector := newBlockingSnapshotCollector()
	var callbackCalls atomic.Int64
	cfg := exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	cfg.ErrorHandler = func(error) { callbackCalls.Add(1) }
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterCollector(collector)
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	impl := mgr.(*managerImpl)

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstRequest, err := http.NewRequestWithContext(firstCtx, http.MethodGet, impl.exporter.URL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	firstResult := make(chan error, 1)
	go func() {
		response, requestErr := http.DefaultClient.Do(firstRequest)
		if response != nil {
			response.Body.Close()
		}
		firstResult <- requestErr
	}()
	<-collector.started

	secondResult := make(chan exporterHTTPResult, 1)
	go func() {
		response, requestErr := http.Get(impl.exporter.URL())
		result := exporterHTTPResult{err: requestErr}
		if response != nil {
			result.status = response.StatusCode
			result.body, _ = io.ReadAll(response.Body)
			response.Body.Close()
		}
		secondResult <- result
	}()
	waitForSnapshotBuildWaiters(t, impl.snapshotCache, 2)
	cancelFirst()
	close(collector.release)

	if err := <-firstResult; err == nil {
		t.Fatal("cancelled scrape unexpectedly succeeded")
	}
	second := <-secondResult
	if second.err != nil || second.status != http.StatusOK {
		t.Fatalf("shared scrape result = status %d, err %v, body %q", second.status, second.err, second.body)
	}
	if got := collector.builds.Load(); got != 1 {
		t.Fatalf("snapshot builds = %d, want one", got)
	}
	if err := impl.snapshotCache.ctx.Err(); err != nil {
		t.Fatalf("request cancellation canceled cache build context: %v", err)
	}
	if got := callbackCalls.Load(); got != 0 {
		t.Fatalf("client cancellation called ErrorHandler %d times", got)
	}
}

func TestExporterStopDuringSnapshotBuildCancelsCacheBeforeDetaching(t *testing.T) {
	collector := newBlockingSnapshotCollector()
	mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		ShutdownTimeout: 40 * time.Millisecond,
	}))
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterCollector(collector)
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, _ := http.Get(impl.exporter.URL())
		if response != nil {
			response.Body.Close()
		}
	}()
	<-collector.started

	stopDone := make(chan struct{})
	go func() {
		mgr.Stop()
		close(stopDone)
	}()
	select {
	case <-impl.snapshotCache.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel snapshot cache")
	}
	close(collector.release)
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("Stop did not finish after blocked build was released")
	}
	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("scrape did not exit after Stop")
	}
	if impl.snapshotCache.current.Load() != nil {
		t.Fatal("Stop retained cached snapshot")
	}
	waitForInFlight(t, impl.exporter, 0)
}

func TestExporterStopForceClosesSlowWriterAndIsConcurrentIdempotent(t *testing.T) {
	mgr := newStartedExporterManager(t, PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		ShutdownTimeout: 40 * time.Millisecond,
	})
	impl := mgr.(*managerImpl)
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	impl.exporter.setBeforeWrite(func() {
		enterOnce.Do(func() { close(entered) })
		<-release
	})
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, _ := http.Get(impl.exporter.URL())
		if response != nil {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
	}()
	<-entered

	started := time.Now()
	var stops sync.WaitGroup
	for range 8 {
		stops.Add(1)
		go func() {
			defer stops.Done()
			mgr.Stop()
		}()
	}
	stopped := make(chan struct{})
	go func() {
		stops.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("concurrent Stop calls did not return within the shutdown bound")
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("Stop took %s with a blocked writer", elapsed)
	}
	if impl.exporter.listening.Load() {
		t.Fatal("exporter still reports listening after Stop")
	}
	if impl.snapshotCache.current.Load() != nil {
		t.Fatal("Stop retained current snapshot")
	}
	select {
	case <-impl.ctx.Done():
	default:
		t.Fatal("Stop did not cancel manager context")
	}

	close(release)
	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("forced-close request did not release after test writer resumed")
	}
	waitForInFlight(t, impl.exporter, 0)
	mgr.Stop()
}

func TestExporterUnexpectedServeFailureMarksHealthWithoutStoppingRemoteWrite(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	var remoteRequests atomic.Int64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		remoteRequests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer remote.Close()

	var callbackCalls atomic.Int64
	cfg := exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	cfg.RemoteWriteURL = remote.URL
	cfg.RemoteWriteInterval = 10 * time.Millisecond
	cfg.ErrorHandler = func(error) {
		callbackCalls.Add(1)
		panic("callback panic must not escape")
	}
	if err := Init(cfg); err != nil {
		t.Fatal(err)
	}
	IncrementCounter("runtime_failure_total")
	waitForAtomicAtLeast(t, &remoteRequests, 1)
	impl := getGlobalManager().(*managerImpl)

	if err := impl.exporter.listener.Close(); err != nil {
		t.Fatal(err)
	}
	waitForListening(t, impl.exporter, false)
	waitForAtomicAtLeast(t, &callbackCalls, 1)
	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("ErrorHandler calls = %d, want one", got)
	}
	if err := HealthCheck(); err == nil || !strings.Contains(err.Error(), "exporter") {
		t.Fatalf("HealthCheck after Serve failure = %v, want exporter error", err)
	}
	select {
	case <-impl.ctx.Done():
		t.Fatal("runtime exporter failure canceled manager context")
	default:
	}
	baseline := remoteRequests.Load()
	waitForAtomicAtLeast(t, &remoteRequests, baseline+1)

	status := GetStatus()
	if status["exporter_listening"] != false {
		t.Fatalf("exporter_listening = %#v, want false", status["exporter_listening"])
	}
	lastError, errorOK := status["last_exporter_error"].(string)
	lastErrorTime, timeOK := status["last_exporter_error_time"].(string)
	if !errorOK || lastError == "" || !timeOK || lastErrorTime == "" {
		t.Fatalf("runtime failure status missing error fields: %#v", status)
	}
	if _, err := time.Parse(time.RFC3339Nano, lastErrorTime); err != nil {
		t.Fatalf("last_exporter_error_time = %q: %v", lastErrorTime, err)
	}
	Shutdown()
	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("normal Stop reported another exporter error: calls=%d", got)
	}
}

func TestExporterStatusDisabledPreStartListeningCachedAndPostStop(t *testing.T) {
	Shutdown()
	status := GetStatus()
	if status["initialized"] != false || status["error"] == "" {
		t.Fatalf("uninitialized status = %#v", status)
	}

	disabled, err := NewManager(exporterManagerConfig(nil))
	if err != nil {
		t.Fatal(err)
	}
	disabledStatus := make(map[string]interface{})
	disabled.(*managerImpl).addExporterStatus(disabledStatus)
	if disabledStatus["exporter_enabled"] != false {
		t.Fatalf("disabled status = %#v", disabledStatus)
	}
	disabled.Stop()

	mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:    "127.0.0.1:0",
		SnapshotCacheTTL: time.Hour,
	}))
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	counters := NewCounterCollector("counter", nil)
	counters.Inc("status_total")
	mgr.RegisterCollector(counters)

	preStart := make(map[string]interface{})
	impl.addExporterStatus(preStart)
	assertExporterStatus(t, preStart, true, false, "", "/metrics", false, 1)
	if err := impl.exporterHealth(); err == nil {
		t.Fatal("pre-start enabled exporter reported healthy")
	}
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	listening := make(map[string]interface{})
	impl.addExporterStatus(listening)
	assertExporterStatus(t, listening, true, true, impl.exporter.listener.Addr().String(), "/metrics", false, 1)

	response, err := http.Get(impl.exporter.URL())
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	cached := make(map[string]interface{})
	impl.addExporterStatus(cached)
	assertExporterStatus(t, cached, true, true, impl.exporter.listener.Addr().String(), "/metrics", true, 1)
	if err := impl.exporterHealth(); err != nil {
		t.Fatalf("listening exporter health = %v", err)
	}

	mgr.Stop()
	postStop := make(map[string]interface{})
	impl.addExporterStatus(postStop)
	assertExporterStatus(t, postStop, true, false, impl.exporter.listener.Addr().String(), "/metrics", false, 0)
	if err := impl.exporterHealth(); err == nil {
		t.Fatal("stopped exporter reported healthy")
	}
}

func TestExporterDefaultServeMuxIsIsolated(t *testing.T) {
	path := "/default-mux-only-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	http.DefaultServeMux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	mgr := newStartedExporterManager(t, PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	defer mgr.Stop()
	impl := mgr.(*managerImpl)
	response, err := http.Get("http://" + impl.exporter.listener.Addr().String() + path)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("default-mux-only path status = %d, want 404", response.StatusCode)
	}
}

func TestExporterRejectsNonExactRawRequestPathsWithoutRedirect(t *testing.T) {
	mgr := newStartedExporterManager(t, PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	defer mgr.Stop()
	address := mgr.(*managerImpl).exporter.listener.Addr().String()

	for _, requestTarget := range []string{
		"//metrics",
		"/./metrics",
		"/metrics/.",
		"/metrics//",
		"/metrics/../metrics",
		"/metrics/%2e%2e/metrics",
	} {
		t.Run(requestTarget, func(t *testing.T) {
			response := doRawExporterRequest(t, address, requestTarget)
			if response.status != http.StatusNotFound {
				t.Fatalf("raw target %q status = %d, want 404; Location=%q body=%q", requestTarget, response.status, response.header.Get("Location"), response.body)
			}
			if location := response.header.Get("Location"); location != "" {
				t.Fatalf("raw target %q redirected to %q", requestTarget, location)
			}
		})
	}

	exact := doRawExporterRequest(t, address, "/metrics?probe=1")
	if exact.status != http.StatusOK {
		t.Fatalf("exact raw path with query status = %d, want 200; body=%q", exact.status, exact.body)
	}
}

func TestExporterServesCanonicalCustomASCIIPathOverRealSocket(t *testing.T) {
	const customPath = "/internal/metrics-v1._~"
	mgr := newStartedExporterManager(t, PrometheusExporterConfig{
		ListenAddress: "127.0.0.1:0",
		Path:          customPath,
	})
	defer mgr.Stop()
	exporter := mgr.(*managerImpl).exporter

	response := doRawExporterRequest(t, exporter.listener.Addr().String(), customPath+"?probe=1")
	if response.status != http.StatusOK {
		t.Fatalf("custom path status = %d, want 200; body=%q", response.status, response.body)
	}
	wrongPath := doRawExporterRequest(t, exporter.listener.Addr().String(), "/metrics")
	if wrongPath.status != http.StatusNotFound || wrongPath.header.Get("Location") != "" {
		t.Fatalf("default path response = status %d Location %q, want 404 without redirect", wrongPath.status, wrongPath.header.Get("Location"))
	}
}

func TestExporterRepeatedStartIsConcurrentAndIdempotent(t *testing.T) {
	mgr := newStartedExporterManager(t, PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	defer mgr.Stop()
	impl := mgr.(*managerImpl)
	wantExporter := impl.exporter
	wantAddress := wantExporter.listener.Addr().String()

	var starts sync.WaitGroup
	errorsFound := make(chan error, 16)
	for range 16 {
		starts.Add(1)
		go func() {
			defer starts.Done()
			if err := mgr.Start(); err != nil {
				errorsFound <- err
			}
		}()
	}
	starts.Wait()
	close(errorsFound)
	for err := range errorsFound {
		t.Fatalf("repeated Start returned error: %v", err)
	}
	if impl.exporter != wantExporter || impl.exporter.listener.Addr().String() != wantAddress {
		t.Fatal("repeated Start replaced the exporter or listener")
	}
	response, err := http.Get(impl.exporter.URL())
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
}

func TestExporterOneHundredFullListenerLifecyclesCleanConnections(t *testing.T) {
	for iteration := range 100 {
		func() {
			mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"}))
			if err != nil {
				t.Fatalf("iteration %d NewManager: %v", iteration, err)
			}
			defer mgr.Stop()
			if err := mgr.Start(); err != nil {
				t.Fatalf("iteration %d Start: %v", iteration, err)
			}
			impl := mgr.(*managerImpl)
			exporter := impl.exporter
			address := exporter.listener.Addr().String()
			conn, err := net.Dial("tcp", address)
			if err != nil {
				t.Fatalf("iteration %d dial: %v", iteration, err)
			}
			defer conn.Close()
			reader := bufio.NewReader(conn)
			if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: keep-alive\r\n\r\n", exporter.config.Path, address); err != nil {
				t.Fatalf("iteration %d request write: %v", iteration, err)
			}
			response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
			if err != nil {
				t.Fatalf("iteration %d response read: %v", iteration, err)
			}
			if _, err := io.Copy(io.Discard, response.Body); err != nil {
				response.Body.Close()
				t.Fatalf("iteration %d response body: %v", iteration, err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("iteration %d status = %d, want 200", iteration, response.StatusCode)
			}

			mgr.Stop()
			if exporter.listening.Load() {
				t.Fatalf("iteration %d exporter still listening", iteration)
			}
			if got := exporter.inFlight.Load(); got != 0 {
				t.Fatalf("iteration %d inFlight = %d, want 0", iteration, got)
			}
			if impl.snapshotCache.current.Load() != nil {
				t.Fatalf("iteration %d retained cached snapshot", iteration)
			}
			if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatalf("iteration %d read deadline: %v", iteration, err)
			}
			_, readErr := reader.ReadByte()
			if readErr == nil {
				t.Fatalf("iteration %d keep-alive connection remained open after Stop", iteration)
			}
			var networkErr net.Error
			if errors.As(readErr, &networkErr) && networkErr.Timeout() {
				t.Fatalf("iteration %d keep-alive connection timed out instead of closing: %v", iteration, readErr)
			}
			if reopened, err := net.DialTimeout("tcp", address, 50*time.Millisecond); err == nil {
				reopened.Close()
				t.Fatalf("iteration %d listener accepted a connection after Stop", iteration)
			}
		}()
	}
}

func TestExporterInvalidBindAddressRecordsHealthAndStatus(t *testing.T) {
	mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{ListenAddress: "not-a-listen-address"}))
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	startErr := mgr.Start()
	if startErr == nil {
		mgr.Stop()
		t.Fatal("Start accepted invalid listen address")
	}
	if impl.exporter != nil {
		mgr.Stop()
		t.Fatal("invalid bind address retained exporter state")
	}
	healthErr := impl.exporterHealth()
	if healthErr == nil || !strings.Contains(healthErr.Error(), startErr.Error()) {
		mgr.Stop()
		t.Fatalf("exporter health = %v, want bind error %v", healthErr, startErr)
	}
	status := make(map[string]interface{})
	impl.addExporterStatus(status)
	if status["exporter_enabled"] != true || status["exporter_listening"] != false ||
		status["exporter_address"] != "" || status["last_exporter_error"] != startErr.Error() {
		mgr.Stop()
		t.Fatalf("bind failure status = %#v", status)
	}
	mgr.Stop()
}

func TestExporterConcurrentScrapeExpiryStatusAndStop(t *testing.T) {
	mgr, err := NewManager(exporterManagerConfig(&PrometheusExporterConfig{
		ListenAddress:    "127.0.0.1:0",
		SnapshotCacheTTL: time.Millisecond,
		ShutdownTimeout:  30 * time.Millisecond,
	}))
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterCollector(&countingSnapshotCollector{})
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	client := &http.Client{
		Timeout:   100 * time.Millisecond,
		Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true},
	}
	warm, err := client.Get(impl.exporter.URL())
	if err != nil {
		mgr.Stop()
		t.Fatal(err)
	}
	warm.Body.Close()

	start := make(chan struct{})
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for range 20 {
				response, requestErr := client.Get(impl.exporter.URL())
				if requestErr == nil {
					io.Copy(io.Discard, response.Body)
					response.Body.Close()
				}
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		<-start
		for range 200 {
			status := make(map[string]interface{})
			impl.addExporterStatus(status)
			_ = impl.exporterHealth()
		}
	}()
	close(start)
	time.Sleep(2 * time.Millisecond)
	mgr.Stop()
	workers.Wait()
	client.CloseIdleConnections()
	waitForInFlight(t, impl.exporter, 0)
	if impl.snapshotCache.current.Load() != nil {
		t.Fatal("race stress retained current snapshot after Stop")
	}
}

func exporterManagerConfig(exporter *PrometheusExporterConfig) Config {
	return Config{
		Namespace:          "app",
		Subsystem:          "test",
		ServiceName:        "svc",
		InstanceIP:         "127.0.0.1",
		PrometheusExporter: exporter,
	}
}

func newStartedExporterManager(t *testing.T, cfg PrometheusExporterConfig) Manager {
	t.Helper()
	mgr, err := NewManager(exporterManagerConfig(&cfg))
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Start(); err != nil {
		mgr.Stop()
		t.Fatal(err)
	}
	return mgr
}

func doExporterRequest(t *testing.T, client *http.Client, method, url, acceptEncoding string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if acceptEncoding != "" {
		request.Header.Set("Accept-Encoding", acceptEncoding)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func readResponseBody(t *testing.T, response *http.Response) []byte {
	t.Helper()
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return body
}

type rawHTTPResponse struct {
	status int
	header http.Header
	body   []byte
}

func doRawExporterRequest(t *testing.T, address, requestTarget string) rawHTTPResponse {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", requestTarget, address); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return rawHTTPResponse{status: response.StatusCode, header: response.Header, body: body}
}

func waitForInFlight(t *testing.T, exporter *exporterServer, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if exporter.inFlight.Load() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("in-flight = %d, want %d", exporter.inFlight.Load(), want)
}

func waitForListening(t *testing.T, exporter *exporterServer, want bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if exporter.listening.Load() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("listening = %t, want %t", exporter.listening.Load(), want)
}

func waitForAtomicAtLeast(t *testing.T, value *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if value.Load() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("value = %d, want at least %d", value.Load(), want)
}

func setSnapshotCacheBuild(cache *snapshotCache, build func(context.Context) (*snapshot, error)) {
	cache.buildGate.Lock()
	cache.build = build
	cache.buildGate.Unlock()
}

type failingResponseWriter struct {
	header http.Header
	status int
	err    error
}

func (w *failingResponseWriter) Header() http.Header { return w.header }

func (w *failingResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *failingResponseWriter) Write([]byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return 0, w.err
}

func publishWeakTrackedOutputSnapshot(t *testing.T, cache *snapshotCache) weakSnapshotStorageRefs {
	t.Helper()
	built, refs := newWeakTrackedSnapshot()
	built.CapturedAt = time.Now()
	if _, err := cache.publish(built); err != nil {
		t.Fatal(err)
	}
	return refs
}

func assertExporterStatus(t *testing.T, status map[string]interface{}, enabled, listening bool, address, path string, cached bool, stored int64) {
	t.Helper()
	if status["exporter_enabled"] != enabled || status["exporter_listening"] != listening ||
		status["exporter_address"] != address || status["exporter_path"] != path ||
		status["snapshot_cached"] != cached || status["stored_series"] != stored {
		t.Fatalf("unexpected exporter status: %#v", status)
	}
	if _, ok := status["estimated_store_bytes"].(int64); !ok {
		t.Fatalf("estimated_store_bytes missing or wrong type: %#v", status)
	}
}

type countingSnapshotCollector struct {
	builds atomic.Int64
}

type blockingSnapshotCollector struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	builds  atomic.Int64
}

type blockingErrorCollector struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	builds  atomic.Int64
	err     error
}

type thirdBuildBlockingCollector struct {
	builds       atomic.Int64
	thirdStarted chan struct{}
	thirdRelease chan struct{}
}

func newThirdBuildBlockingCollector() *thirdBuildBlockingCollector {
	return &thirdBuildBlockingCollector{thirdStarted: make(chan struct{}), thirdRelease: make(chan struct{})}
}

func (*thirdBuildBlockingCollector) Name() string      { return "third-build-blocking" }
func (*thirdBuildBlockingCollector) Collect() []Metric { return nil }

func (c *thirdBuildBlockingCollector) CollectTo(appender SnapshotAppender) error {
	build := c.builds.Add(1)
	if build == 3 {
		close(c.thirdStarted)
		<-c.thirdRelease
	}
	return appender.AppendScalar("builds_total", Counter, float64(build), nil)
}

func newBlockingErrorCollector(err error) *blockingErrorCollector {
	return &blockingErrorCollector{started: make(chan struct{}), release: make(chan struct{}), err: err}
}

func (*blockingErrorCollector) Name() string      { return "blocking-error" }
func (*blockingErrorCollector) Collect() []Metric { return nil }

func (c *blockingErrorCollector) CollectTo(SnapshotAppender) error {
	c.builds.Add(1)
	c.once.Do(func() { close(c.started) })
	<-c.release
	return c.err
}

func newBlockingSnapshotCollector() *blockingSnapshotCollector {
	return &blockingSnapshotCollector{started: make(chan struct{}), release: make(chan struct{})}
}

func (*blockingSnapshotCollector) Name() string      { return "blocking" }
func (*blockingSnapshotCollector) Collect() []Metric { return nil }

func (c *blockingSnapshotCollector) CollectTo(appender SnapshotAppender) error {
	c.builds.Add(1)
	c.once.Do(func() { close(c.started) })
	<-c.release
	return appender.AppendScalar("shared_total", Counter, 1, nil)
}

type exporterHTTPResult struct {
	status int
	body   []byte
	err    error
}

func (*countingSnapshotCollector) Name() string      { return "counting" }
func (*countingSnapshotCollector) Collect() []Metric { return nil }

func (c *countingSnapshotCollector) CollectTo(appender SnapshotAppender) error {
	c.builds.Add(1)
	return appender.AppendScalar("builds_total", Counter, 1, nil)
}
