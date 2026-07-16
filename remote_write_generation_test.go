package monitor

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eryajf/promwrite"
	"github.com/prometheus/prometheus/prompb"
)

func TestConcurrentForceWriteReturnsBusyWithoutCacheOrRequestWork(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	config := validationTestConfig()
	config.RemoteWriteURL = "http://remote-write.test/api/v1/write"
	config.RemoteWriteInterval = time.Hour
	config.PrometheusExporter = &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"}
	if err := Init(config); err != nil {
		t.Fatal(err)
	}
	manager := getGlobalManager().(*managerImpl)

	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRequest) }) }
	defer release()
	var transportCalls atomic.Int64
	manager.setClient(promwrite.NewClient(config.RemoteWriteURL, promwrite.HttpClient(&http.Client{
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			if transportCalls.Add(1) == 1 {
				close(requestStarted)
				select {
				case <-releaseRequest:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Header: make(http.Header)}, nil
		}),
	})))

	built := buildScalarSnapshot(t, 1)
	var builds, cacheRequests atomic.Int64
	setSnapshotCacheBuild(manager.snapshotCache, func(context.Context) (*snapshot, error) {
		builds.Add(1)
		return built, nil
	})
	manager.snapshotCache.onRequest = func(cacheConsumer, cacheResult) { cacheRequests.Add(1) }

	firstResult := make(chan error, 1)
	go func() { firstResult <- ForceWrite() }()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("first ForceWrite did not reach the blocked batch")
	}
	beforeBuilds := builds.Load()
	beforeCacheRequests := cacheRequests.Load()
	beforeTransport := transportCalls.Load()

	busyResults := make(chan error, 2)
	go func() { busyResults <- ForceWrite() }()
	go func() { busyResults <- ForceWrite() }()
	secondErr := <-busyResults
	thirdErr := <-busyResults
	afterBuilds := builds.Load()
	afterCacheRequests := cacheRequests.Load()
	afterTransport := transportCalls.Load()
	release()
	firstErr := <-firstResult

	for attempt, err := range []error{secondErr, thirdErr} {
		if !errors.Is(err, ErrRemoteWriteBusy) {
			t.Errorf("concurrent ForceWrite %d error = %v, want ErrRemoteWriteBusy", attempt+2, err)
		}
	}
	if firstErr != nil {
		t.Fatalf("first ForceWrite error = %v", firstErr)
	}
	if afterBuilds != beforeBuilds || afterCacheRequests != beforeCacheRequests || afterTransport != beforeTransport {
		t.Errorf("busy ForceWrite deltas: builds=%d cache_requests=%d transport=%d, want 0/0/0",
			afterBuilds-beforeBuilds, afterCacheRequests-beforeCacheRequests, afterTransport-beforeTransport)
	}
	if err := ForceWrite(); err != nil {
		t.Fatalf("ForceWrite after active write released: %v", err)
	}
}

