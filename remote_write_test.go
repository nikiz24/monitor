package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eryajf/promwrite"
	"github.com/gogo/protobuf/proto"
	"github.com/golang/snappy"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/prompb"
)

func TestRemoteWriteBatchesSnapshotDeterministically(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()

	manager := newRemoteWriteManager(t, recorder.URL(), 2, &sequenceSnapshotCollector{count: 5})
	if err := manager.writeMetrics(); err != nil {
		t.Fatalf("writeMetrics returned error: %v", err)
	}

	requests := recorder.Requests()
	total := internalMetricSeriesCount + 5
	if got, want := requestSeriesCounts(requests), expectedBatchSeriesCounts(total, 2); !reflect.DeepEqual(got, want) {
		t.Fatalf("request series counts = %v, want %v", got, want)
	}
	if recorder.MaxActive() != 1 {
		t.Fatalf("maximum concurrent requests = %d, want 1", recorder.MaxActive())
	}
	var business []prompb.TimeSeries
	for _, series := range flattenRemoteWriteRequests(requests) {
		labels := protoLabels(series.Labels)
		if _, ok := labels["id"]; ok {
			business = append(business, series)
		}
		assertProtoLabelsSorted(t, series.Labels)
	}
	if len(business) != 5 {
		t.Fatalf("business series = %d, want 5", len(business))
	}
	for index, series := range business {
		if got, want := protoLabels(series.Labels)["id"], strconv.Itoa(index); got != want {
			t.Fatalf("business series %d id = %q, want %q", index, got, want)
		}
	}
}

func TestPushOnlyKeepsSingleRequestAndNoSnapshotCache(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()

	manager := newPushOnlyRemoteWriteManager(t, recorder.URL(), &sequenceSnapshotCollector{count: 20_001})
	if manager.snapshotCache != nil {
		t.Fatal("push-only manager created a snapshot cache")
	}
	if err := manager.writeMetrics(); err != nil {
		t.Fatalf("writeMetrics returned error: %v", err)
	}

	requests := recorder.Requests()
	if len(requests) != 1 {
		t.Fatalf("push-only requests = %d, want 1", len(requests))
	}
	if got, want := len(requests[0].Timeseries), 20_001; got != want {
		t.Fatalf("push-only request series = %d, want %d", got, want)
	}
	business := 0
	for _, series := range requests[0].Timeseries {
		if _, ok := protoLabels(series.Labels)["id"]; ok {
			business++
		}
	}
	if business != 20_001 {
		t.Fatalf("push-only business series = %d, want 20001", business)
	}
}

func TestPushOnlyRemoteWriteMatchesLegacyGolden(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	config := Config{
		Namespace:      "legacy",
		Subsystem:      "push",
		ServiceName:    "svc",
		InstanceIP:     "127.0.0.1",
		RemoteWriteURL: recorder.URL(),
		CustomLabels:   map[string]string{"region": "west"},
	}
	manager := newRemoteWriteManagerWithConfig(t, config, nil)

	counter := NewCounterCollector("counter", nil)
	counter.Add("requests_total", 3)
	labeled := NewLabeledCounterCollector("labeled", nil)
	labeled.SetTTL(0)
	labeled.Set("temperature", 21.5, "zone", "lab", "status", "ready")
	histogram := NewHistogramCollector("histogram", nil)
	histogram.Observe("latency", 0.5)
	firstTimestamp := time.Unix(1_700_000_001, 123_000_000)
	secondTimestamp := time.Unix(1_700_000_002, 456_000_000)
	legacy := snapshotLegacyCollector{name: "legacy", metrics: []Metric{
		{Name: "fixed_counter", Value: 7, Labels: map[string]string{"z": "last", "a": "first"}, MetricType: Counter, Timestamp: firstTimestamp},
		{Name: "fixed_gauge", Value: -2.5, Labels: map[string]string{"kind": "custom"}, MetricType: Gauge, Timestamp: secondTimestamp},
	}}
	collectors := []Collector{counter, labeled, histogram, legacy}
	var baseMetrics []Metric
	for _, collector := range collectors {
		baseMetrics = append(baseMetrics, collector.Collect()...)
		if err := manager.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
	}
	wantIdentity := legacyGoldenIdentity(t, config, baseMetrics)

	if err := manager.writeMetrics(); err != nil {
		t.Fatalf("writeMetrics returned error: %v", err)
	}
	requests := recorder.Requests()
	if len(requests) != 1 {
		t.Fatalf("push-only requests = %d, want 1", len(requests))
	}
	actual := requests[0].Timeseries
	t.Run("no self metrics", func(t *testing.T) {
		if got, want := len(actual), len(wantIdentity); got != want {
			t.Fatalf("push-only series = %d, want legacy %d", got, want)
		}
		for _, series := range actual {
			if name := protoLabels(series.Labels)["__name__"]; strings.Contains(name, "_monitor_") {
				t.Fatalf("push-only output contains self metric %q", name)
			}
		}
	})
	t.Run("legacy identity", func(t *testing.T) {
		business := make([]prompb.TimeSeries, 0, len(actual))
		for _, series := range actual {
			if !strings.Contains(protoLabels(series.Labels)["__name__"], "_monitor_") {
				business = append(business, series)
			}
		}
		if got := protoGoldenIdentity(business); !reflect.DeepEqual(got, wantIdentity) {
			t.Fatalf("push-only identity differs from legacy base\ngot:  %#v\nwant: %#v", got, wantIdentity)
		}
	})
	t.Run("sorted labels", func(t *testing.T) {
		for _, series := range actual {
			assertProtoLabelsSorted(t, series.Labels)
		}
	})
	t.Run("custom timestamps", func(t *testing.T) {
		want := map[string]int64{
			"legacy_push_fixed_counter": firstTimestamp.UnixMilli(),
			"legacy_push_fixed_gauge":   secondTimestamp.UnixMilli(),
		}
		for _, series := range actual {
			name := protoLabels(series.Labels)["__name__"]
			wantMillis, exists := want[name]
			if !exists {
				continue
			}
			if len(series.Samples) != 1 || series.Samples[0].Timestamp != wantMillis {
				t.Fatalf("%s samples = %#v, want timestamp %d", name, series.Samples, wantMillis)
			}
			delete(want, name)
		}
		if len(want) != 0 {
			t.Fatalf("missing fixed-timestamp series: %v", want)
		}
	})
}

