package monitor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrRetiredPayloadBusy  = errors.New("retired exporter payload is still in use")
	errSnapshotUnavailable = errors.New("cached snapshot is no longer available")
)

type snapshotPublishError struct {
	snapshot *snapshot
	cause    error
}

func (e *snapshotPublishError) Error() string { return e.cause.Error() }
func (e *snapshotPublishError) Unwrap() error { return e.cause }

type cacheConsumer uint8

const (
	cachePush cacheConsumer = iota
	cachePull
	cacheConsumerCount
)

type cacheResult uint8

const (
	cacheHit cacheResult = iota
	cacheMiss
	cacheResultCount
)

type cachedSnapshot struct {
	*snapshot
	*snapshotLease
	generation uint64
	expiresAt  time.Time
}

type snapshotLease struct {
	activePayloads  atomic.Int32
	activeSnapshots atomic.Int32
	retired         bool // guarded by the owning snapshotCache.mu
}

type snapshotBuildCall struct {
	ctx       context.Context
	cancel    context.CancelCauseFunc
	done      chan struct{}
	result    *cachedSnapshot
	err       error
	waiters   int
	accepting bool
	completed bool
}

type snapshotBuildCoordinator struct {
	mu      sync.Mutex
	current *snapshotBuildCall
}

type snapshotCache struct {
	ttl                time.Duration
	build              func(context.Context) (*snapshot, error)
	buildCoordinator   snapshotBuildCoordinator
	current            atomic.Pointer[cachedSnapshot]
	mu                 sync.Mutex
	retiredGenerations int         // guarded by mu
	timer              *time.Timer // guarded by mu
	nextGeneration     atomic.Uint64
	ctx                context.Context
	cancel             context.CancelFunc
	now                func() time.Time
	onRequest          func(cacheConsumer, cacheResult)
	onBuildError       func(error)
	onBuildResult      func(*snapshot, error, time.Duration)
	buildGate          sync.RWMutex
	builds             sync.WaitGroup
	closed             bool // guarded by buildGate
}

func newSnapshotCache(ttl time.Duration, build func(context.Context) (*snapshot, error)) *snapshotCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &snapshotCache{
		ttl:    ttl,
		build:  build,
		ctx:    ctx,
		cancel: cancel,
		now:    time.Now,
	}
}

func (c *snapshotCache) Get(ctx context.Context, consumer cacheConsumer) (*cachedSnapshot, error) {
	c.buildGate.RLock()
	closed := c.closed
	current := c.current.Load()
	fresh := !closed && current != nil && c.now().Before(current.expiresAt)
	onRequest := c.onRequest
	c.buildGate.RUnlock()
	if fresh {
		if onRequest != nil {
			onRequest(consumer, cacheHit)
		}
		return current, nil
	}
	if onRequest != nil {
		onRequest(consumer, cacheMiss)
	}
	if closed {
		return nil, context.Canceled
	}
	if consumer == cachePull {
		fresh, err := c.preflightPullPublication()
		if err != nil {
			return nil, err
		}
		if fresh != nil {
			return fresh, nil
		}
	}

	for {
		call, waiter, start, err := c.joinBuild()
		if err != nil {
			return nil, err
		}
		if start {
			go c.runBuild(call)
		}
		result, err, retry := c.awaitBuild(ctx, call, waiter)
		if !retry {
			return result, err
		}
	}
}

func (c *snapshotCache) joinBuild() (*snapshotBuildCall, bool, bool, error) {
	c.buildGate.RLock()
	defer c.buildGate.RUnlock()
	if c.closed {
		return nil, false, false, context.Canceled
	}

	coordinator := &c.buildCoordinator
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if call := coordinator.current; call != nil {
		if !call.accepting {
			return call, false, false, nil
		}
		call.waiters++
		return call, true, false, nil
	}

	ctx, cancel := context.WithCancelCause(c.ctx)
	call := &snapshotBuildCall{
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
		waiters:   1,
		accepting: true,
	}
	coordinator.current = call
	c.builds.Add(1)
	return call, true, true, nil
}