func TestRemoteWriteAndPayloadLeasesBoundFullSnapshotGenerations(t *testing.T) {
	manager := newRemoteWriteManager(t, "http://remote-write.test/api/v1/write", 10, nil)
	cache := manager.snapshotCache
	base := time.Unix(1_700_000_000, 0)
	var now atomic.Int64
	now.Store(base.UnixNano())
	cache.ttl = time.Hour
	cache.now = func() time.Time { return time.Unix(0, now.Load()) }

	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	manager.setClient(promwrite.NewClient(manager.config.RemoteWriteURL, promwrite.HttpClient(&http.Client{
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			close(requestStarted)
			select {
			case <-releaseRequest:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Header: make(http.Header)}, nil
		}),
	})))

	var builds atomic.Int64
	var refsMu sync.Mutex
	var refs []weakSnapshotStorageRefs
	setSnapshotCacheBuild(cache, func(context.Context) (*snapshot, error) {
		built, tracked := newWeakTrackedSnapshot()
		built.CapturedAt = base
		built.Families = built.Families[:1]
		built.Families[0] = snapshotFamily{Name: "app_test_value", MetricType: Gauge, SampleCount: 1}
		built.Samples = []snapshotSample{{Value: float64(builds.Add(1))}}
		refsMu.Lock()
		refs = append(refs, tracked)
		refsMu.Unlock()
		return built, nil
	})

	writeResult := make(chan error, 1)
	go func() { writeResult <- manager.writeMetrics() }()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("Remote Write did not reach blocked batch")
	}

	now.Store(base.Add(2 * time.Hour).UnixNano())
	payload, releasePayload, err := cache.AcquirePayload(context.Background(), false)
	if err != nil {
		close(releaseRequest)
		t.Fatal(err)
	}
	if len(payload) == 0 {
		close(releaseRequest)
		releasePayload()
		t.Fatal("leased HTTP payload is empty")
	}
	now.Store(base.Add(4 * time.Hour).UnixNano())
	third, thirdErr := cache.Get(context.Background(), cachePull)
	buildCount := builds.Load()

	close(releaseRequest)
	writeErr := <-writeResult
	releasePayload()
	payload = nil
	if writeErr != nil {
		t.Fatalf("blocked Remote Write error = %v", writeErr)
	}
	if third != nil || !errors.Is(thirdErr, ErrRetiredPayloadBusy) {
		t.Fatalf("third generation while RW+payload leased = (%p, %v), want nil ErrRetiredPayloadBusy", third, thirdErr)
	}
	if buildCount != 2 {
		t.Fatalf("snapshot builds while two generations leased = %d, want 2", buildCount)
	}

	third, err = cache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatalf("third generation after RW release: %v", err)
	}
	if got := builds.Load(); got != 3 {
		t.Fatalf("snapshot builds after release = %d, want 3", got)
	}

	refsMu.Lock()
	oldRefs := append([]weakSnapshotStorageRefs(nil), refs[:2]...)
	refsMu.Unlock()
	task12WaitForGC(t, func() bool {
		return task12SnapshotStorageCleared(oldRefs[0]) && task12SnapshotStorageCleared(oldRefs[1])
	})
	if !task12SnapshotStorageCleared(oldRefs[0]) || !task12SnapshotStorageCleared(oldRefs[1]) {
		t.Fatal("released Remote Write or payload generation retained full snapshot backing")
	}
	runtime.KeepAlive(third)
}