func TestPushOnlyLegacyHistogramTimestampConsistency(t *testing.T) {
	timestamp := time.Unix(1_700_000_010, 789_000_000)
	metrics := []Metric{
		{Name: "latency_sum", Value: 0.5, MetricType: Histogram, Timestamp: timestamp},
		{Name: "latency_count", Value: 1, MetricType: Histogram, Timestamp: timestamp},
		{Name: "latency_bucket", Value: 1, Labels: map[string]string{"le": "0.5"}, MetricType: Histogram, Timestamp: timestamp},
		{Name: "latency_bucket", Value: 1, Labels: map[string]string{"le": "+Inf"}, MetricType: Histogram, Timestamp: timestamp},
	}

	t.Run("consistent", func(t *testing.T) {
		recorder := newRemoteWriteRecorder(t, nil)
		defer recorder.Close()
		manager := newPushOnlyRemoteWriteManager(t, recorder.URL(), snapshotLegacyCollector{name: "legacy-histogram", metrics: metrics})
		if err := manager.writeMetrics(); err != nil {
			t.Fatal(err)
		}
		series := flattenRemoteWriteRequests(recorder.Requests())
		if got, want := len(series), 4; got != want {
			t.Fatalf("histogram series = %d, want %d", got, want)
		}
		for _, item := range series {
			if len(item.Samples) != 1 || item.Samples[0].Timestamp != timestamp.UnixMilli() {
				t.Fatalf("histogram samples = %#v, want timestamp %d", item.Samples, timestamp.UnixMilli())
			}
		}
	})

	t.Run("inconsistent", func(t *testing.T) {
		recorder := newRemoteWriteRecorder(t, nil)
		defer recorder.Close()
		inconsistent := append([]Metric(nil), metrics...)
		inconsistent[3].Timestamp = timestamp.Add(time.Second)
		manager := newPushOnlyRemoteWriteManager(t, recorder.URL(), snapshotLegacyCollector{name: "legacy-histogram", metrics: inconsistent})
		if err := manager.writeMetrics(); !errors.Is(err, ErrMalformedHistogram) {
			t.Fatalf("writeMetrics error = %v, want ErrMalformedHistogram", err)
		}
		if got := len(recorder.Requests()); got != 0 {
			t.Fatalf("requests after inconsistent histogram timestamps = %d, want 0", got)
		}
	})
}

func TestRemoteWriteAndPullUseIdenticalSDKLabels(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	manager := newRemoteWriteManager(t, recorder.URL(), 10, nil)
	snapshot := buildRemoteWriteParitySnapshot(t)

	if err := manager.writeSnapshot(context.Background(), snapshot); err != nil {
		t.Fatalf("writeSnapshot returned error: %v", err)
	}
	if err := encodeExposition(snapshot, 8<<20); err != nil {
		t.Fatalf("encodeExposition returned error: %v", err)
	}

	remote := normalizeProtoRemoteSeries(flattenRemoteWriteRequests(recorder.Requests()))
	pull := parseTextSeries(t, snapshot.textPayload)
	if !reflect.DeepEqual(remote, pull) {
		t.Fatalf("normalized Remote Write series differ from pull\nremote: %#v\npull:   %#v", remote, pull)
	}
	for _, series := range flattenRemoteWriteRequests(recorder.Requests()) {
		labels := protoLabels(series.Labels)
		for name, want := range map[string]string{
			"_instance_": "10.0.0.8",
			"instance":   "10.0.0.8",
			"_target_":   "sdk-service",
			"region":     "cn-north",
			"route":      "/v1/chat",
		} {
			if got := labels[name]; got != want {
				t.Fatalf("Remote Write label %q = %q, want %q in %#v", name, got, want, labels)
			}
		}
		if labels["__name__"] == "" {
			t.Fatalf("Remote Write series has no __name__: %#v", labels)
		}
	}
	if bytes.Contains(snapshot.textPayload, []byte("__name__=")) {
		t.Fatalf("pull payload contains Remote Write special label __name__: %s", snapshot.textPayload)
	}
}

