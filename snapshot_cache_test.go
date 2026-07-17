package monitor

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"
)

func TestSnapshotCacheCoalescesConcurrentBuilds(t *testing.T) {
	const callers = 12

	var builds atomic.Int64
	started := make(chan struct{})
	release := make(chan struct{})
	cache := newSnapshotCache(time.Second, func(context.Context) (*snapshot, error) {
		if builds.Add(1) == 1 {
			close(started)
		}
		<-release
		return &snapshot{CapturedAt: time.Now()}, nil
	})
	defer cache.Close()

	var misses atomic.Int64
	allWaiting := make(chan struct{})
	cache.onRequest = func(_ cacheConsumer, result cacheResult) {
		if result == cacheMiss && misses.Add(1) == callers {
			close(allWaiting)
		}
	}

	results := make(chan *cachedSnapshot, callers)
	errs := make(chan error, callers)
	var callersWG sync.WaitGroup
	callersWG.Add(callers)
	for range callers {
		go func() {
			defer callersWG.Done()
			got, err := cache.Get(context.Background(), cachePull)
			results <- got
			errs <- err
		}()
	}

	<-started
	<-allWaiting
	close(release)
	callersWG.Wait()
	close(results)
	close(errs)

	if got := builds.Load(); got != 1 {
		t.Fatalf("build count = %d, want 1", got)
	}
	var first *cachedSnapshot
	for got := range results {
		if first == nil {
			first = got
		} else if got != first {
			t.Fatal("concurrent callers received different cache entries")
		}
	}
	for err := range errs {
		if err != nil {
			t.Fatalf("Get returned error: %v", err)
		}
	}
}

func TestSnapshotCacheFreshnessBoundaryAndRequestAccounting(t *testing.T) {
	now := time.Unix(100, 0)
	var builds atomic.Int64
	cache := newSnapshotCache(time.Second, func(context.Context) (*snapshot, error) {
		builds.Add(1)
		return &snapshot{CapturedAt: now}, nil
	})
	cache.now = func() time.Time { return now }
	defer cache.Close()

	var requests [cacheConsumerCount][cacheResultCount]int
	cache.onRequest = func(consumer cacheConsumer, result cacheResult) {
		requests[consumer][result]++
	}

	first, err := cache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second - time.Nanosecond)
	second, err := cache.Get(context.Background(), cachePush)
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatal("fresh cache entry was rebuilt")
	}
	now = now.Add(time.Nanosecond)
	third, err := cache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatal(err)
	}
	if third == second {
		t.Fatal("entry at exact TTL boundary was treated as fresh")
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("build count = %d, want 2", got)
	}
	want := [cacheConsumerCount][cacheResultCount]int{
		cachePush: [cacheResultCount]int{cacheHit: 1},
		cachePull: [cacheResultCount]int{cacheMiss: 2},
	}
	if requests != want {
		t.Fatalf("request accounting = %#v, want %#v", requests, want)
	}
}

func TestSnapshotCacheCallerCancellationDoesNotCancelSharedBuild(t *testing.T) {
	type contextKey struct{}

	var builds atomic.Int64
	started := make(chan struct{})
	release := make(chan struct{})
	buildContext := make(chan context.Context, 1)
	cache := newSnapshotCache(time.Second, func(ctx context.Context) (*snapshot, error) {
		builds.Add(1)
		buildContext <- ctx
		close(started)
		<-release
		return &snapshot{CapturedAt: time.Now()}, nil
	})
	defer cache.Close()

	var misses atomic.Int64
	twoWaiters := make(chan struct{})
	cache.onRequest = func(_ cacheConsumer, result cacheResult) {
		if result == cacheMiss && misses.Add(1) == 2 {
			close(twoWaiters)
		}
	}

	callerCtx, cancelCaller := context.WithTimeout(context.WithValue(context.Background(), contextKey{}, "caller"), time.Hour)
	defer cancelCaller()
	firstCtx, cancelFirst := context.WithCancel(callerCtx)
	firstResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(firstCtx, cachePull)
		firstResult <- err
	}()
	<-started

	secondResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(context.Background(), cachePush)
		secondResult <- err
	}()
	<-twoWaiters
	cancelFirst()
	if err := <-firstResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter error = %v, want context.Canceled", err)
	}

	ownedCtx := <-buildContext
	if got := ownedCtx.Value(contextKey{}); got != nil {
		t.Fatalf("shared build inherited caller context value %v", got)
	}
	if deadline, ok := ownedCtx.Deadline(); ok {
		t.Fatalf("shared build inherited caller deadline %v", deadline)
	}
	select {
	case <-ownedCtx.Done():
		t.Fatal("caller cancellation canceled shared build context")
	default:
	}
	close(release)
	if err := <-secondResult; err != nil {
		t.Fatalf("remaining waiter error: %v", err)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("build count = %d, want 1", got)
	}
}

func TestSnapshotCacheSingleWaiterCancellationCancelsSharedBuild(t *testing.T) {
	started := make(chan struct{})
	buildCause := make(chan error, 1)
	cache := newSnapshotCache(time.Second, func(ctx context.Context) (*snapshot, error) {
		close(started)
		<-ctx.Done()
		buildCause <- context.Cause(ctx)
		return nil, context.Cause(ctx)
	})
	defer cache.Close()

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := cache.Get(ctx, cachePull)
		result <- err
	}()
	<-started
	cancel()

	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("Get error = %v, want context.Canceled", err)
	}
	select {
	case cause := <-buildCause:
		if !errors.Is(cause, context.Canceled) {
			t.Fatalf("shared build cause = %v, want context.Canceled", cause)
		}
	case <-time.After(time.Second):
		t.Fatal("last waiter cancellation did not cancel shared build")
	}
	if current := cache.current.Load(); current != nil {
		t.Fatalf("canceled build published cache entry %p", current)
	}
}

func TestSnapshotCacheWaiterCancellationReturnsCustomCause(t *testing.T) {
	started := make(chan struct{})
	cache := newSnapshotCache(time.Second, func(ctx context.Context) (*snapshot, error) {
		close(started)
		<-ctx.Done()
		return nil, context.Cause(ctx)
	})
	defer cache.Close()

	want := errors.New("caller stopped waiting")
	ctx, cancel := context.WithCancelCause(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := cache.Get(ctx, cachePull)
		result <- err
	}()
	<-started
	cancel(want)

	if err := <-result; !errors.Is(err, want) {
		t.Fatalf("Get error = %v, want custom cause %v", err, want)
	}
}