func (c *snapshotCache) awaitBuild(ctx context.Context, call *snapshotBuildCall, waiter bool) (*cachedSnapshot, error, bool) {
	if !waiter {
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx), false
		case <-call.done:
			if cause := context.Cause(ctx); cause != nil {
				return nil, cause, false
			}
			return nil, nil, true
		}
	}

	select {
	case <-ctx.Done():
		c.leaveBuild(call, context.Cause(ctx))
		return nil, context.Cause(ctx), false
	case <-call.done:
		result, err := c.leaveBuild(call, nil)
		return result, err, false
	}
}

func (c *snapshotCache) leaveBuild(call *snapshotBuildCall, cause error) (*cachedSnapshot, error) {
	coordinator := &c.buildCoordinator
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	result, err := call.result, call.err
	call.waiters--
	if call.waiters == 0 && !call.completed && call.accepting {
		call.accepting = false
		call.cancel(cause)
	}
	if call.waiters == 0 && call.completed {
		call.result = nil
		call.err = nil
	}
	return result, err
}

func (c *snapshotCache) runBuild(call *snapshotBuildCall) {
	defer c.builds.Done()

	c.buildGate.RLock()
	if c.closed {
		c.buildGate.RUnlock()
		c.finishBuild(call, nil, context.Canceled)
		return
	}
	if current := c.current.Load(); current != nil && c.now().Before(current.expiresAt) {
		c.buildGate.RUnlock()
		c.finishBuild(call, current, nil)
		return
	}
	build := c.build
	onBuildError := c.onBuildError
	onBuildResult := c.onBuildResult
	c.buildGate.RUnlock()

	started := time.Now()
	built, err := build(call.ctx)
	var published *cachedSnapshot
	if err == nil {
		published, err = c.publishBuild(call, built)
	}
	if errors.Is(err, ErrRetiredPayloadBusy) {
		err = &snapshotPublishError{snapshot: built, cause: err}
	}
	if onBuildResult != nil {
		onBuildResult(built, err, time.Since(started))
	}
	if err != nil && onBuildError != nil && c.shouldReportBuildError(call) {
		var publishErr *snapshotPublishError
		if errors.As(err, &publishErr) {
			// Never hand the rejected snapshot to an asynchronous reporter.
			onBuildError(publishErr.cause)
		} else {
			onBuildError(err)
		}
	}
	if publishErr, ok := err.(*snapshotPublishError); ok {
		c.finishBuild(call, nil, publishErr)
		return
	}
	c.finishBuild(call, published, err)
}

func (c *snapshotCache) publishBuild(call *snapshotBuildCall, built *snapshot) (*cachedSnapshot, error) {
	c.buildGate.RLock()
	defer c.buildGate.RUnlock()
	if c.closed {
		return nil, context.Canceled
	}

	coordinator := &c.buildCoordinator
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if !call.accepting {
		return nil, context.Cause(call.ctx)
	}
	if cause := context.Cause(call.ctx); cause != nil {
		return nil, cause
	}
	return c.publishOpen(built)
}

func (c *snapshotCache) shouldReportBuildError(call *snapshotBuildCall) bool {
	coordinator := &c.buildCoordinator
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	return call.accepting
}

func (c *snapshotCache) finishBuild(call *snapshotBuildCall, result *cachedSnapshot, err error) {
	coordinator := &c.buildCoordinator
	coordinator.mu.Lock()
	cancel := call.accepting
	call.result = result
	call.err = err
	call.completed = true
	close(call.done)
	if call.waiters == 0 {
		call.result = nil
		call.err = nil
	}
	if coordinator.current == call {
		coordinator.current = nil
	}
	coordinator.mu.Unlock()
	if cancel {
		call.cancel(context.Canceled)
	}
}