func TestRemoteWriteBatchLimitCountsExpandedHistogramSeries(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	manager := newRemoteWriteManager(t, recorder.URL(), 2, nil)
	snapshot := buildRemoteWriteHistogramSnapshot(t)

	if got := remoteSeriesCount(snapshot); got != 5 {
		t.Fatalf("remoteSeriesCount = %d, want 5", got)
	}
	if err := manager.writeSnapshot(context.Background(), snapshot); err != nil {
		t.Fatalf("writeSnapshot returned error: %v", err)
	}
	if got := requestSeriesCounts(recorder.Requests()); !reflect.DeepEqual(got, []int{2, 2, 1}) {
		t.Fatalf("request series counts = %v, want [2 2 1]", got)
	}
	if got, want := remoteSeriesNames(flattenRemoteWriteRequests(recorder.Requests())), []string{
		"app_test_latency_bucket",
		"app_test_latency_bucket",
		"app_test_latency_bucket",
		"app_test_latency_sum",
		"app_test_latency_count",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("expanded histogram names = %v, want %v", got, want)
	}
}

func TestHistogramDerivedFamilyConflictsProduceNoPullOrRemoteWritePayload(t *testing.T) {
	for _, suffix := range []string{"bucket", "sum", "count"} {
		for _, histogramFirst := range []bool{false, true} {
			name := fmt.Sprintf("%s_histogram_first_%t", suffix, histogramFirst)
			t.Run(name, func(t *testing.T) {
				recorder := newRemoteWriteRecorder(t, nil)
				defer recorder.Close()
				manager := newRemoteWriteManager(t, recorder.URL(), 100, nil)
				histogram := &snapshotSchemaCollector{name: "histogram", family: "latency", metricType: Histogram}
				explicit := &snapshotSchemaCollector{name: "explicit", family: "latency_" + suffix, metricType: Gauge}
				collectors := []Collector{explicit, histogram}
				if histogramFirst {
					collectors[0], collectors[1] = collectors[1], collectors[0]
				}
				for _, collector := range collectors {
					if err := manager.RegisterCollectorChecked(collector); err != nil {
						t.Fatal(err)
					}
				}

				payload, release, err := manager.snapshotCache.AcquirePayload(context.Background(), false)
				if release != nil {
					release()
				}
				if !errors.Is(err, ErrMetricTypeConflict) {
					t.Fatalf("pull payload error = %v, want ErrMetricTypeConflict", err)
				}
				if payload != nil {
					t.Fatalf("pull payload after conflict = %q, want nil", payload)
				}
				if current := manager.snapshotCache.current.Load(); current != nil {
					t.Fatalf("conflicting snapshot was published as generation %d", current.generation)
				}

				if err := manager.writeMetrics(); !errors.Is(err, ErrMetricTypeConflict) {
					t.Fatalf("writeMetrics error = %v, want ErrMetricTypeConflict", err)
				}
				if got := len(recorder.Requests()); got != 0 {
					t.Fatalf("Remote Write requests after conflict = %d, want 0", got)
				}
			})
		}
	}
}