func TestSnapshotCacheAllWaitersCancelSharedBuild(t *testing.T) {
	started := make(chan struct{})
	buildCause := make(chan error, 1)
	cache := newSnapshotCache(time.Second, func(ctx context.Context) (*snapshot, error) {
		close(started)
		<-ctx.Done()
		buildCause <- context.Cause(ctx)
		return nil, context.Cause(ctx)
	})
	defer cache.Close()

	firstCause := errors.New("first waiter canceled")
	firstCtx, cancelFirst := context.WithCancelCause(context.Background())
	secondCause := errors.New("second waiter canceled")
	secondCtx, cancelSecond := context.WithCancelCause(context.Background())
	firstResult := make(chan error, 1)
	secondResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(firstCtx, cachePull)
		firstResult <- err
	}()
	<-started
	go func() {
		_, err := cache.Get(secondCtx, cachePush)
		secondResult <- err
	}()
	waitForSnapshotBuildWaiters(t, cache, 2)

	cancelFirst(firstCause)
	if err := <-firstResult; !errors.Is(err, firstCause) {
		t.Fatalf("first Get error = %v, want %v", err, firstCause)
	}
	select {
	case cause := <-buildCause:
		t.Fatalf("first waiter cancellation ended shared build with %v", cause)
	default:
	}

	cancelSecond(secondCause)
	if err := <-secondResult; !errors.Is(err, secondCause) {
		t.Fatalf("second Get error = %v, want %v", err, secondCause)
	}
	select {
	case cause := <-buildCause:
		if !errors.Is(cause, secondCause) {
			t.Fatalf("shared build cause = %v, want last waiter cause %v", cause, secondCause)
		}
	case <-time.After(time.Second):
		t.Fatal("all waiter cancellation did not end shared build")
	}
}

func TestSnapshotCacheAbandonedBuildCannotPublishAndNewWaiterRetries(t *testing.T) {
	var builds atomic.Int64
	firstStarted := make(chan context.Context, 1)
	firstRelease := make(chan struct{})
	var releaseFirst sync.Once
	secondStarted := make(chan struct{})
	cache := newSnapshotCache(time.Second, func(ctx context.Context) (*snapshot, error) {
		switch builds.Add(1) {
		case 1:
			firstStarted <- ctx
			<-firstRelease
			return &snapshot{textPayload: []byte("abandoned")}, nil
		case 2:
			close(secondStarted)
			return &snapshot{textPayload: []byte("replacement")}, nil
		default:
			return nil, errors.New("unexpected extra build")
		}
	})
	t.Cleanup(func() {
		releaseFirst.Do(func() { close(firstRelease) })
		cache.Close()
	})

	var misses atomic.Int64
	secondRequested := make(chan struct{})
	cache.onRequest = func(_ cacheConsumer, result cacheResult) {
		if result == cacheMiss && misses.Add(1) == 2 {
			close(secondRequested)
		}
	}
	var buildResults, buildErrors atomic.Int64
	cache.onBuildResult = func(*snapshot, error, time.Duration) { buildResults.Add(1) }
	cache.onBuildError = func(error) { buildErrors.Add(1) }

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(firstCtx, cachePull)
		firstResult <- err
	}()
	sharedCtx := <-firstStarted
	cancelFirst()
	if err := <-firstResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoning Get error = %v, want context.Canceled", err)
	}
	select {
	case <-sharedCtx.Done():
	default:
		t.Fatal("abandoned build context was not canceled")
	}

	secondResult := make(chan struct {
		entry *cachedSnapshot
		err   error
	}, 1)
	go func() {
		entry, err := cache.Get(context.Background(), cachePush)
		secondResult <- struct {
			entry *cachedSnapshot
			err   error
		}{entry: entry, err: err}
	}()
	<-secondRequested
	runtime.Gosched()
	if got := builds.Load(); got != 1 {
		t.Fatalf("build count while abandoned build was running = %d, want 1", got)
	}
	select {
	case <-secondStarted:
		t.Fatal("new waiter started a concurrent build before abandoned build exited")
	default:
	}
	select {
	case result := <-secondResult:
		t.Fatalf("new waiter returned before abandoned build exited: (%p, %v)", result.entry, result.err)
	default:
	}

	releaseFirst.Do(func() { close(firstRelease) })
	result := <-secondResult
	if result.err != nil || result.entry == nil {
		t.Fatalf("retry Get = (%p, %v), want successful replacement", result.entry, result.err)
	}
	if got := string(result.entry.textPayload); got != "replacement" {
		t.Fatalf("published payload = %q, want replacement", got)
	}
	if current := cache.current.Load(); current != result.entry {
		t.Fatalf("current entry = %p, want replacement %p", current, result.entry)
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("build count = %d, want 2", got)
	}
	if got := misses.Load(); got != 2 {
		t.Fatalf("request miss count = %d, want one per Get", got)
	}
	if got := buildResults.Load(); got != 2 {
		t.Fatalf("build result callbacks = %d, want one per generation", got)
	}
	if got := buildErrors.Load(); got != 0 {
		t.Fatalf("build error callbacks = %d, want abandoned cancellation suppressed", got)
	}
}

func TestSnapshotCacheWaiterCanCancelWhileAbandonedBuildExits(t *testing.T) {
	var builds atomic.Int64
	firstStarted := make(chan struct{})
	firstRelease := make(chan struct{})
	var releaseFirst sync.Once
	cache := newSnapshotCache(time.Second, func(context.Context) (*snapshot, error) {
		builds.Add(1)
		close(firstStarted)
		<-firstRelease
		return &snapshot{textPayload: []byte("abandoned")}, nil
	})
	t.Cleanup(func() {
		releaseFirst.Do(func() { close(firstRelease) })
		cache.Close()
	})

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(firstCtx, cachePull)
		firstResult <- err
	}()
	<-firstStarted
	cancelFirst()
	if err := <-firstResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoning Get error = %v, want context.Canceled", err)
	}

	want := errors.New("new waiter stopped")
	secondCtx, cancelSecond := context.WithCancelCause(context.Background())
	secondResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(secondCtx, cachePush)
		secondResult <- err
	}()
	cancelSecond(want)
	if err := <-secondResult; !errors.Is(err, want) {
		t.Fatalf("new waiter error = %v, want %v", err, want)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("build count before abandoned build exit = %d, want 1", got)
	}
	releaseFirst.Do(func() { close(firstRelease) })
}

