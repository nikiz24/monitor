package monitor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestLabeledCounterExistingSeriesUpdateDoesNotAllocate(t *testing.T) {
	collector := NewLabeledCounterCollector("alloc", nil)
	collector.Inc("requests", "method", "GET", "status", "200")

	allocs, measured := measuredAllocsPerRun(1000, func() {
		collector.Inc("requests", "method", "GET", "status", "200")
	})
	if measured && allocs != 0 {
		t.Fatalf("existing labeled counter increment allocated %.2f times per call, want 0", allocs)
	}
}

func TestLabeledCounterSeriesCountAfterDeleteAndCleanup(t *testing.T) {
	collector := NewLabeledCounterCollector("count", nil)
	collector.Inc("requests", "route", "/a")
	collector.Inc("requests", "route", "/b")

	collector.Delete("requests", "route", "/a")
	metrics := collector.Collect()
	if len(metrics) != 1 {
		t.Fatalf("expected 1 series after delete, got %d", len(metrics))
	}

	collector.SetTTL(time.Nanosecond)
	time.Sleep(time.Millisecond)
	collector.ForceCleanup()
	metrics = collector.Collect()
	if len(metrics) != 0 {
		t.Fatalf("expected no series after cleanup, got %d", len(metrics))
	}
}

func TestLabeledCounterMaxSeriesEvictionKeepsCountConsistent(t *testing.T) {
	collector := NewLabeledCounterCollector("count", nil)
	collector.SetTTL(0)
	collector.SetMaxSeries(2)

	collector.Inc("requests", "route", "/a")
	time.Sleep(time.Nanosecond)
	collector.Inc("requests", "route", "/b")
	time.Sleep(time.Nanosecond)
	collector.Inc("requests", "route", "/c")

	metrics := collector.Collect()
	if len(metrics) != 3 {
		t.Fatalf("expected collect to return pre-cleanup snapshot of 3 series, got %d", len(metrics))
	}

	metrics = collector.Collect()
	if len(metrics) != 2 {
		t.Fatalf("expected max-series cleanup to retain 2 series, got %d", len(metrics))
	}

	collector.Inc("requests", "route", "/d")
	metrics = collector.Collect()
	if len(metrics) != 3 {
		t.Fatalf("expected 3 series before second cleanup snapshot, got %d", len(metrics))
	}
	metrics = collector.Collect()
	if len(metrics) != 2 {
		t.Fatalf("expected max-series count to remain consistent after second cleanup, got %d", len(metrics))
	}
}

func TestLabeledCounterCleanupWithNilLoggerDoesNotPanic(t *testing.T) {
	collector := NewLabeledCounterCollector("cleanup", nil)
	collector.SetTTL(time.Nanosecond)
	collector.Inc("expired_series", "route", "/v1")

	time.Sleep(time.Millisecond)

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("ForceCleanup panicked with nil logger: %v", r)
		}
	}()

	collector.ForceCleanup()

	if metrics := collector.Collect(); len(metrics) != 0 {
		t.Fatalf("expected expired series to be removed, got %d metrics", len(metrics))
	}
}

func TestHistogramCollectsAllBucketsIncludingInfinity(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.RegisterHistogram("request_duration", []float64{1, 2})

	collector.Observe("request_duration", 0.5)
	collector.Observe("request_duration", 3)

	buckets := make(map[string]float64)
	for _, metric := range collector.Collect() {
		if metric.Name != "request_duration_bucket" {
			continue
		}
		buckets[metric.Labels["le"]] = metric.Value
	}

	expected := map[string]float64{
		"1":    1,
		"2":    1,
		"+Inf": 2,
	}
	if len(buckets) != len(expected) {
		t.Fatalf("expected %d bucket metrics, got %d: %#v", len(expected), len(buckets), buckets)
	}
	for le, want := range expected {
		if got := buckets[le]; got != want {
			t.Fatalf("bucket le=%q: got %v, want %v; all buckets: %#v", le, got, want, buckets)
		}
	}
}

func TestLabeledGaugePreservesFloatValueWhenCollected(t *testing.T) {
	collector := NewLabeledCounterCollector("gauges", nil)
	collector.Set("temperature_celsius", 21.75, "room", "lab")

	metrics := collector.Collect()
	if len(metrics) != 1 {
		t.Fatalf("expected 1 metric, got %d", len(metrics))
	}
	if metrics[0].Value != 21.75 {
		t.Fatalf("collected gauge value = %v, want 21.75", metrics[0].Value)
	}
	if metrics[0].MetricType != Gauge {
		t.Fatalf("metric type = %v, want Gauge", metrics[0].MetricType)
	}
}