func TestRemoteWriteSnapshotLeaseReleasesOnEveryCompletionPath(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		recorder := newRemoteWriteRecorder(t, nil)
		defer recorder.Close()
		manager := newRemoteWriteManager(t, recorder.URL(), 10_000, &sequenceSnapshotCollector{count: 1})
		if err := manager.writeMetrics(); err != nil {
			t.Fatal(err)
		}
		assertNoActiveRemoteWriteSnapshots(t, manager.snapshotCache, manager.snapshotCache.current.Load())
	})

	t.Run("write error", func(t *testing.T) {
		manager := newRemoteWriteManager(t, "http://remote-write.test/api/v1/write", 10_000, &sequenceSnapshotCollector{count: 1})
		manager.setClient(promwrite.NewClient(manager.config.RemoteWriteURL, promwrite.HttpClient(&http.Client{
			Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.Canceled
			}),
		})))
		if err := manager.writeMetrics(); !errors.Is(err, context.Canceled) {
			t.Fatalf("writeMetrics error = %v, want context.Canceled", err)
		}
		assertNoActiveRemoteWriteSnapshots(t, manager.snapshotCache, manager.snapshotCache.current.Load())
	})

	t.Run("partial batch", func(t *testing.T) {
		recorder := newRemoteWriteRecorder(t, func(request int, _ *prompb.WriteRequest) int {
			if request >= 1 {
				return http.StatusInternalServerError
			}
			return http.StatusNoContent
		})
		defer recorder.Close()
		manager := newRemoteWriteManager(t, recorder.URL(), 2, &sequenceSnapshotCollector{count: 5})
		var partial *remoteWritePartialError
		if err := manager.writeMetrics(); !errors.As(err, &partial) {
			t.Fatalf("writeMetrics error = %v, want remoteWritePartialError", err)
		}
		assertNoActiveRemoteWriteSnapshots(t, manager.snapshotCache, manager.snapshotCache.current.Load())
	})

	t.Run("manager cancellation", func(t *testing.T) {
		requestStarted := make(chan struct{})
		requestCanceled := make(chan struct{})
		manager := newRemoteWriteManager(t, "http://remote-write.test/api/v1/write", 10_000, &sequenceSnapshotCollector{count: 1})
		manager.setClient(promwrite.NewClient(manager.config.RemoteWriteURL, promwrite.HttpClient(&http.Client{
			Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				close(requestStarted)
				<-request.Context().Done()
				close(requestCanceled)
				return nil, request.Context().Err()
			}),
		})))
		writeResult := make(chan error, 1)
		go func() { writeResult <- manager.writeMetrics() }()
		select {
		case <-requestStarted:
		case <-time.After(time.Second):
			t.Fatal("Remote Write request did not start")
		}
		entry := manager.snapshotCache.current.Load()
		manager.Stop()
		if err := <-writeResult; !errors.Is(err, context.Canceled) {
			t.Fatalf("writeMetrics error = %v, want context.Canceled", err)
		}
		select {
		case <-requestCanceled:
		case <-time.After(time.Second):
			t.Fatal("transport did not observe manager cancellation")
		}
		assertNoActiveRemoteWriteSnapshots(t, manager.snapshotCache, entry)
	})
}

func TestSnapshotLeaseReleaseRechecksConcurrentReaderBeforeRetiredCleanup(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	defer cache.Close()
	entry, err := cache.publish(&snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	releaseFirst, err := cache.acquireSnapshot(entry)
	if err != nil {
		t.Fatal(err)
	}

	cache.mu.Lock()
	firstDone := make(chan struct{})
	go func() {
		releaseFirst()
		close(firstDone)
	}()
	for entry.snapshotLease.activeSnapshots.Load() != 0 {
		runtime.Gosched()
	}
	entry.snapshotLease.activeSnapshots.Add(1)
	entry.snapshotLease.retired = true
	cache.retiredGenerations = 1
	cache.current.Store(&cachedSnapshot{snapshot: &snapshot{}, snapshotLease: &snapshotLease{}, generation: 2, expiresAt: time.Now().Add(time.Hour)})
	cache.mu.Unlock()
	<-firstDone

	cache.mu.Lock()
	retired := cache.retiredGenerations
	cache.mu.Unlock()
	if retired != 1 {
		t.Fatalf("retired generations after concurrent reader = %d, want 1", retired)
	}
	releaseSecond := cache.releaseLease(entry.snapshotLease, &entry.snapshotLease.activeSnapshots)
	releaseSecond()
	cache.mu.Lock()
	retired = cache.retiredGenerations
	cache.mu.Unlock()
	if retired != 0 {
		t.Fatalf("retired generations after final release = %d, want 0", retired)
	}
}

func assertNoActiveRemoteWriteSnapshots(t *testing.T, cache *snapshotCache, entry *cachedSnapshot) {
	t.Helper()
	if entry == nil {
		t.Fatal("snapshot cache has no generation")
	}
	if got := entry.snapshotLease.activeSnapshots.Load(); got != 0 {
		t.Fatalf("active Remote Write snapshot leases = %d, want 0", got)
	}
	cache.mu.Lock()
	retired := cache.retiredGenerations
	cache.mu.Unlock()
	if retired != 0 {
		t.Fatalf("retired snapshot generations = %d, want 0", retired)
	}
}