func TestSnapshotCacheExpiryUsesGenerationIdentity(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	defer cache.Close()

	first, err := cache.publish(&snapshot{CapturedAt: time.Unix(1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.publish(&snapshot{CapturedAt: time.Unix(2, 0)})
	if err != nil {
		t.Fatal(err)
	}
	cache.expire(first.generation)
	if got := cache.current.Load(); got != second {
		t.Fatalf("old generation expiry cleared current entry: got %p, want %p", got, second)
	}
	cache.expire(second.generation)
	if got := cache.current.Load(); got != nil {
		t.Fatalf("expired entry retained: %p", got)
	}
}

func TestSnapshotCacheRejectsThirdRetainedPayloadGeneration(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	defer cache.Close()

	first, err := cache.publish(&snapshot{textPayload: []byte("first")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.publish(&snapshot{textPayload: []byte("second")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := cache.publish(&snapshot{textPayload: []byte("third")}); !errors.Is(err, ErrRetiredPayloadBusy) {
		t.Fatalf("third publication error = %v, want ErrRetiredPayloadBusy", err)
	}
	if got := cache.current.Load(); got != second {
		t.Fatal("failed third publication replaced current entry")
	}
	if got := cache.retiredGenerations; got != 1 {
		t.Fatalf("retired generations = %d, want 1", got)
	}

	releaseFirst()
	releaseFirst()
	third, err := cache.publish(&snapshot{textPayload: []byte("third")})
	if err != nil {
		t.Fatal(err)
	}
	if got := cache.current.Load(); got != third {
		t.Fatal("third publication did not become current after release")
	}
	releaseSecond()
	releaseSecond()
	if got := cache.retiredGenerations; got != 0 {
		t.Fatalf("retired generations after final releases = %d, want 0", got)
	}
}

func TestSnapshotCachePullBusyPreflightSkipsBuildAndRecoversAfterRelease(t *testing.T) {
	base := time.Unix(100, 0)
	var builds atomic.Int64
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		builds.Add(1)
		return &snapshot{textPayload: []byte("third")}, nil
	})
	cache.now = func() time.Time { return base }
	defer cache.Close()

	first, err := cache.publish(&snapshot{textPayload: []byte("first")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.publish(&snapshot{textPayload: []byte("second")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSecond()

	base = base.Add(2 * time.Hour)
	generationBefore := cache.nextGeneration.Load()
	if got, err := cache.Get(context.Background(), cachePull); got != nil || !errors.Is(err, ErrRetiredPayloadBusy) {
		t.Fatalf("busy pull = (%p, %v), want (nil, ErrRetiredPayloadBusy)", got, err)
	}
	if got := builds.Load(); got != 0 {
		t.Fatalf("busy pull builds = %d, want 0", got)
	}
	if got := cache.nextGeneration.Load(); got != generationBefore {
		t.Fatalf("busy pull advanced generation from %d to %d", generationBefore, got)
	}
	if got := cache.current.Load(); got != second {
		t.Fatal("busy pull replaced current snapshot")
	}

	releaseFirst()
	third, err := cache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatalf("pull after release returned error: %v", err)
	}
	if third == nil {
		t.Fatal("pull after release returned nil snapshot")
	}
	if string(third.textPayload) != "third" {
		t.Fatalf("pull after release payload = %q, want third", third.textPayload)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("pull-after-release builds = %d, want 1", got)
	}
}

func TestSnapshotCachePullPreflightUsesFreshGenerationWonByRace(t *testing.T) {
	base := time.Unix(100, 0)
	var builds atomic.Int64
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		builds.Add(1)
		return &snapshot{textPayload: []byte("unexpected build")}, nil
	})
	cache.now = func() time.Time { return base }
	defer cache.Close()

	first, err := cache.publish(&snapshot{textPayload: []byte("first")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFirst()
	if _, err := cache.publish(&snapshot{textPayload: []byte("stale")}); err != nil {
		t.Fatal(err)
	}
	base = base.Add(2 * time.Hour)

	requestMiss := make(chan struct{})
	continueRequest := make(chan struct{})
	cache.onRequest = func(consumer cacheConsumer, result cacheResult) {
		if consumer == cachePull && result == cacheMiss {
			close(requestMiss)
			<-continueRequest
		}
	}
	type getResult struct {
		entry *cachedSnapshot
		err   error
	}
	result := make(chan getResult, 1)
	go func() {
		entry, err := cache.Get(context.Background(), cachePull)
		result <- getResult{entry: entry, err: err}
	}()
	<-requestMiss

	fresh, err := cache.publish(&snapshot{textPayload: []byte("fresh winner")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFresh, err := cache.acquirePayload(fresh, false)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFresh()
	close(continueRequest)

	got := <-result
	if got.err != nil || got.entry != fresh {
		t.Fatalf("raced pull = (%p, %v), want fresh generation %p", got.entry, got.err, fresh)
	}
	if builds.Load() != 0 {
		t.Fatalf("raced fresh hit builds = %d, want 0", builds.Load())
	}
}

func TestSnapshotCachePushBusyStillBuildsPublicationFallback(t *testing.T) {
	base := time.Unix(100, 0)
	var builds atomic.Int64
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		builds.Add(1)
		return &snapshot{textPayload: []byte("push fallback")}, nil
	})
	cache.now = func() time.Time { return base }
	defer cache.Close()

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

	base = base.Add(2 * time.Hour)
	got, err := cache.Get(context.Background(), cachePush)
	if got != nil {
		t.Fatalf("busy push returned cached snapshot %p", got)
	}
	var publishErr *snapshotPublishError
	if !errors.As(err, &publishErr) || !errors.Is(err, ErrRetiredPayloadBusy) || publishErr.snapshot == nil {
		t.Fatalf("busy push error = %v, want snapshotPublishError fallback", err)
	}
	if string(publishErr.snapshot.textPayload) != "push fallback" {
		t.Fatalf("push fallback payload = %q", publishErr.snapshot.textPayload)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("busy push builds = %d, want 1", got)
	}
}

func TestSnapshotCachePullBusyReleaseRaceRecoversWithoutDuplicateBuild(t *testing.T) {
	for iteration := 0; iteration < 50; iteration++ {
		base := time.Unix(100, 0)
		var builds atomic.Int64
		cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
			builds.Add(1)
			return &snapshot{textPayload: []byte("recovered")}, nil
		})
		cache.now = func() time.Time { return base }

		first, err := cache.publish(&snapshot{textPayload: []byte("first")})
		if err != nil {
			t.Fatal(err)
		}
		_, releaseFirst, err := cache.acquirePayload(first, false)
		if err != nil {
			t.Fatal(err)
		}
		second, err := cache.publish(&snapshot{textPayload: []byte("second")})
		if err != nil {
			t.Fatal(err)
		}
		_, releaseSecond, err := cache.acquirePayload(second, false)
		if err != nil {
			t.Fatal(err)
		}
		base = base.Add(2 * time.Hour)

		start := make(chan struct{})
		result := make(chan error, 1)
		releaseDone := make(chan struct{})
		go func() {
			<-start
			_, err := cache.Get(context.Background(), cachePull)
			result <- err
		}()
		go func() {
			<-start
			releaseFirst()
			close(releaseDone)
		}()
		close(start)
		if err := <-result; err != nil && !errors.Is(err, ErrRetiredPayloadBusy) {
			t.Fatalf("iteration %d raced pull error = %v", iteration, err)
		}
		<-releaseDone
		if builds.Load() == 0 {
			if _, err := cache.Get(context.Background(), cachePull); err != nil {
				t.Fatalf("iteration %d recovery pull error: %v", iteration, err)
			}
		}
		if got := builds.Load(); got != 1 {
			t.Fatalf("iteration %d builds = %d, want 1", iteration, got)
		}
		releaseSecond()
		cache.Close()
	}
}

func TestSnapshotCacheAcquirePayloadRetriesOnceWhenExpiryWins(t *testing.T) {
	base := time.Unix(100, 0)
	var builds atomic.Int64
	cache := newSnapshotCache(time.Second, func(context.Context) (*snapshot, error) {
		builds.Add(1)
		return &snapshot{textPayload: []byte("new"), gzipPayload: []byte("new-gzip")}, nil
	})
	defer cache.Close()

	cache.now = func() time.Time { return base }
	old, err := cache.publish(&snapshot{textPayload: []byte("old"), gzipPayload: []byte("old-gzip")})
	if err != nil {
		t.Fatal(err)
	}

	var nowCalls atomic.Int64
	cache.now = func() time.Time {
		switch nowCalls.Add(1) {
		case 1:
			return base.Add(time.Second - time.Nanosecond)
		default:
			return base.Add(time.Second)
		}
	}
	payload, release, err := cache.AcquirePayload(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if string(payload) != "new-gzip" {
		t.Fatalf("payload = %q, want new-gzip", payload)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("retry build count = %d, want 1", got)
	}
	if old.activePayloads.Load() != 0 {
		t.Fatal("expired entry acquired a payload")
	}
}

func TestSnapshotCacheBuildFailureDoesNotReplaceCurrentAndCanRetry(t *testing.T) {
	buildErr := errors.New("build failed")
	var builds atomic.Int64
	cache := newSnapshotCache(time.Second, func(context.Context) (*snapshot, error) {
		if builds.Add(1) == 1 {
			return nil, buildErr
		}
		return &snapshot{CapturedAt: time.Now()}, nil
	})
	defer cache.Close()

	if got, err := cache.Get(context.Background(), cachePull); got != nil || !errors.Is(err, buildErr) {
		t.Fatalf("first Get = (%p, %v), want (nil, build error)", got, err)
	}
	if cache.current.Load() != nil {
		t.Fatal("failed build published a current entry")
	}
	if got, err := cache.Get(context.Background(), cachePull); got == nil || err != nil {
		t.Fatalf("retry Get = (%p, %v), want successful entry", got, err)
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("build count = %d, want 2", got)
	}
}

func TestSnapshotCacheCloseRejectsBuildThatIgnoresCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		close(started)
		<-release
		return &snapshot{CapturedAt: time.Now()}, nil
	})

	getResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(context.Background(), cachePull)
		getResult <- err
	}()
	<-started

	closed := make(chan struct{})
	go func() {
		cache.Close()
		close(closed)
	}()
	<-cache.ctx.Done()
	close(release)
	<-closed

	if got := cache.current.Load(); got != nil {
		t.Fatalf("build published after Close began: %p", got)
	}
	if err := <-getResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("Get error = %v, want context.Canceled", err)
	}
	if got, err := cache.Get(context.Background(), cachePush); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Get after Close = (%p, %v), want (nil, context.Canceled)", got, err)
	}
}

func TestSnapshotCacheCloseCancelsSharedBuildAndWaitingGet(t *testing.T) {
	started := make(chan struct{})
	buildCause := make(chan error, 1)
	cache := newSnapshotCache(time.Hour, func(ctx context.Context) (*snapshot, error) {
		close(started)
		<-ctx.Done()
		buildCause <- context.Cause(ctx)
		return nil, context.Cause(ctx)
	})

	getResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(context.Background(), cachePull)
		getResult <- err
	}()
	<-started
	cache.Close()

	if cause := <-buildCause; !errors.Is(cause, context.Canceled) {
		t.Fatalf("shared build cause = %v, want context.Canceled", cause)
	}
	if err := <-getResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting Get error = %v, want context.Canceled", err)
	}
	cache.buildCoordinator.mu.Lock()
	call := cache.buildCoordinator.current
	cache.buildCoordinator.mu.Unlock()
	if call != nil {
		t.Fatalf("Close retained completed build call %p", call)
	}
	if cache.build != nil {
		t.Fatal("Close retained provider build closure")
	}
}