func (c *snapshotCache) preflightPullPublication() (*cachedSnapshot, error) {
	c.buildGate.RLock()
	defer c.buildGate.RUnlock()
	if c.closed {
		return nil, context.Canceled
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if current := c.current.Load(); current != nil && c.now().Before(current.expiresAt) {
		return current, nil
	}
	if c.publicationBusyLocked() {
		return nil, ErrRetiredPayloadBusy
	}
	return nil, nil
}

func (c *snapshotCache) publish(built *snapshot) (*cachedSnapshot, error) {
	c.buildGate.RLock()
	defer c.buildGate.RUnlock()
	if c.closed {
		return nil, context.Canceled
	}
	return c.publishOpen(built)
}

func (c *snapshotCache) publishOpen(built *snapshot) (*cachedSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.current.Load()
	if c.publicationBusyLocked() {
		return nil, ErrRetiredPayloadBusy
	}

	entry := &cachedSnapshot{
		snapshot:      built,
		snapshotLease: &snapshotLease{},
		generation:    c.nextGeneration.Add(1),
		expiresAt:     c.now().Add(c.ttl),
	}
	if current != nil {
		c.retireLocked(current.snapshotLease)
	}
	c.current.Store(entry)
	if c.timer != nil {
		c.timer.Stop()
	}
	generation := entry.generation
	c.timer = time.AfterFunc(c.ttl, func() {
		c.expire(generation)
	})
	return entry, nil
}

func (c *snapshotCache) publicationBusyLocked() bool {
	retained := c.retiredGenerations
	if current := c.current.Load(); current != nil && current.snapshotLease.active() {
		retained++
	}
	return retained+1 > 2
}

func (c *snapshotCache) expire(generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.current.Load()
	if current == nil || current.generation != generation {
		return
	}
	if !c.current.CompareAndSwap(current, nil) {
		return
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.retireLocked(current.snapshotLease)
}

func (c *snapshotCache) retireLocked(lease *snapshotLease) {
	if !lease.active() || lease.retired {
		return
	}
	lease.retired = true
	c.retiredGenerations++
}

func (l *snapshotLease) active() bool {
	return l.activePayloads.Load() > 0 || l.activeSnapshots.Load() > 0
}

func (c *snapshotCache) AcquireSnapshot(ctx context.Context, consumer cacheConsumer) (*cachedSnapshot, func(), error) {
	var lastErr error
	for range 2 {
		entry, err := c.Get(ctx, consumer)
		if err != nil {
			return nil, nil, err
		}
		release, err := c.acquireSnapshot(entry)
		if err == nil {
			return entry, release, nil
		}
		lastErr = err
	}
	return nil, nil, lastErr
}

func (c *snapshotCache) acquireSnapshot(entry *cachedSnapshot) (func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry == nil || c.current.Load() != entry || !c.now().Before(entry.expiresAt) {
		return nil, errSnapshotUnavailable
	}
	lease := entry.snapshotLease
	lease.activeSnapshots.Add(1)
	return c.releaseLease(lease, &lease.activeSnapshots), nil
}

func (c *snapshotCache) AcquirePayload(ctx context.Context, gzip bool) ([]byte, func(), error) {
	var lastErr error
	for range 2 {
		entry, err := c.Get(ctx, cachePull)
		if err != nil {
			return nil, nil, err
		}
		payload, release, err := c.acquirePayload(entry, gzip)
		if err == nil {
			return payload, release, nil
		}
		lastErr = err
	}
	return nil, nil, lastErr
}

func (c *snapshotCache) acquirePayload(entry *cachedSnapshot, gzip bool) ([]byte, func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry == nil || c.current.Load() != entry || !c.now().Before(entry.expiresAt) {
		return nil, nil, errSnapshotUnavailable
	}
	lease := entry.snapshotLease
	lease.activePayloads.Add(1)
	payload := entry.textPayload
	if gzip {
		payload = entry.gzipPayload
	}
	release := c.releaseLease(lease, &lease.activePayloads)
	return payload, release, nil
}

func (c *snapshotCache) releaseLease(lease *snapshotLease, active *atomic.Int32) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			active.Add(-1)
			if lease.active() {
				return
			}
			c.mu.Lock()
			if !lease.active() && lease.retired {
				lease.retired = false
				c.retiredGenerations--
			}
			c.mu.Unlock()
		})
	}
}

func (c *snapshotCache) Close() {
	c.buildGate.Lock()
	if !c.closed {
		c.closed = true
		c.cancel()
	}
	c.buildGate.Unlock()

	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if current := c.current.Load(); current != nil && c.current.CompareAndSwap(current, nil) {
		c.retireLocked(current.snapshotLease)
	}
	c.mu.Unlock()
	c.builds.Wait()

	c.buildGate.Lock()
	c.build = nil
	c.onRequest = nil
	c.onBuildError = nil
	c.onBuildResult = nil
	c.now = time.Now
	c.buildGate.Unlock()
}