func TestRemoteWriteUsesUncachedSnapshotWhenPullGenerationsAreBusy(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	errorCalls := make(chan error, 2)
	manager := newRemoteWriteManagerWithConfig(t, Config{
		Namespace:      "app",
		Subsystem:      "test",
		ServiceName:    "svc",
		InstanceIP:     "127.0.0.1",
		RemoteWriteURL: recorder.URL(),
		ErrorHandler: func(err error) {
			errorCalls <- err
		},
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress:          "127.0.0.1:0",
			RemoteWriteBatchSeries: 10,
		},
	}, nil)

	cache := manager.snapshotCache
	first, err := cache.publish(&snapshot{textPayload: []byte("first")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFirst()
	second, err := cache.publish(&snapshot{textPayload: []byte("second")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSecond()
	cache.expire(second.generation)

	built, refs := newWeakTrackedSnapshot()
	built.CapturedAt = time.Unix(1_700_000_000, 123_000_000)
	built.Families[0] = snapshotFamily{Name: "app_test_value", MetricType: Gauge, SampleCount: 1}
	built.Samples = []snapshotSample{{Value: 7}}
	setSnapshotCacheBuild(cache, func(context.Context) (*snapshot, error) {
		result := built
		built = nil
		return result, nil
	})

	if err := manager.writeMetrics(); err != nil {
		t.Fatalf("writeMetrics returned publish fallback error: %v", err)
	}
	if got := len(recorder.Requests()); got != 1 {
		t.Fatalf("Remote Write requests = %d, want 1", got)
	}
	if cache.current.Load() != nil {
		t.Fatal("rejected fallback snapshot was published into the cache")
	}
	select {
	case got := <-errorCalls:
		if !errors.Is(got, ErrRetiredPayloadBusy) {
			t.Fatalf("ErrorHandler error = %v, want ErrRetiredPayloadBusy", got)
		}
	case <-time.After(time.Second):
		t.Fatal("ErrorHandler did not receive the cache publication cause")
	}
	select {
	case got := <-errorCalls:
		t.Fatalf("snapshot publish fallback was reported twice: %v", got)
	case <-time.After(20 * time.Millisecond):
	}

	setSnapshotCacheBuild(cache, nil)
	runtime.GC()
	runtime.GC()
	assertWeakSnapshotStorageCleared(t, refs)
}

func TestRemoteWriteStopsAfterFailedBatch(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, func(request int, _ *prompb.WriteRequest) int {
		if request == 15 || request == 16 {
			return http.StatusInternalServerError
		}
		return http.StatusNoContent
	})
	defer recorder.Close()
	manager := newRemoteWriteManager(t, recorder.URL(), 2, &sequenceSnapshotCollector{count: 5})

	err := manager.writeMetrics()
	var partial *remoteWritePartialError
	if !errors.As(err, &partial) {
		t.Fatalf("writeMetrics error = %v, want remoteWritePartialError", err)
	}
	want := remoteWritePartialError{
		Accepted:    internalMetricSeriesCount + 2,
		Total:       internalMetricSeriesCount + 5,
		FailedBatch: 15,
		FailedStart: internalMetricSeriesCount + 2,
		FailedEnd:   internalMetricSeriesCount + 4,
	}
	if partial.Accepted != want.Accepted || partial.Total != want.Total || partial.FailedBatch != want.FailedBatch ||
		partial.FailedStart != want.FailedStart || partial.FailedEnd != want.FailedEnd || partial.Err == nil {
		t.Fatalf("partial error = %#v, want fields %#v and non-nil Err", partial, want)
	}
	var writeErr *promwrite.WriteError
	if !errors.As(partial, &writeErr) {
		t.Fatalf("partial error does not unwrap to promwrite.WriteError: %v", partial)
	}
	requests := recorder.Requests()
	if len(requests) != 17 {
		t.Fatalf("requests = %d, want 15 successes + failure + one retry", len(requests))
	}
	if got := requestSeriesIDs(requests[15]); !reflect.DeepEqual(got, []string{"2", "3"}) {
		t.Fatalf("failed batch ids = %v, want [2 3]", got)
	}
	if got := requestSeriesIDs(requests[16]); !reflect.DeepEqual(got, []string{"2", "3"}) {
		t.Fatalf("retried batch ids = %v, want [2 3]", got)
	}
}

func TestRemoteWriteContextErrorsSkipDNSRefreshAndRetry(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{name: "canceled", err: context.Canceled, want: context.Canceled},
		{name: "wrapped canceled", err: fmt.Errorf("transport canceled: %w", context.Canceled), want: context.Canceled},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: context.DeadlineExceeded},
		{name: "wrapped deadline exceeded", err: fmt.Errorf("transport deadline: %w", context.DeadlineExceeded), want: context.DeadlineExceeded},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := newRemoteWriteRecorder(t, nil)
			defer recorder.Close()
			manager := newPushOnlyRemoteWriteManager(t, recorder.URL(), nil)
			var transportCalls atomic.Int64
			initialClient := promwrite.NewClient(recorder.URL(), promwrite.HttpClient(&http.Client{
				Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
					transportCalls.Add(1)
					return nil, test.err
				}),
			}))
			manager.setClient(initialClient)

			err := manager.sendRemoteWriteBatch(context.Background(), oneRemoteWriteSeries())
			if !errors.Is(err, test.want) {
				t.Fatalf("sendRemoteWriteBatch error = %v, want errors.Is(%v)", err, test.want)
			}
			if got := transportCalls.Load(); got != 1 {
				t.Fatalf("transport calls = %d, want 1 without retry", got)
			}
			if got := len(recorder.Requests()); got != 0 {
				t.Fatalf("refreshed client requests = %d, want 0", got)
			}
			if got := manager.getClient(); got != initialClient {
				t.Fatalf("client was replaced after context error: got %p, want %p", got, initialClient)
			}
			manager.dnsMu.Lock()
			lastResolve := manager.lastResolve
			manager.dnsMu.Unlock()
			if !lastResolve.IsZero() {
				t.Fatalf("context error triggered DNS refresh at %s", lastResolve)
			}
		})
	}
}

func TestRemoteWriteNetworkErrorStillRefreshesAndRetries(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	manager := newPushOnlyRemoteWriteManager(t, recorder.URL(), nil)
	var transportCalls atomic.Int64
	wantErr := errors.New("connection reset")
	initialClient := promwrite.NewClient(recorder.URL(), promwrite.HttpClient(&http.Client{
		Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			transportCalls.Add(1)
			return nil, wantErr
		}),
	}))
	manager.setClient(initialClient)

	if err := manager.sendRemoteWriteBatch(context.Background(), oneRemoteWriteSeries()); err != nil {
		t.Fatalf("sendRemoteWriteBatch returned error after DNS retry: %v", err)
	}
	if got := transportCalls.Load(); got != 1 {
		t.Fatalf("initial transport calls = %d, want 1", got)
	}
	if got := len(recorder.Requests()); got != 1 {
		t.Fatalf("refreshed client requests = %d, want 1 retry", got)
	}
	if got := manager.getClient(); got == initialClient {
		t.Fatal("normal network error did not replace the client during DNS refresh")
	}
	manager.dnsMu.Lock()
	lastResolve := manager.lastResolve
	manager.dnsMu.Unlock()
	if lastResolve.IsZero() {
		t.Fatal("normal network error did not refresh DNS")
	}
}