func TestSnapshotCacheGetRejectsFreshEntryAfterCloseLinearizes(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	if _, err := cache.publish(&snapshot{CapturedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var hits, misses atomic.Int64
	cache.onRequest = func(_ cacheConsumer, result cacheResult) {
		if result == cacheHit {
			hits.Add(1)
		} else {
			misses.Add(1)
		}
	}

	cache.mu.Lock()
	closed := make(chan struct{})
	go func() {
		cache.Close()
		close(closed)
	}()
	for {
		cache.buildGate.RLock()
		isClosed := cache.closed
		cache.buildGate.RUnlock()
		if isClosed {
			break
		}
		runtime.Gosched()
	}
	got, err := cache.Get(context.Background(), cachePull)
	cache.mu.Unlock()
	<-closed

	if got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Get after Close linearized = (%p, %v), want (nil, context.Canceled)", got, err)
	}
	if hits.Load() != 0 || misses.Load() != 1 {
		t.Fatalf("request accounting after Close = hits %d misses %d, want 0/1", hits.Load(), misses.Load())
	}
}

func TestSnapshotCacheCloseIsConcurrentAndIdempotent(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	if _, err := cache.publish(&snapshot{CapturedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	const callers = 16
	var wg sync.WaitGroup
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			cache.Close()
		}()
	}
	wg.Wait()
	if cache.current.Load() != nil || cache.timer != nil {
		t.Fatal("concurrent Close retained cache expiry state")
	}
	select {
	case <-cache.ctx.Done():
	default:
		t.Fatal("concurrent Close did not cancel owned context")
	}
}

func TestSnapshotCacheCloseGetAndPublicationDoNotDeadlock(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	returning := make(chan struct{})
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		close(started)
		<-release
		close(returning)
		return &snapshot{CapturedAt: time.Now()}, nil
	})

	var misses atomic.Int64
	secondRequested := make(chan struct{})
	cache.onRequest = func(_ cacheConsumer, result cacheResult) {
		if result == cacheMiss && misses.Add(1) == 2 {
			close(secondRequested)
		}
	}
	firstResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(context.Background(), cachePull)
		firstResult <- err
	}()
	<-started

	cache.buildCoordinator.mu.Lock()
	close(release)
	<-returning
	<-time.After(2 * time.Millisecond)

	secondResult := make(chan error, 1)
	go func() {
		_, err := cache.Get(context.Background(), cachePush)
		secondResult <- err
	}()
	<-secondRequested
	waitForBuildGateReader(t, cache)

	closeStarted := make(chan struct{})
	closed := make(chan struct{})
	go func() {
		close(closeStarted)
		cache.Close()
		close(closed)
	}()
	<-closeStarted
	waitForBuildGateWriter(t, cache)
	cache.buildCoordinator.mu.Unlock()

	select {
	case <-firstResult:
	case <-time.After(time.Second):
		t.Fatal("first Get deadlocked during build publication")
	}
	select {
	case <-secondResult:
	case <-time.After(time.Second):
		t.Fatal("second Get deadlocked during build publication")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close deadlocked during build publication")
	}
}

