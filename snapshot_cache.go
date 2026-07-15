package monitor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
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

type snapshotCache struct {
	ttl                time.Duration
	build              func(context.Context) (*snapshot, error)
	group              singleflight.Group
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

	result := c.group.DoChan("snapshot", func() (any, error) {
		c.buildGate.RLock()
		if c.closed {
			c.buildGate.RUnlock()
			return nil, context.Canceled
		}
		if current := c.current.Load(); current != nil && c.now().Before(current.expiresAt) {
			c.buildGate.RUnlock()
			return current, nil
		}
		c.builds.Add(1)
		onBuildError := c.onBuildError
		onBuildResult := c.onBuildResult
		c.buildGate.RUnlock()
		defer c.builds.Done()

		started := time.Now()
		built, err := c.build(c.ctx)
		if err != nil {
			if onBuildResult != nil {
				onBuildResult(built, err, time.Since(started))
			}
			if onBuildError != nil {
				onBuildError(err)
			}
			return nil, err
		}
		published, err := c.publish(built)
		if errors.Is(err, ErrRetiredPayloadBusy) {
			publishErr := &snapshotPublishError{snapshot: built, cause: err}
			if onBuildResult != nil {
				onBuildResult(built, publishErr, time.Since(started))
			}
			if onBuildError != nil {
				// Never hand the rejected snapshot to an asynchronous reporter.
				onBuildError(publishErr.cause)
			}
			return nil, publishErr
		}
		if onBuildResult != nil {
			onBuildResult(built, err, time.Since(started))
		}
		if err != nil {
			if onBuildError != nil {
				onBuildError(err)
			}
		}
		return published, err
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-result:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(*cachedSnapshot), nil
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