func TestRemoteWriteManagerCancellationStopsDNSRefresh(t *testing.T) {
	manager := newPushOnlyRemoteWriteManager(t, "http://resolver.test/api/v1/write", nil)
	resolverStarted := make(chan struct{})
	resolverCanceled := make(chan struct{})
	manager.lookupIP = func(ctx context.Context, _, _ string) ([]net.IP, error) {
		close(resolverStarted)
		<-ctx.Done()
		close(resolverCanceled)
		return nil, ctx.Err()
	}
	var transportCalls atomic.Int64
	initialClient := promwrite.NewClient("http://resolver.test/api/v1/write", promwrite.HttpClient(&http.Client{
		Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			transportCalls.Add(1)
			return nil, errors.New("connection reset")
		}),
	}))
	manager.setClient(initialClient)

	result := make(chan error, 1)
	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		result <- manager.sendRemoteWriteBatch(manager.ctx, oneRemoteWriteSeries())
	}()
	select {
	case <-resolverStarted:
	case <-time.After(time.Second):
		t.Fatal("DNS refresh did not enter the blocking resolver")
	}
	stopDone := make(chan struct{})
	go func() {
		manager.Stop()
		close(stopDone)
	}()
	select {
	case <-resolverCanceled:
	case <-time.After(time.Second):
		t.Fatal("blocking resolver did not observe manager cancellation")
	}
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("manager Stop remained blocked in DNS refresh")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("sendRemoteWriteBatch error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("sendRemoteWriteBatch did not return after manager cancellation")
	}
	if got := transportCalls.Load(); got != 1 {
		t.Fatalf("transport calls = %d, want no retry after canceled DNS refresh", got)
	}
	if got := manager.getClient(); got != initialClient {
		t.Fatalf("client changed during canceled DNS refresh: got %p, want %p", got, initialClient)
	}
}

func TestRemoteWriteCancellationDuringRetryWinsOverTransportError(t *testing.T) {
	manager := newPushOnlyRemoteWriteManager(t, "", nil)
	manager.targetHost = "resolver.test"
	manager.lookupIP = func(context.Context, string, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}
	retryStarted := make(chan struct{})
	releaseRetry := make(chan struct{})
	retryErr := errors.New("retry connection reset")
	var transportCalls atomic.Int64
	initialClient := promwrite.NewClient("http://resolver.test/api/v1/write", promwrite.HttpClient(&http.Client{
		Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			if transportCalls.Add(1) == 1 {
				return nil, errors.New("initial connection reset")
			}
			close(retryStarted)
			<-releaseRetry
			return nil, retryErr
		}),
	}))
	manager.setClient(initialClient)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- manager.sendRemoteWriteBatch(ctx, oneRemoteWriteSeries())
	}()
	select {
	case <-retryStarted:
	case <-time.After(time.Second):
		t.Fatal("Remote Write retry did not start")
	}
	cancel()
	close(releaseRetry)
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("sendRemoteWriteBatch error = %v, want context.Canceled instead of %v", err, retryErr)
		}
	case <-time.After(time.Second):
		t.Fatal("Remote Write retry did not return after cancellation")
	}
	if got := transportCalls.Load(); got != 2 {
		t.Fatalf("transport calls = %d, want initial write plus one retry", got)
	}
}

func TestRemoteWriteSnapshotUsesOneCapturedAt(t *testing.T) {
	snapshot := buildRemoteWriteParitySnapshot(t)
	var series []promwrite.TimeSeries
	if err := rangeRemoteSeries(snapshot, func(item promwrite.TimeSeries) error {
		series = append(series, item)
		return nil
	}); err != nil {
		t.Fatalf("rangeRemoteSeries returned error: %v", err)
	}
	for index, item := range series {
		if !item.Sample.Time.Equal(snapshot.CapturedAt) {
			t.Fatalf("series %d timestamp = %s, want %s", index, item.Sample.Time, snapshot.CapturedAt)
		}
	}

	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	manager := newRemoteWriteManager(t, recorder.URL(), 2, nil)
	if err := manager.writeSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	wantMillis := snapshot.CapturedAt.UnixNano() / int64(time.Millisecond)
	for index, item := range flattenRemoteWriteRequests(recorder.Requests()) {
		if len(item.Samples) != 1 || item.Samples[0].Timestamp != wantMillis {
			t.Fatalf("series %d samples = %#v, want one sample at %d", index, item.Samples, wantMillis)
		}
	}
}

func TestRemoteWriteCacheSingleflightSharesPushAndPullBuild(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	manager := newRemoteWriteManager(t, recorder.URL(), 10, nil)

	started := make(chan struct{})
	release := make(chan struct{})
	requests := make(chan struct{}, 2)
	var builds atomic.Int64
	manager.snapshotCache.onRequest = func(cacheConsumer, cacheResult) {
		requests <- struct{}{}
	}
	setSnapshotCacheBuild(manager.snapshotCache, func(ctx context.Context) (*snapshot, error) {
		if builds.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return buildScalarSnapshot(t, 1), nil
	})

	pushResult := make(chan error, 1)
	go func() { pushResult <- manager.writeMetrics() }()
	<-started
	<-requests
	pullResult := make(chan error, 1)
	go func() {
		_, err := manager.snapshotCache.Get(context.Background(), cachePull)
		pullResult <- err
	}()
	select {
	case <-requests:
	case <-time.After(time.Second):
		t.Fatal("pull did not join the in-flight snapshot build")
	}
	close(release)
	if err := <-pushResult; err != nil {
		t.Fatalf("push failed: %v", err)
	}
	if err := <-pullResult; err != nil {
		t.Fatalf("pull failed: %v", err)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("snapshot builds = %d, want 1", got)
	}
}