func TestSnapshotCacheCompletionCancellationRaceClearsCallResult(t *testing.T) {
	const iterations = 256
	for iteration := range iterations {
		started := make(chan struct{})
		release := make(chan struct{})
		cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
			close(started)
			<-release
			return &snapshot{textPayload: []byte("race")}, nil
		})
		cause := errors.New("race waiter canceled")
		ctx, cancel := context.WithCancelCause(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := cache.Get(ctx, cachePull)
			result <- err
		}()
		<-started
		cache.buildCoordinator.mu.Lock()
		call := cache.buildCoordinator.current
		cache.buildCoordinator.mu.Unlock()
		if call == nil {
			t.Fatalf("iteration %d: missing active build call", iteration)
		}

		startRace := make(chan struct{})
		var race sync.WaitGroup
		race.Add(2)
		go func() {
			defer race.Done()
			<-startRace
			cancel(cause)
		}()
		go func() {
			defer race.Done()
			<-startRace
			close(release)
		}()
		close(startRace)
		err := <-result
		race.Wait()
		if err != nil && !errors.Is(err, cause) {
			t.Fatalf("iteration %d: Get error = %v, want success or %v", iteration, err, cause)
		}
		<-call.done
		callDone := call.done
		cache.buildCoordinator.mu.Lock()
		waiters := call.waiters
		completed := call.completed
		retainedResult := call.result
		retainedErr := call.err
		cache.buildCoordinator.mu.Unlock()
		if waiters != 0 || !completed {
			t.Fatalf("iteration %d: completed call state = waiters %d completed %t", iteration, waiters, completed)
		}
		if retainedResult != nil || retainedErr != nil {
			t.Fatalf("iteration %d: completed call retained result (%p, %v)", iteration, retainedResult, retainedErr)
		}
		cache.Close()
		runtime.KeepAlive(callDone)
	}
}