func TestCollectedLabelsAreIndependentSnapshots(t *testing.T) {
	collector := NewLabeledCounterCollector("labels", nil)
	collector.Inc("requests", "method", "GET")

	first := collector.Collect()
	if len(first) != 1 {
		t.Fatalf("expected 1 metric, got %d", len(first))
	}
	first[0].Labels["method"] = "POST"
	first[0].Labels["new"] = "label"

	second := collector.Collect()
	if got := second[0].Labels["method"]; got != "GET" {
		t.Fatalf("internal label map was mutated through collected metric: got method=%q", got)
	}
	if _, exists := second[0].Labels["new"]; exists {
		t.Fatal("internal label map unexpectedly contains label added to collected metric")
	}
}

func TestInitCanRetryAfterFailureAndReinitializeAfterShutdown(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)

	cfg := Config{
		Namespace:           "unit",
		Subsystem:           "test",
		InstanceIP:          "127.0.0.1",
		RemoteWriteInterval: time.Hour,
	}

	if err := Init(cfg); err == nil {
		t.Fatal("expected Init without ServiceName to fail")
	}

	cfg.ServiceName = "svc"
	if err := Init(cfg); err != nil {
		t.Fatalf("Init after failed attempt returned error: %v", err)
	}
	if err := HealthCheck(); err != nil {
		t.Fatalf("HealthCheck after retry Init returned error: %v", err)
	}

	Shutdown()

	if err := Init(cfg); err != nil {
		t.Fatalf("Init after Shutdown returned error: %v", err)
	}
	if err := HealthCheck(); err != nil {
		t.Fatalf("HealthCheck after reinitialize returned error: %v", err)
	}
}

func TestRegisterSystemMetricsCollectorIsIdempotentPerGlobalManager(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)

	config := Config{
		Namespace:   "unit",
		Subsystem:   "system_metrics",
		ServiceName: "service",
		InstanceIP:  "127.0.0.1",
	}
	if err := Init(config); err != nil {
		t.Fatalf("Init returned error: %v", err)
	}
	if err := RegisterSystemMetricsCollector(nil); err != nil {
		t.Fatalf("first registration returned error: %v", err)
	}
	if err := RegisterSystemMetricsCollector(nil); err != nil {
		t.Fatalf("second registration returned error: %v", err)
	}
	first := assertSingleSystemMetricsCollectorAndLegacySnapshot(t)

	Shutdown()

	if err := Init(config); err != nil {
		t.Fatalf("Init after Shutdown returned error: %v", err)
	}
	if current := getGlobalManager(); current == first {
		t.Fatal("Init after Shutdown reused the previous global manager")
	}
	if err := RegisterSystemMetricsCollector(nil); err != nil {
		t.Fatalf("first registration on new manager returned error: %v", err)
	}
	if err := RegisterSystemMetricsCollector(nil); err != nil {
		t.Fatalf("second registration on new manager returned error: %v", err)
	}
	assertSingleSystemMetricsCollectorAndLegacySnapshot(t)
}

func TestRegisterSystemMetricsCollectorConcurrentCallsRegisterOnce(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)

	if err := Init(Config{
		Namespace:   "unit",
		Subsystem:   "system_metrics_concurrent",
		ServiceName: "service",
		InstanceIP:  "127.0.0.1",
	}); err != nil {
		t.Fatalf("Init returned error: %v", err)
	}

	const callers = 32
	start := make(chan struct{})
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- RegisterSystemMetricsCollector(nil)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("concurrent registration returned error: %v", err)
		}
	}
	assertSingleSystemMetricsCollectorAndLegacySnapshot(t)
}

func TestRegisterSystemMetricsCollectorLoggerHookCanReenter(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)

	core, _ := observer.New(zap.DebugLevel)
	var once sync.Once
	var reentryErr error
	hookEntered := make(chan struct{}, 1)
	armed := false
	logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if !armed || entry.Message != "Registered metrics collector" {
			return nil
		}
		once.Do(func() {
			hookEntered <- struct{}{}
			reentryErr = RegisterSystemMetricsCollector(nil)
		})
		return nil
	}))
	if err := Init(Config{
		Namespace:   "unit",
		Subsystem:   "system_metrics_reentrant_logger",
		ServiceName: "service",
		InstanceIP:  "127.0.0.1",
		Logger:      logger,
	}); err != nil {
		t.Fatalf("Init returned error: %v", err)
	}
	armed = true

	result := make(chan error, 1)
	go func() {
		result <- RegisterSystemMetricsCollector(nil)
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("outer registration returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RegisterSystemMetricsCollector deadlocked in logger hook reentry")
	}
	select {
	case <-hookEntered:
	default:
		t.Fatal("registration logger hook was not invoked")
	}
	if reentryErr != nil {
		t.Fatalf("reentrant registration returned error: %v", reentryErr)
	}
	assertSingleSystemMetricsCollectorAndLegacySnapshot(t)
}