func TestRemoteWriteReturnsSnapshotBuildErrorsWithoutSending(t *testing.T) {
	recorder := newRemoteWriteRecorder(t, nil)
	defer recorder.Close()
	manager := newRemoteWriteManager(t, recorder.URL(), 10, nil)
	wantErr := errors.New("snapshot validation failed")
	setSnapshotCacheBuild(manager.snapshotCache, func(context.Context) (*snapshot, error) {
		return nil, wantErr
	})

	if err := manager.writeMetrics(); !errors.Is(err, wantErr) {
		t.Fatalf("writeMetrics error = %v, want %v", err, wantErr)
	}
	if got := len(recorder.Requests()); got != 0 {
		t.Fatalf("requests after build error = %d, want 0", got)
	}
}

func TestRemoteWriteNilClientErrorIsClear(t *testing.T) {
	manager := newPushOnlyRemoteWriteManager(t, "", &sequenceSnapshotCollector{count: 1})
	if err := manager.writeMetrics(); err == nil || !strings.Contains(err.Error(), "no remote write client configured") {
		t.Fatalf("writeMetrics error = %v, want clear nil-client error", err)
	}
}

func TestRemoteWriteStopsInFlightRequestOnManagerCancellation(t *testing.T) {
	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	releaseHandler := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		close(requestStarted)
		select {
		case <-request.Context().Done():
			close(requestCanceled)
		case <-releaseHandler:
		}
	}))
	defer func() {
		close(releaseHandler)
		server.Close()
	}()
	manager := newPushOnlyRemoteWriteManager(t, server.URL, &sequenceSnapshotCollector{count: 1})

	writeResult := make(chan error, 1)
	go func() { writeResult <- manager.writeMetrics() }()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("Remote Write request did not start")
	}
	manager.Stop()
	select {
	case err := <-writeResult:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("writeMetrics error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("writeMetrics did not stop after manager cancellation")
	}
	select {
	case <-requestCanceled:
	case <-time.After(time.Second):
		t.Fatal("Remote Write server did not observe request context cancellation")
	}
	manager.dnsMu.Lock()
	lastResolve := manager.lastResolve
	manager.dnsMu.Unlock()
	if !lastResolve.IsZero() {
		t.Fatalf("canceled Remote Write triggered DNS refresh at %s", lastResolve)
	}
}

func TestRangeRemoteSeriesStopsWithoutMaterializingRemainingSeries(t *testing.T) {
	snapshot := buildScalarSnapshot(t, 100_000)
	snapshot.Samples[len(snapshot.Samples)-1].Histogram = &dto.Histogram{}
	wantErr := errors.New("batch full")
	yielded := 0
	err := rangeRemoteSeries(snapshot, func(promwrite.TimeSeries) error {
		yielded++
		if yielded == 10_000 {
			return wantErr
		}
		return nil
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("rangeRemoteSeries error = %v, want %v", err, wantErr)
	}
	if yielded != 10_000 {
		t.Fatalf("yielded series = %d, want early stop at one default batch", yielded)
	}
}

type sequenceSnapshotCollector struct {
	count int
}

type snapshotSchemaCollector struct {
	name       string
	family     string
	metricType MetricType
}

func (c *snapshotSchemaCollector) Name() string    { return c.name }
func (*snapshotSchemaCollector) Collect() []Metric { return nil }

func (c *snapshotSchemaCollector) CollectTo(app SnapshotAppender) error {
	if c.metricType == Histogram {
		return app.AppendHistogram(c.family, testClassicHistogram(1, false), nil)
	}
	return app.AppendScalar(c.family, c.metricType, 1, nil)
}

func (*sequenceSnapshotCollector) Name() string      { return "sequence" }
func (*sequenceSnapshotCollector) Collect() []Metric { return nil }

func (c *sequenceSnapshotCollector) CollectTo(app SnapshotAppender) error {
	for index := 0; index < c.count; index++ {
		if err := app.AppendScalar("value", Gauge, float64(index), []SnapshotLabel{{Name: "id", Value: strconv.Itoa(index)}}); err != nil {
			return err
		}
	}
	return nil
}

func newRemoteWriteManager(t *testing.T, url string, batchSize int, collector Collector) *managerImpl {
	t.Helper()
	return newRemoteWriteManagerWithConfig(t, Config{
		Namespace:      "app",
		Subsystem:      "test",
		ServiceName:    "svc",
		InstanceIP:     "127.0.0.1",
		RemoteWriteURL: url,
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress:          "127.0.0.1:0",
			RemoteWriteBatchSeries: batchSize,
		},
	}, collector)
}

func newPushOnlyRemoteWriteManager(t *testing.T, url string, collector Collector) *managerImpl {
	t.Helper()
	return newRemoteWriteManagerWithConfig(t, Config{
		Namespace:      "app",
		Subsystem:      "test",
		ServiceName:    "svc",
		InstanceIP:     "127.0.0.1",
		RemoteWriteURL: url,
	}, collector)
}

func newRemoteWriteManagerWithConfig(t *testing.T, config Config, collector Collector) *managerImpl {
	t.Helper()
	manager, err := NewManager(config)
	if err != nil {
		t.Fatalf("NewManager returned error: %v", err)
	}
	if collector != nil {
		manager.RegisterCollector(collector)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)
	return impl
}