func TestSnapshotCacheTimerExpiresCurrentWithoutFutureTraffic(t *testing.T) {
	cache := newSnapshotCache(2*time.Millisecond, nil)
	defer cache.Close()
	if _, err := cache.publish(&snapshot{CapturedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for cache.current.Load() != nil {
		select {
		case <-deadline.C:
			t.Fatal("timer did not clear current snapshot")
		default:
			runtime.Gosched()
		}
	}
}

func TestSnapshotCacheAcquirePayloadReturnsExactBackingAndSurvivesRetirement(t *testing.T) {
	textPayload := []byte("plain payload")
	gzipPayload := []byte("gzip payload")
	cache := newSnapshotCache(time.Hour, nil)
	entry, err := cache.publish(&snapshot{textPayload: textPayload, gzipPayload: gzipPayload})
	if err != nil {
		t.Fatal(err)
	}

	plain, releasePlain, err := cache.acquirePayload(entry, false)
	if err != nil {
		t.Fatal(err)
	}
	compressed, releaseCompressed, err := cache.acquirePayload(entry, true)
	if err != nil {
		t.Fatal(err)
	}
	if unsafe.SliceData(plain) != unsafe.SliceData(textPayload) {
		t.Fatal("text payload was copied")
	}
	if unsafe.SliceData(compressed) != unsafe.SliceData(gzipPayload) {
		t.Fatal("gzip payload was copied")
	}

	if _, err := cache.publish(&snapshot{textPayload: []byte("replacement")}); err != nil {
		t.Fatal(err)
	}
	cache.Close()
	if string(plain) != "plain payload" || string(compressed) != "gzip payload" {
		t.Fatalf("payload changed after retirement/close: plain=%q gzip=%q", plain, compressed)
	}
	releasePlain()
	releaseCompressed()
	if got := cache.retiredGenerations; got != 0 {
		t.Fatalf("retired generations after releases = %d, want 0", got)
	}
}

func TestSnapshotCacheExplicitExpiryMakesUnleasedCurrentCollectible(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	weakSnapshot := publishAndExpireWeakSnapshot(t, cache)
	forceTwoGCs()
	if weakSnapshot.Value() != nil {
		t.Fatal("explicitly expired current snapshot remains reachable")
	}
	cache.Close()
}

func TestSnapshotCacheLeaseRetainsOnlySelectedPayload(t *testing.T) {
	for _, gzip := range []bool{false, true} {
		name := "text"
		if gzip {
			name = "gzip"
		}
		t.Run(name, func(t *testing.T) {
			cache := newSnapshotCache(time.Hour, nil)
			lease := publishAcquireAndRetireWeakPayload(t, cache, gzip, false)
			forceTwoGCs()
			assertLeaseRetainsOnlySelectedPayload(t, lease, gzip)

			lease.release()
			lease.release()
			lease.release = nil
			lease.payload = nil
			forceTwoGCs()
			if !lease.refs.selected(gzip).cleared() {
				t.Fatal("selected payload backing remains reachable after final release and caller drop")
			}
			if lease.refs.lease.Value() != nil {
				t.Fatal("lease state remains reachable after final release and closure drop")
			}
			if got := cache.retiredGenerations; got != 0 {
				t.Fatalf("retired generations = %d, want 0", got)
			}
			cache.Close()
		})
	}
}

func TestSnapshotCacheReplacementLeaseRetainsOnlySelectedPayload(t *testing.T) {
	for _, gzip := range []bool{false, true} {
		name := "text"
		if gzip {
			name = "gzip"
		}
		t.Run(name, func(t *testing.T) {
			cache := newSnapshotCache(time.Hour, nil)
			var refs weakSnapshotPayloadRefs
			t.Run("active", func(t *testing.T) {
				refs = exerciseReplacementLease(t, cache, gzip)
			})
			if got := cache.retiredGenerations; got != 0 {
				t.Fatalf("retired generations after release = %d, want 0", got)
			}
			// snapshotLease is tiny and pointer-free, so its weak pointer may share
			// an allocation batch with the live replacement lease.
			cache.Close()
			forceTwoGCs()
			if !refs.selected(gzip).cleared() {
				t.Fatal("selected payload backing remains reachable after final release and caller drop")
			}
			if refs.lease.Value() != nil {
				t.Fatal("lease state remains reachable after final release and closure drop")
			}
		})
	}
}

//go:noinline
func exerciseReplacementLease(t *testing.T, cache *snapshotCache, gzip bool) weakSnapshotPayloadRefs {
	t.Helper()
	lease, replacement := publishAcquireAndReplaceWeakPayload(t, cache, gzip)
	forceTwoGCs()
	assertLeaseRetainsOnlySelectedPayload(t, lease, gzip)
	if got := cache.current.Load(); got != replacement {
		t.Fatal("replacement publication is not current")
	}
	if got := cache.retiredGenerations; got != 1 {
		t.Fatalf("retired generations before release = %d, want 1", got)
	}

	lease.release()
	lease.release()
	refs := lease.refs
	lease.release = nil
	lease.payload = nil
	lease = activeWeakPayloadLease{}
	return refs
}

func TestSnapshotCacheCloseWithActiveLeaseRetainsOnlySelectedPayload(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	lease := publishAcquireAndRetireWeakPayload(t, cache, true, true)
	forceTwoGCs()
	assertLeaseRetainsOnlySelectedPayload(t, lease, true)

	lease.release()
	lease.release()
	lease.release = nil
	lease.payload = nil
	forceTwoGCs()
	if !lease.refs.gzip.cleared() {
		t.Fatal("selected gzip backing remains reachable after final release and caller drop")
	}
	if lease.refs.lease.Value() != nil {
		t.Fatal("lease state remains reachable after final release and closure drop")
	}
	if got := cache.retiredGenerations; got != 0 {
		t.Fatalf("retired generations = %d, want 0", got)
	}
}

func TestSnapshotCacheCloseReleasesCurrentPayloadAndCanonicalArena(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	weakSnapshot, weakPayload, weakArena := publishWeakSnapshotWithArena(t, cache)
	cache.Close()
	forceTwoGCs()
	if weakSnapshot.Value() != nil {
		t.Fatal("Close retained current snapshot")
	}
	if weakPayload.Value() != nil {
		t.Fatal("Close retained current payload backing")
	}
	if weakArena.Value() != nil {
		t.Fatal("Close retained current canonical label arena")
	}
}

func TestSnapshotCacheCloseClearsManagerOwningClosuresWithActiveLease(t *testing.T) {
	cache, weakBuild, weakRequest, weakNow := newSnapshotCacheWithWeakClosureMarkers()
	entry, err := cache.publish(&snapshot{textPayload: []byte("still valid")})
	if err != nil {
		t.Fatal(err)
	}
	payload, release, err := cache.acquirePayload(entry, false)
	if err != nil {
		t.Fatal(err)
	}
	cache.Close()
	forceTwoGCs()
	if weakBuild.Value() != nil {
		t.Fatal("Close retained state captured by the cache build closure")
	}
	if weakRequest.Value() != nil {
		t.Fatal("Close retained state captured by the cache request callback")
	}
	if weakNow.Value() != nil {
		t.Fatal("Close retained state captured by the cache clock callback")
	}
	if string(payload) != "still valid" {
		t.Fatalf("selected payload changed after Close: %q", payload)
	}
	release()
}

func TestSnapshotCacheFailedThirdPublicationIsCollectibleAndNotCached(t *testing.T) {
	base := time.Unix(100, 0)
	var weakFailed weakSnapshotStorageRefs
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		built, refs := newWeakTrackedSnapshot()
		weakFailed = refs
		return built, nil
	})
	cache.now = func() time.Time { return base }
	defer cache.Close()

	first, err := cache.publish(&snapshot{textPayload: []byte("first")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.publish(&snapshot{textPayload: []byte("second")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil {
		t.Fatal(err)
	}

	cache.now = func() time.Time { return base.Add(time.Hour) }
	generationBefore := cache.nextGeneration.Load()
	assertFailedPublicationOwnsAllSnapshotBacking(t, cache, &weakFailed)
	if got := cache.current.Load(); got != second {
		t.Fatal("failed third publication entered cache")
	}
	if got := cache.nextGeneration.Load(); got != generationBefore {
		t.Fatalf("failed publication advanced generation from %d to %d", generationBefore, got)
	}
	if got := cache.retiredGenerations; got != 1 {
		t.Fatalf("failed publication changed retired generations to %d, want 1", got)
	}
	forceTwoGCs()
	assertWeakSnapshotStorageCleared(t, weakFailed)

	releaseFirst()
	releaseSecond()
	if got := cache.retiredGenerations; got != 0 {
		t.Fatalf("retired generations = %d, want 0", got)
	}
}

func TestSnapshotCacheCompletedCallDoesNotRetainRejectedSnapshot(t *testing.T) {
	base := time.Unix(100, 0)
	started := make(chan struct{})
	releaseBuild := make(chan struct{})
	var rejected weakSnapshotStorageRefs
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		built, refs := newWeakTrackedSnapshot()
		rejected = refs
		close(started)
		<-releaseBuild
		return built, nil
	})
	cache.now = func() time.Time { return base }

	first, err := cache.publish(&snapshot{textPayload: []byte("first")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.publish(&snapshot{textPayload: []byte("second")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil {
		t.Fatal(err)
	}
	cache.now = func() time.Time { return base.Add(time.Hour) }

	getDone := make(chan struct{})
	go func() {
		got, err := cache.Get(context.Background(), cachePush)
		if got != nil || !errors.Is(err, ErrRetiredPayloadBusy) {
			t.Errorf("rejected Get = (%p, %v), want ErrRetiredPayloadBusy", got, err)
		}
		close(getDone)
	}()
	<-started
	cache.buildCoordinator.mu.Lock()
	call := cache.buildCoordinator.current
	cache.buildCoordinator.mu.Unlock()
	if call == nil {
		t.Fatal("missing active call for rejected publication")
	}
	close(releaseBuild)
	<-getDone

	forceTwoGCs()
	assertWeakSnapshotStorageCleared(t, rejected)
	runtime.KeepAlive(call)
	releaseFirst()
	releaseSecond()
	cache.Close()
}

func TestSnapshotCacheBlockedErrorHandlerDoesNotRetainRejectedSnapshot(t *testing.T) {
	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	dispatcher := newExporterErrorDispatcher(func(err error) {
		if !errors.Is(err, ErrRetiredPayloadBusy) {
			t.Errorf("dispatched error = %v, want ErrRetiredPayloadBusy", err)
		}
		close(callbackStarted)
		<-releaseCallback
	})

	base := time.Unix(100, 0)
	var weakFailed weakSnapshotStorageRefs
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		built, refs := newWeakTrackedSnapshot()
		weakFailed = refs
		return built, nil
	})
	cache.now = func() time.Time { return base }
	cache.onBuildError = dispatcher.Dispatch

	first, err := cache.publish(&snapshot{textPayload: []byte("first")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.publish(&snapshot{textPayload: []byte("second")})
	if err != nil {
		t.Fatal(err)
	}
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil {
		t.Fatal(err)
	}

	cache.now = func() time.Time { return base.Add(time.Hour) }
	func() {
		result, err := cache.Get(context.Background(), cachePush)
		if result != nil || !errors.Is(err, ErrRetiredPayloadBusy) {
			t.Fatalf("third publication = (%p, %v), want ErrRetiredPayloadBusy", result, err)
		}
	}()
	<-callbackStarted
	forceTwoGCs()
	assertWeakSnapshotStorageCleared(t, weakFailed)

	close(releaseCallback)
	releaseFirst()
	releaseSecond()
	cache.Close()
	dispatcher.Stop()
}

func TestSnapshotCacheHasNoRetiredHistoryContainer(t *testing.T) {
	for _, typeOfState := range []reflect.Type{
		reflect.TypeFor[snapshotCache](),
		reflect.TypeFor[snapshotBuildCoordinator](),
		reflect.TypeFor[snapshotBuildCall](),
	} {
		for i := range typeOfState.NumField() {
			field := typeOfState.Field(i)
			if field.Type.Kind() == reflect.Map || field.Type.Kind() == reflect.Slice {
				t.Fatalf("%s field %q is an unbounded history-capable %s", typeOfState, field.Name, field.Type.Kind())
			}
		}
	}
	typeOfCoordinator := reflect.TypeFor[snapshotBuildCoordinator]()
	current, ok := typeOfCoordinator.FieldByName("current")
	if !ok || current.Type != reflect.TypeFor[*snapshotBuildCall]() {
		t.Fatalf("build coordinator current field = (%v, %t), want one *snapshotBuildCall", current.Type, ok)
	}
	cache := newSnapshotCache(time.Hour, nil)
	if cache.retiredGenerations != 0 {
		t.Fatalf("new cache retired generations = %d, want 0", cache.retiredGenerations)
	}
	cache.Close()
}

func TestSnapshotCacheReportsBuildErrorAndClearsHookOnClose(t *testing.T) {
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		return nil, errors.New("shared failure")
	})
	var reports atomic.Int64
	cache.onBuildError = func(error) { reports.Add(1) }

	if _, err := cache.Get(context.Background(), cachePull); err == nil {
		t.Fatal("build unexpectedly succeeded")
	}
	if got := reports.Load(); got != 1 {
		t.Fatalf("onBuildError calls = %d, want one", got)
	}
	cache.Close()
	if cache.onBuildError != nil {
		t.Fatal("Close retained onBuildError owner closure")
	}
}

func TestNewManagerAllocatesSnapshotCacheOnlyWhenExporterEnabled(t *testing.T) {
	disabled, err := NewManager(Config{ServiceName: "svc", InstanceIP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	disabledImpl := disabled.(*managerImpl)
	if disabledImpl.snapshotCache != nil {
		t.Fatal("default-off manager allocated snapshot cache")
	}
	disabled.Stop()

	enabled, err := NewManager(Config{
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress: "127.0.0.1:0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	enabledImpl := enabled.(*managerImpl)
	if enabledImpl.snapshotCache == nil {
		t.Fatal("enabled manager has nil snapshot cache")
	}
	if got := enabledImpl.snapshotCache.ttl; got != time.Second {
		t.Fatalf("cache TTL = %s, want normalized 1s", got)
	}
	if enabledImpl.snapshotCache.timer != nil || enabledImpl.snapshotCache.current.Load() != nil {
		t.Fatal("unused enabled cache eagerly allocated expiry state")
	}
	enabled.Stop()
}

func TestManagerStopWaitsForCacheBuildBeforeCollectorDetachment(t *testing.T) {
	collector := &snapshotCacheLifecycleCollector{
		buildStarted: make(chan struct{}),
		releaseBuild: make(chan struct{}),
		detached:     make(chan struct{}),
	}
	manager, err := NewManager(Config{
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress: "127.0.0.1:0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	manager.RegisterCollector(collector)
	impl := manager.(*managerImpl)

	getResult := make(chan error, 1)
	go func() {
		_, err := impl.snapshotCache.Get(context.Background(), cachePull)
		getResult <- err
	}()
	<-collector.buildStarted

	stopped := make(chan struct{})
	go func() {
		manager.Stop()
		close(stopped)
	}()
	<-impl.snapshotCache.ctx.Done()
	select {
	case <-collector.detached:
		t.Fatal("collector detached while cache build was active")
	default:
	}
	close(collector.releaseBuild)
	<-stopped
	if err := <-getResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("cache Get error = %v, want context.Canceled", err)
	}
	select {
	case <-collector.detached:
	default:
		t.Fatal("Stop returned without detaching collector")
	}
	if collector.detachedDuringBuild.Load() {
		t.Fatal("collector observed detachment during snapshot construction")
	}
	if impl.snapshotCache.current.Load() != nil {
		t.Fatal("manager Stop retained cache current")
	}
	manager.Stop()
}

func publishAndExpireWeakSnapshot(t *testing.T, cache *snapshotCache) weak.Pointer[snapshot] {
	t.Helper()
	built := &snapshot{textPayload: make([]byte, 1<<20)}
	weakSnapshot := weak.Make(built)
	entry, err := cache.publish(built)
	if err != nil {
		t.Fatal(err)
	}
	cache.expire(entry.generation)
	return weakSnapshot
}

type weakPayloadBacking struct {
	pointer weak.Pointer[byte]
}

func (b weakPayloadBacking) cleared() bool { return b.pointer.Value() == nil }

type weakSnapshotStorageRefs struct {
	snapshot  weak.Pointer[snapshot]
	canonical weak.Pointer[snapshotFamily]
	arena     weak.Pointer[byte]
	text      weakPayloadBacking
	gzip      weakPayloadBacking
}

type weakSnapshotPayloadRefs struct {
	weakSnapshotStorageRefs
	lease weak.Pointer[snapshotLease]
}

func (r weakSnapshotPayloadRefs) selected(gzip bool) weakPayloadBacking {
	if gzip {
		return r.gzip
	}
	return r.text
}

func (r weakSnapshotPayloadRefs) nonSelected(gzip bool) weakPayloadBacking {
	if gzip {
		return r.text
	}
	return r.gzip
}

type activeWeakPayloadLease struct {
	refs    weakSnapshotPayloadRefs
	payload []byte
	release func()
}

func publishAcquireAndRetireWeakPayload(t *testing.T, cache *snapshotCache, gzip, closeCache bool) activeWeakPayloadLease {
	t.Helper()
	built, storageRefs := newWeakTrackedSnapshot()
	entry, err := cache.publish(built)
	if err != nil {
		t.Fatal(err)
	}
	refs := weakSnapshotPayloadRefs{
		weakSnapshotStorageRefs: storageRefs,
		lease:                   weak.Make(entry.snapshotLease),
	}
	payload, release, err := cache.acquirePayload(entry, gzip)
	if err != nil {
		t.Fatal(err)
	}
	if closeCache {
		cache.Close()
	} else {
		cache.expire(entry.generation)
	}
	return activeWeakPayloadLease{refs: refs, payload: payload, release: release}
}

func publishAcquireAndReplaceWeakPayload(t *testing.T, cache *snapshotCache, gzip bool) (activeWeakPayloadLease, *cachedSnapshot) {
	t.Helper()
	built, storageRefs := newWeakTrackedSnapshot()
	entry, err := cache.publish(built)
	if err != nil {
		t.Fatal(err)
	}
	refs := weakSnapshotPayloadRefs{
		weakSnapshotStorageRefs: storageRefs,
		lease:                   weak.Make(entry.snapshotLease),
	}
	payload, release, err := cache.acquirePayload(entry, gzip)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := cache.publish(&snapshot{textPayload: []byte("replacement")})
	if err != nil {
		t.Fatal(err)
	}
	return activeWeakPayloadLease{refs: refs, payload: payload, release: release}, replacement
}

func newWeakTrackedSnapshot() (*snapshot, weakSnapshotStorageRefs) {
	families := make([]snapshotFamily, 16_384)
	families[0].Name = "independent-canonical-backing"
	arenaSource := make([]byte, 1<<20)
	arenaSource[0] = 'a'
	arena := string(arenaSource)
	textPayload := make([]byte, 1<<20)
	textPayload[0] = 't'
	gzipPayload := make([]byte, 1<<20)
	gzipPayload[0] = 'g'
	built := &snapshot{
		Families:    families,
		labelArena:  arena,
		textPayload: textPayload,
		gzipPayload: gzipPayload,
	}
	refs := weakSnapshotStorageRefs{
		snapshot:  weak.Make(built),
		canonical: weak.Make(unsafe.SliceData(families)),
		arena:     weak.Make(unsafe.StringData(arena)),
		text:      weakPayloadBacking{pointer: weak.Make(unsafe.SliceData(textPayload))},
		gzip:      weakPayloadBacking{pointer: weak.Make(unsafe.SliceData(gzipPayload))},
	}
	return built, refs
}

func assertLeaseRetainsOnlySelectedPayload(t *testing.T, lease activeWeakPayloadLease, gzip bool) {
	t.Helper()
	if lease.refs.snapshot.Value() != nil {
		t.Fatal("active response lease retained the retired snapshot")
	}
	if lease.refs.canonical.Value() != nil {
		t.Fatal("active response lease retained canonical family backing")
	}
	if lease.refs.arena.Value() != nil {
		t.Fatal("active response lease retained label arena backing")
	}
	if !lease.refs.nonSelected(gzip).cleared() {
		t.Fatal("active response lease retained non-selected payload backing")
	}
	if lease.refs.selected(gzip).cleared() {
		t.Fatal("caller-selected payload backing was collected while response still owns it")
	}
	want := byte('t')
	if gzip {
		want = 'g'
	}
	if len(lease.payload) == 0 {
		t.Fatal("selected payload became empty")
	}
	if lease.payload[0] != want {
		t.Fatalf("selected payload became invalid: first byte = %q, want %q", lease.payload[0], want)
	}
	runtime.KeepAlive(lease.payload)
	runtime.KeepAlive(lease.release)
	if lease.refs.lease.Value() == nil {
		t.Fatal("active release closure did not retain lease state")
	}
}

type snapshotCacheClosureMarker struct {
	data [1 << 20]byte
}

func newSnapshotCacheWithWeakClosureMarkers() (*snapshotCache, weak.Pointer[snapshotCacheClosureMarker], weak.Pointer[snapshotCacheClosureMarker], weak.Pointer[snapshotCacheClosureMarker]) {
	buildMarker := &snapshotCacheClosureMarker{}
	requestMarker := &snapshotCacheClosureMarker{}
	nowMarker := &snapshotCacheClosureMarker{}
	weakBuild := weak.Make(buildMarker)
	weakRequest := weak.Make(requestMarker)
	weakNow := weak.Make(nowMarker)
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		runtime.KeepAlive(buildMarker)
		return &snapshot{}, nil
	})
	cache.onRequest = func(cacheConsumer, cacheResult) {
		runtime.KeepAlive(requestMarker)
	}
	cache.now = func() time.Time {
		runtime.KeepAlive(nowMarker)
		return time.Now()
	}
	return cache, weakBuild, weakRequest, weakNow
}

func publishWeakSnapshotWithArena(t *testing.T, cache *snapshotCache) (weak.Pointer[snapshot], weak.Pointer[byte], weak.Pointer[byte]) {
	t.Helper()
	payload := make([]byte, 1<<20)
	arenaSource := make([]byte, 1<<20)
	arena := string(arenaSource)
	built := &snapshot{textPayload: payload, labelArena: arena}
	weakSnapshot := weak.Make(built)
	weakPayload := weak.Make(unsafe.SliceData(payload))
	weakArena := weak.Make(unsafe.StringData(arena))
	if _, err := cache.publish(built); err != nil {
		t.Fatal(err)
	}
	return weakSnapshot, weakPayload, weakArena
}

func assertFailedPublicationOwnsAllSnapshotBacking(t *testing.T, cache *snapshotCache, refs *weakSnapshotStorageRefs) {
	t.Helper()
	got, err := cache.Get(context.Background(), cachePush)
	if got != nil {
		t.Fatalf("Get returned failed publication %p", got)
	}
	var publishErr *snapshotPublishError
	if !errors.As(err, &publishErr) || !errors.Is(err, ErrRetiredPayloadBusy) {
		t.Fatalf("Get error = %v, want snapshotPublishError wrapping ErrRetiredPayloadBusy", err)
	}
	if publishErr.snapshot == nil {
		t.Fatal("snapshotPublishError did not retain built snapshot for caller fallback")
	}
	forceTwoGCs()
	assertWeakSnapshotStorageAlive(t, *refs)
	runtime.KeepAlive(err)
	runtime.KeepAlive(publishErr)
}

func assertWeakSnapshotStorageAlive(t *testing.T, refs weakSnapshotStorageRefs) {
	t.Helper()
	if refs.snapshot.Value() == nil {
		t.Fatal("snapshot object was collected while snapshotPublishError was held")
	}
	if refs.canonical.Value() == nil {
		t.Fatal("canonical family backing was collected while snapshotPublishError was held")
	}
	if refs.arena.Value() == nil {
		t.Fatal("label arena was collected while snapshotPublishError was held")
	}
	if refs.text.cleared() {
		t.Fatal("text payload was collected while snapshotPublishError was held")
	}
	if refs.gzip.cleared() {
		t.Fatal("gzip payload was collected while snapshotPublishError was held")
	}
}

func assertWeakSnapshotStorageCleared(t *testing.T, refs weakSnapshotStorageRefs) {
	t.Helper()
	if refs.snapshot.Value() != nil {
		t.Fatal("failed-publication snapshot object remains reachable after error was dropped")
	}
	if refs.canonical.Value() != nil {
		t.Fatal("failed-publication canonical family backing remains reachable after error was dropped")
	}
	if refs.arena.Value() != nil {
		t.Fatal("failed-publication label arena remains reachable after error was dropped")
	}
	if !refs.text.cleared() {
		t.Fatal("failed-publication text payload remains reachable after error was dropped")
	}
	if !refs.gzip.cleared() {
		t.Fatal("failed-publication gzip payload remains reachable after error was dropped")
	}
}

func forceTwoGCs() {
	runtime.GC()
	runtime.GC()
}

func waitForSnapshotBuildWaiters(t *testing.T, cache *snapshotCache, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cache.buildCoordinator.mu.Lock()
		call := cache.buildCoordinator.current
		got := 0
		if call != nil {
			got = call.waiters
		}
		cache.buildCoordinator.mu.Unlock()
		if got == want {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("shared build waiter count did not reach %d", want)
}

func waitForBuildGateReader(t *testing.T, cache *snapshotCache) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if cache.buildGate.TryLock() {
			cache.buildGate.Unlock()
			runtime.Gosched()
			continue
		}
		return
	}
	t.Fatal("Get did not acquire build gate read lock")
}

func waitForBuildGateWriter(t *testing.T, cache *snapshotCache) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if cache.buildGate.TryRLock() {
			cache.buildGate.RUnlock()
			runtime.Gosched()
			continue
		}
		return
	}
	t.Fatal("Close did not wait for build gate write lock")
}

type snapshotCacheLifecycleCollector struct {
	buildStarted        chan struct{}
	releaseBuild        chan struct{}
	detached            chan struct{}
	buildOnce           sync.Once
	detachOnce          sync.Once
	detachedFlag        atomic.Bool
	detachedDuringBuild atomic.Bool
}

func (*snapshotCacheLifecycleCollector) Name() string      { return "cache-lifecycle" }
func (*snapshotCacheLifecycleCollector) Collect() []Metric { return nil }

func (c *snapshotCacheLifecycleCollector) CollectTo(SnapshotAppender) error {
	c.buildOnce.Do(func() { close(c.buildStarted) })
	<-c.releaseBuild
	if c.detachedFlag.Load() {
		c.detachedDuringBuild.Store(true)
	}
	return nil
}

func (*snapshotCacheLifecycleCollector) registerManager(*collectorRegistrationToken, *seriesLimiter) (bool, error) {
	return false, nil
}

func (c *snapshotCacheLifecycleCollector) unregisterManager(*collectorRegistrationToken) {
	c.detachedFlag.Store(true)
	c.detachOnce.Do(func() { close(c.detached) })
}