func assertSingleSystemMetricsCollectorAndLegacySnapshot(t *testing.T) *managerImpl {
	t.Helper()

	manager, ok := getGlobalManager().(*managerImpl)
	if !ok {
		t.Fatalf("global manager type = %T, want *managerImpl", getGlobalManager())
	}
	manager.mutex.RLock()
	count := 0
	for _, collector := range manager.collectors {
		if _, ok := collector.(*SystemMetricsCollector); ok {
			count++
		}
	}
	manager.mutex.RUnlock()
	if count != 1 {
		t.Fatalf("system metrics collector count = %d, want 1", count)
	}
	if _, err := manager.buildLegacyRemoteWriteSnapshot(context.Background()); err != nil {
		t.Fatalf("buildLegacyRemoteWriteSnapshot returned error: %v", err)
	}
	return manager
}

func TestLabeledCounterCollectorConcurrentUse(t *testing.T) {
	collector := NewLabeledCounterCollector("concurrent", nil)
	collector.SetMaxSeries(1000)

	var wg sync.WaitGroup
	start := make(chan struct{})

	for worker := 0; worker < 8; worker++ {
		worker := worker
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 250; i++ {
				labels := []string{
					"worker", strconv.Itoa(worker),
					"bucket", strconv.Itoa(i % 16),
				}
				switch i % 4 {
				case 0:
					collector.Inc("requests", labels...)
				case 1:
					collector.Set("requests", float64(i)+0.25, labels...)
				case 2:
					_ = collector.Get("requests", labels...)
				case 3:
					_ = collector.Collect()
				}
				if i%57 == 0 {
					collector.Delete("requests", labels...)
				}
			}
		}()
	}

	close(start)
	wg.Wait()
}

func TestForceWriteUsesCustomDNSResolver(t *testing.T) {
	writeRequests := make(chan struct{}, 1)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if got := r.Header.Get("Content-Encoding"); got != "snappy" {
			t.Errorf("Content-Encoding = %q, want snappy", got)
		}
		writeRequests <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer remote.Close()

	remoteURL, err := url.Parse(remote.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	_, port, err := net.SplitHostPort(remoteURL.Host)
	if err != nil {
		t.Fatalf("split test server host: %v", err)
	}

	const remoteHost = "remote-write.test"
	dnsAddr, stopDNS := startTestDNSServer(t, remoteHost, "127.0.0.1")
	defer stopDNS()

	mgr, err := NewManager(Config{
		Namespace:           "unit",
		Subsystem:           "test",
		ServiceName:         "svc",
		InstanceIP:          "127.0.0.1",
		RemoteWriteURL:      "http://" + net.JoinHostPort(remoteHost, port) + "/api/v1/write",
		RemoteWriteInterval: time.Hour,
		DNSEnable:           true,
		DNSCacheTTL:         time.Minute,
		DNSTimeout:          time.Second,
		DNSUDPServers:       []string{dnsAddr},
	})
	if err != nil {
		t.Fatalf("NewManager returned error: %v", err)
	}
	mgr.RegisterCollector(staticCollector{})

	impl := mgr.(*managerImpl)
	if err := impl.writeMetrics(); err != nil {
		t.Fatalf("writeMetrics returned error: %v", err)
	}

	select {
	case <-writeRequests:
	case <-time.After(time.Second):
		t.Fatal("remote write server did not receive a request")
	}
}

type staticCollector struct{}

func (staticCollector) Name() string {
	return "static"
}

func (staticCollector) Collect() []Metric {
	return []Metric{
		{
			Name:       "requests_total",
			Value:      1,
			Labels:     map[string]string{"method": "GET"},
			MetricType: Counter,
			Timestamp:  time.Now(),
		},
	}
}

func startTestDNSServer(t *testing.T, host string, ip string) (string, func()) {
	t.Helper()

	fqdn := dns.Fqdn(host)
	mux := dns.NewServeMux()
	mux.HandleFunc(fqdn, func(w dns.ResponseWriter, r *dns.Msg) {
		msg := new(dns.Msg)
		msg.SetReply(r)
		for _, question := range r.Question {
			if question.Qtype == dns.TypeA && strings.EqualFold(question.Name, fqdn) {
				msg.Answer = append(msg.Answer, &dns.A{
					Hdr: dns.RR_Header{
						Name:   question.Name,
						Rrtype: dns.TypeA,
						Class:  dns.ClassINET,
						Ttl:    60,
					},
					A: net.ParseIP(ip),
				})
			}
		}
		_ = w.WriteMsg(msg)
	})

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen UDP DNS: %v", err)
	}

	server := &dns.Server{PacketConn: conn, Handler: mux}
	errCh := make(chan error, 1)
	go func() {
		if err := server.ActivateAndServe(); err != nil && !errors.Is(err, net.ErrClosed) {
			errCh <- err
		}
	}()

	stop := func() {
		_ = server.Shutdown()
		_ = conn.Close()
		select {
		case err := <-errCh:
			t.Fatalf("DNS server returned error: %v", err)
		default:
		}
	}

	return conn.LocalAddr().String(), stop
}
