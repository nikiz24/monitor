package monitor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eryajf/promwrite"
	"github.com/prometheus/prometheus/prompb"
)

func TestRemoteWriteIdleIntervalMustExceedEffectiveInterval(t *testing.T) {
	config := validationTestConfig()
	for _, idle := range []time.Duration{-time.Second, time.Second, defaultRemoteWriteInterval} {
		config.RemoteWriteIdleInterval = idle
		if manager, err := NewManager(config); err == nil {
			manager.Stop()
			t.Errorf("accepted idle interval %v with the default write interval", idle)
		}
	}
}

func TestRemoteWriteIdleSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writes := make(chan *prompb.WriteRequest, 8)
		manager := newIdleWriteTestManager(t, nil, func(request *prompb.WriteRequest) int {
			writes <- request
			return http.StatusNoContent
		})
		counters := NewCounterCollector("counters", nil)
		manager.RegisterCollector(counters)
		counters.Inc("events_total")
		if err := manager.Start(); err != nil {
			t.Fatal(err)
		}
		defer manager.Stop()

		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if len(writes) != 0 {
			t.Fatalf("writes before short interval = %d, want 0", len(writes))
		}
		counters.Inc("events_total")
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		expectIdleWrite(t, writes, 2)

		time.Sleep(30 * time.Second)
		synctest.Wait()
		if len(writes) != 0 {
			t.Fatalf("writes during idle interval = %d, want 0", len(writes))
		}
		counters.Inc("events_total")
		time.Sleep(time.Second)
		synctest.Wait()
		expectIdleWrite(t, writes, 3)

		time.Sleep(time.Minute)
		synctest.Wait()
		expectIdleWrite(t, writes, 3)
	})
}

func TestRemoteWriteIdleKeepsUpdatesDuringWriteAndRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counters := NewCounterCollector("counters", nil)
		writes := make(chan *prompb.WriteRequest, 8)
		attempts := 0
		manager := newIdleWriteTestManager(t, nil, func(request *prompb.WriteRequest) int {
			writes <- request
			attempts++
			switch attempts {
			case 1:
				counters.Inc("events_total")
				time.Sleep(1500 * time.Millisecond)
			case 2:
				return http.StatusBadRequest
			}
			return http.StatusNoContent
		})
		manager.lookupIP = func(context.Context, string, string) ([]net.IP, error) { return nil, nil }
		manager.RegisterCollector(counters)
		counters.Inc("events_total")
		if err := manager.Start(); err != nil {
			t.Fatal(err)
		}
		defer manager.Stop()

		for _, step := range []struct {
			advance time.Duration
			want    float64
		}{{time.Second, 1}, {1500 * time.Millisecond, 2}, {time.Second, 2}} {
			time.Sleep(step.advance)
			synctest.Wait()
			expectIdleWrite(t, writes, step.want)
		}
	})
}

func TestRemoteWriteIdleUsesFreshSamplesWithPullCache(t *testing.T) {
	var request *prompb.WriteRequest
	manager := newIdleWriteTestManager(t, &PrometheusExporterConfig{
		ListenAddress:    "127.0.0.1:0",
		SnapshotCacheTTL: time.Minute,
	}, func(received *prompb.WriteRequest) int {
		request = received
		return http.StatusNoContent
	})
	defer manager.Stop()
	counters := NewCounterCollector("counters", nil)
	manager.RegisterCollector(counters)
	counters.Inc("events_total")
	entry, err := manager.snapshotCache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatal(err)
	}
	counters.Inc("events_total")
	if err := manager.writeMetrics(); err != nil {
		t.Fatal(err)
	}
	if request == nil || idleWriteValue(request) != 2 {
		t.Fatalf("push request = %v, want updated value 2", request)
	}
	if got, err := manager.snapshotCache.Get(context.Background(), cachePull); err != nil || got != entry {
		t.Fatalf("pull cache entry = %p, err = %v, want existing entry %p", got, err, entry)
	}
}

func TestRemoteWriteIdleReportsSnapshotBuildFailure(t *testing.T) {
	reported := make(chan error, 1)
	config := validationTestConfig()
	config.RemoteWriteURL = "http://127.0.0.1/api/v1/write"
	config.RemoteWriteInterval = time.Second
	config.RemoteWriteIdleInterval = time.Minute
	config.PrometheusExporter = &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"}
	config.ErrorHandler = func(err error) { reported <- err }
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Stop()
	for _, name := range []string{"first", "second"} {
		collector := NewCounterCollector(name, nil)
		collector.Inc("duplicate_total")
		manager.RegisterCollector(collector)
	}
	if err := manager.(*managerImpl).writeMetrics(); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("write error = %v, want duplicate series", err)
	}
	select {
	case err := <-reported:
		if !errors.Is(err, ErrDuplicateSeries) {
			t.Fatalf("callback error = %v, want duplicate series", err)
		}
	case <-time.After(time.Second):
		t.Fatal("snapshot build failure did not reach ErrorHandler")
	}
}

func TestRemoteWriteIdleStopWaitsForDirectBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		releaseProvider := make(chan struct{})
		provider := &aggregationRunnerTestProvider{name: "workers", gather: func(context.Context, SnapshotEmitFunc) error {
			close(entered)
			<-releaseProvider
			return nil
		}}
		manager := newAggregationManagerForTest(t, Config{
			RemoteWriteURL:          "http://127.0.0.1/api/v1/write",
			RemoteWriteInterval:     time.Second,
			RemoteWriteIdleInterval: time.Minute,
			Aggregation:             &AggregationConfig{Providers: []SnapshotProvider{provider}},
		})
		writeDone := make(chan error, 1)
		go func() { writeDone <- manager.writeMetrics() }()
		<-entered
		stopDone := make(chan struct{})
		go func() {
			manager.Stop()
			close(stopDone)
		}()
		synctest.Wait()
		select {
		case <-stopDone:
			t.Error("Stop returned before the direct build finished")
		default:
		}
		close(releaseProvider)
		<-stopDone
		if err := <-writeDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled build error = %v, want context.Canceled", err)
		}
	})
}

func newIdleWriteTestManager(t *testing.T, exporter *PrometheusExporterConfig, respond func(*prompb.WriteRequest) int) *managerImpl {
	t.Helper()
	config := validationTestConfig()
	config.RemoteWriteURL = "http://127.0.0.1/api/v1/write"
	config.RemoteWriteInterval = time.Second
	config.RemoteWriteIdleInterval = time.Minute
	config.PrometheusExporter = exporter
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	impl.setClient(promwrite.NewClient(config.RemoteWriteURL, promwrite.HttpClient(&http.Client{
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			decoded, err := decodeRemoteWriteRequest(request)
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: respond(decoded), Body: http.NoBody, Header: make(http.Header)}, nil
		}),
	})))
	return impl
}

func idleWriteValue(request *prompb.WriteRequest) float64 {
	for _, series := range request.Timeseries {
		if protoLabels(series.Labels)["__name__"] == "app_test_events_total" {
			return series.Samples[0].Value
		}
	}
	return -1
}

func expectIdleWrite(t *testing.T, writes <-chan *prompb.WriteRequest, want float64) {
	t.Helper()
	if len(writes) != 1 {
		t.Fatalf("writes = %d, want one write with value %v", len(writes), want)
	}
	if got := idleWriteValue(<-writes); got != want {
		t.Fatalf("written value = %v, want %v", got, want)
	}
}