func buildRemoteWriteParitySnapshot(t *testing.T) *snapshot {
	t.Helper()
	commonLabels, err := exportedCommonLabels(Config{
		ServiceName: "sdk-service",
		InstanceIP:  "10.0.0.8",
		CustomLabels: map[string]string{
			"region": "cn-north",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Unix(1_700_000_000, 123_000_000),
		namespace:    "app",
		subsystem:    "test",
		commonLabels: commonLabels,
		maxBytes:     8 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	businessLabels := []SnapshotLabel{{Name: "route", Value: "/v1/chat"}}
	if err := builder.AppendScalar("requests_total", Counter, 7, businessLabels); err != nil {
		t.Fatal(err)
	}
	histogram := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "latency",
		Help:    "latency",
		Buckets: []float64{1, 2},
	})
	histogram.Observe(0.5)
	histogram.Observe(3)
	metric := &dto.Metric{}
	if err := histogram.Write(metric); err != nil {
		t.Fatal(err)
	}
	metric.Histogram.CreatedTimestamp = nil
	if err := builder.AppendHistogram("latency", metric.Histogram, businessLabels); err != nil {
		t.Fatal(err)
	}
	result, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func buildRemoteWriteHistogramSnapshot(t *testing.T) *snapshot {
	t.Helper()
	histogram := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "latency",
		Help:    "latency",
		Buckets: []float64{1, 2},
	})
	histogram.Observe(0.5)
	histogram.Observe(3)
	metric := &dto.Metric{}
	if err := histogram.Write(metric); err != nil {
		t.Fatal(err)
	}
	metric.Histogram.CreatedTimestamp = nil
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 123_000_000),
		namespace:  "app",
		subsystem:  "test",
		maxBytes:   8 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := builder.AppendHistogram("latency", metric.Histogram, nil); err != nil {
		t.Fatal(err)
	}
	result, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func buildScalarSnapshot(t *testing.T, count int) *snapshot {
	t.Helper()
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 123_000_000),
		namespace:  "app",
		subsystem:  "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	collector := &sequenceSnapshotCollector{count: count}
	if err := collector.CollectTo(builder); err != nil {
		t.Fatal(err)
	}
	result, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type remoteWriteRecorder struct {
	server    *httptest.Server
	status    func(int, *prompb.WriteRequest) int
	request   atomic.Int64
	active    atomic.Int64
	maxActive atomic.Int64

	mu       sync.Mutex
	requests []*prompb.WriteRequest
	errs     []error
}

func newRemoteWriteRecorder(t *testing.T, status func(int, *prompb.WriteRequest) int) *remoteWriteRecorder {
	t.Helper()
	recorder := &remoteWriteRecorder{status: status}
	recorder.server = httptest.NewServer(http.HandlerFunc(recorder.serveHTTP))
	t.Cleanup(func() {
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		if len(recorder.errs) != 0 {
			t.Errorf("Remote Write recorder errors: %v", recorder.errs)
		}
	})
	return recorder
}

func (r *remoteWriteRecorder) URL() string { return r.server.URL }
func (r *remoteWriteRecorder) Close()      { r.server.Close() }
func (r *remoteWriteRecorder) MaxActive() int64 {
	return r.maxActive.Load()
}

func (r *remoteWriteRecorder) Requests() []*prompb.WriteRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*prompb.WriteRequest(nil), r.requests...)
}

func (r *remoteWriteRecorder) serveHTTP(response http.ResponseWriter, request *http.Request) {
	active := r.active.Add(1)
	defer r.active.Add(-1)
	for {
		maximum := r.maxActive.Load()
		if active <= maximum || r.maxActive.CompareAndSwap(maximum, active) {
			break
		}
	}
	index := int(r.request.Add(1) - 1)
	parsed, err := decodeRemoteWriteRequest(request)
	if err != nil {
		r.mu.Lock()
		r.errs = append(r.errs, err)
		r.mu.Unlock()
		http.Error(response, err.Error(), http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.requests = append(r.requests, parsed)
	r.mu.Unlock()
	status := http.StatusNoContent
	if r.status != nil {
		status = r.status(index, parsed)
	}
	response.WriteHeader(status)
}

func decodeRemoteWriteRequest(request *http.Request) (*prompb.WriteRequest, error) {
	if request.Method != http.MethodPost {
		return nil, fmt.Errorf("method = %s, want POST", request.Method)
	}
	if got := request.Header.Get("Content-Encoding"); got != "snappy" {
		return nil, fmt.Errorf("Content-Encoding = %q, want snappy", got)
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	decoded, err := snappy.Decode(nil, body)
	if err != nil {
		return nil, err
	}
	result := &prompb.WriteRequest{}
	if err := proto.Unmarshal(decoded, result); err != nil {
		return nil, err
	}
	return result, nil
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func oneRemoteWriteSeries() []promwrite.TimeSeries {
	return []promwrite.TimeSeries{{
		Labels: []promwrite.Label{{Name: "__name__", Value: "app_test_value"}},
		Sample: promwrite.Sample{Time: time.Unix(1_700_000_000, 0), Value: 1},
	}}
}

func requestSeriesCounts(requests []*prompb.WriteRequest) []int {
	result := make([]int, len(requests))
	for index, request := range requests {
		result[index] = len(request.Timeseries)
	}
	return result
}

func expectedBatchSeriesCounts(total, batchSize int) []int {
	result := make([]int, 0, (total+batchSize-1)/batchSize)
	for total > 0 {
		current := min(total, batchSize)
		result = append(result, current)
		total -= current
	}
	return result
}

func flattenRemoteWriteRequests(requests []*prompb.WriteRequest) []prompb.TimeSeries {
	var result []prompb.TimeSeries
	for _, request := range requests {
		result = append(result, request.Timeseries...)
	}
	return result
}

func protoLabels(labels []prompb.Label) map[string]string {
	result := make(map[string]string, len(labels))
	for _, label := range labels {
		result[label.Name] = label.Value
	}
	return result
}

func assertProtoLabelsSorted(t *testing.T, labels []prompb.Label) {
	t.Helper()
	for index := 1; index < len(labels); index++ {
		if labels[index-1].Name >= labels[index].Name {
			t.Fatalf("labels are not strictly sorted at %d: %#v", index, labels)
		}
	}
}

func requestSeriesIDs(request *prompb.WriteRequest) []string {
	result := make([]string, len(request.Timeseries))
	for index, series := range request.Timeseries {
		result[index] = protoLabels(series.Labels)["id"]
	}
	return result
}

func remoteSeriesNames(series []prompb.TimeSeries) []string {
	result := make([]string, len(series))
	for index, item := range series {
		result[index] = protoLabels(item.Labels)["__name__"]
	}
	return result
}

func normalizedSeriesKey(name string, labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var key strings.Builder
	key.WriteString(name)
	for _, label := range keys {
		key.WriteByte(0)
		key.WriteString(label)
		key.WriteByte('=')
		key.WriteString(labels[label])
	}
	return key.String()
}

type remoteGoldenIdentity struct {
	key   string
	value float64
}

func legacyGoldenIdentity(t *testing.T, config Config, metrics []Metric) []remoteGoldenIdentity {
	t.Helper()
	common, err := exportedCommonLabels(config)
	if err != nil {
		t.Fatal(err)
	}
	result := make([]remoteGoldenIdentity, 0, len(metrics))
	for _, metric := range metrics {
		labels := make(map[string]string, len(common)+len(metric.Labels))
		for _, label := range common {
			labels[label.Name] = label.Value
		}
		maps.Copy(labels, metric.Labels)
		result = append(result, remoteGoldenIdentity{
			key:   normalizedSeriesKey(config.Namespace+"_"+config.Subsystem+"_"+metric.Name, labels),
			value: metric.Value,
		})
	}
	sortGoldenIdentity(result)
	return result
}

func protoGoldenIdentity(series []prompb.TimeSeries) []remoteGoldenIdentity {
	result := make([]remoteGoldenIdentity, 0, len(series))
	for _, item := range series {
		labels := protoLabels(item.Labels)
		name := labels["__name__"]
		delete(labels, "__name__")
		result = append(result, remoteGoldenIdentity{key: normalizedSeriesKey(name, labels), value: item.Samples[0].Value})
	}
	sortGoldenIdentity(result)
	return result
}

func sortGoldenIdentity(values []remoteGoldenIdentity) {
	sort.Slice(values, func(i, j int) bool {
		if values[i].key != values[j].key {
			return values[i].key < values[j].key
		}
		return values[i].value < values[j].value
	})
}

func normalizeProtoRemoteSeries(series []prompb.TimeSeries) map[string]float64 {
	result := make(map[string]float64, len(series))
	for _, item := range series {
		labels := protoLabels(item.Labels)
		name := labels["__name__"]
		delete(labels, "__name__")
		result[normalizedSeriesKey(name, labels)] = item.Samples[0].Value
	}
	return result
}

func parseTextSeries(t *testing.T, payload []byte) map[string]float64 {
	t.Helper()
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("parse exposition: %v", err)
	}
	result := make(map[string]float64)
	for name, family := range families {
		for _, metric := range family.Metric {
			labels := make(map[string]string, len(metric.Label))
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			switch family.GetType() {
			case dto.MetricType_COUNTER:
				result[normalizedSeriesKey(name, labels)] = metric.GetCounter().GetValue()
			case dto.MetricType_GAUGE:
				result[normalizedSeriesKey(name, labels)] = metric.GetGauge().GetValue()
			case dto.MetricType_HISTOGRAM:
				histogram := metric.GetHistogram()
				for _, bucket := range histogram.Bucket {
					bucketLabels := maps.Clone(labels)
					bucketLabels["le"] = strconv.FormatFloat(bucket.GetUpperBound(), 'g', -1, 64)
					result[normalizedSeriesKey(name+"_bucket", bucketLabels)] = float64(bucket.GetCumulativeCount())
				}
				infinityLabels := maps.Clone(labels)
				infinityLabels["le"] = "+Inf"
				result[normalizedSeriesKey(name+"_bucket", infinityLabels)] = float64(histogram.GetSampleCount())
				result[normalizedSeriesKey(name+"_sum", labels)] = histogram.GetSampleSum()
				result[normalizedSeriesKey(name+"_count", labels)] = float64(histogram.GetSampleCount())
			default:
				t.Fatalf("unexpected metric type %s", family.GetType())
			}
		}
	}
	return result
}
