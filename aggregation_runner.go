package monitor

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type aggregationBuildResult struct {
	Snapshot         *snapshot
	Partial          bool
	SucceededSources int64
	FailedSources    int64
}

type aggregationRunner struct {
	config normalizedAggregationConfig
	now    func() time.Time
	ops    aggregationRunnerOps
}

type aggregationRunnerOps struct {
	beforeSeal            func()
	afterSeal             func()
	afterEmitEnter        func()
	afterEmitWinner       func()
	beforeConcurrentFatal func()
}

type aggregationRunError struct {
	err error
}

type aggregationRunFatal struct {
	value atomic.Pointer[aggregationRunError]
}

func (f *aggregationRunFatal) load() error {
	if failed := f.value.Load(); failed != nil {
		return failed.err
	}
	return nil
}

func (f *aggregationRunFatal) set(err error) error {
	if err == nil {
		return nil
	}
	if f.value.CompareAndSwap(nil, &aggregationRunError{err: err}) {
		return err
	}
	if failed := f.value.Load(); failed != nil {
		return failed.err
	}
	return err
}

func (f *aggregationRunFatal) clear() {
	f.value.Store(nil)
}

type aggregationGenerationLifecycle struct {
	mu     sync.Mutex
	sealed bool
	fatal  aggregationRunFatal
}

func (g *aggregationGenerationLifecycle) rejectLate(providerName string) error {
	contractErr := fmt.Errorf("%w: provider %q emitted after GatherSnapshots returned", ErrAggregationProviderContract, providerName)
	g.mu.Lock()
	defer g.mu.Unlock()
	// Seal is the publication linearization point. A callback after it reports
	// contract misuse without mutating fatal state or any generation payload.
	if g.sealed {
		return contractErr
	}
	return g.fatal.set(contractErr)
}

func (g *aggregationGenerationLifecycle) seal() error {
	return g.close(nil)
}

func (g *aggregationGenerationLifecycle) abort(primary error) error {
	return g.close(primary)
}

func (g *aggregationGenerationLifecycle) close(primary error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sealed = true
	fatalErr := g.fatal.load()
	// All created invocations are deactivated before close, so active emitters
	// cannot race this clear; late emitters are serialized by g.mu.
	g.fatal.clear()
	if fatalErr != nil {
		return fatalErr
	}
	return primary
}

type aggregationProviderInvocation struct {
	name                  string
	merger                *aggregationGenerationMerger
	result                *aggregationBuildResult
	generation            *aggregationGenerationLifecycle
	afterEnter            func()
	afterWinner           func()
	beforeConcurrentFatal func()

	emitting atomic.Bool
	mu       sync.Mutex
	done     *sync.Cond
	active   bool
	inFlight int
}

func newAggregationProviderInvocation(name string, merger *aggregationGenerationMerger, result *aggregationBuildResult, generation *aggregationGenerationLifecycle, afterEnter, afterWinner, beforeConcurrentFatal func()) *aggregationProviderInvocation {
	invocation := &aggregationProviderInvocation{
		name:                  name,
		merger:                merger,
		result:                result,
		generation:            generation,
		afterEnter:            afterEnter,
		afterWinner:           afterWinner,
		beforeConcurrentFatal: beforeConcurrentFatal,
		active:                true,
	}
	invocation.done = sync.NewCond(&invocation.mu)
	return invocation
}

func (i *aggregationProviderInvocation) emit(emitted SourceSnapshotResult) error {
	i.mu.Lock()
	if !i.active {
		i.mu.Unlock()
		return i.generation.rejectLate(i.name)
	}
	i.inFlight++
	i.mu.Unlock()
	defer i.finishEmit()
	if i.afterEnter != nil {
		i.afterEnter()
	}

	if !i.emitting.CompareAndSwap(false, true) {
		if i.beforeConcurrentFatal != nil {
			i.beforeConcurrentFatal()
		}
		return i.generation.fatal.set(fmt.Errorf("%w: provider %q called emit concurrently", ErrAggregationProviderContract, i.name))
	}
	defer i.emitting.Store(false)
	if i.afterWinner != nil {
		i.afterWinner()
	}

	if err := i.generation.fatal.load(); err != nil {
		return err
	}
	if (emitted.Snapshot == nil) == (emitted.Err == nil) {
		return i.generation.fatal.set(fmt.Errorf("%w: source %q must contain exactly one of snapshot or error", ErrAggregationSourceResult, emitted.Source.SourceID))
	}
	if emitted.Err != nil {
		if err := i.merger.recordScopedSource(i.name, emitted.Source.SourceID); err != nil {
			return i.generation.fatal.set(err)
		}
		i.result.FailedSources++
		return nil
	}
	if err := i.merger.mergeScoped(i.name, emitted); err != nil {
		return i.generation.fatal.set(err)
	}
	i.result.SucceededSources++
	return nil
}

func (i *aggregationProviderInvocation) finishEmit() {
	i.mu.Lock()
	i.inFlight--
	i.done.Broadcast()
	i.mu.Unlock()
}

func (i *aggregationProviderInvocation) deactivate() {
	i.mu.Lock()
	i.active = false
	for i.inFlight > 0 {
		i.done.Wait()
	}
	i.merger = nil
	i.result = nil
	i.mu.Unlock()
}

// AggregationConfig configures snapshot providers and bounded generation work.
type AggregationConfig struct {
	Providers        []SnapshotProvider
	SnapshotCacheTTL time.Duration
	GatherTimeout    time.Duration
	Limits           AggregationLimits
}

// DefaultAggregationConfig returns finite defaults for aggregation work.
func DefaultAggregationConfig() AggregationConfig {
	return AggregationConfig{
		SnapshotCacheTTL: time.Second,
		GatherTimeout:    10 * time.Second,
		Limits:           DefaultAggregationLimits(),
	}
}

type normalizedAggregationProvider struct {
	name     string
	provider SnapshotProvider
}

type normalizedAggregationConfig struct {
	providers        []normalizedAggregationProvider
	snapshotCacheTTL time.Duration
	gatherTimeout    time.Duration
	limits           AggregationLimits
}

func (c normalizedAggregationConfig) ownedPublicConfig() AggregationConfig {
	providers := make([]SnapshotProvider, len(c.providers))
	for index, configured := range c.providers {
		providers[index] = configured.provider
	}
	return AggregationConfig{
		Providers:        providers,
		SnapshotCacheTTL: c.snapshotCacheTTL,
		GatherTimeout:    c.gatherTimeout,
		Limits:           c.limits,
	}
}

func normalizeAggregationConfig(config AggregationConfig) (normalizedAggregationConfig, error) {
	if config.SnapshotCacheTTL < 0 {
		return normalizedAggregationConfig{}, fmt.Errorf("%w: snapshot cache TTL is negative", ErrAggregationInvalidConfig)
	}
	if config.GatherTimeout < 0 {
		return normalizedAggregationConfig{}, fmt.Errorf("%w: gather timeout is negative", ErrAggregationInvalidConfig)
	}

	limits, err := normalizeAggregationLimits(config.Limits)
	if err != nil {
		return normalizedAggregationConfig{}, err
	}
	if int64(len(config.Providers)) > limits.MaxSources {
		return normalizedAggregationConfig{}, fmt.Errorf("%w: providers exceed %d", ErrAggregationInvalidConfig, limits.MaxSources)
	}

	defaults := DefaultAggregationConfig()
	normalized := normalizedAggregationConfig{
		providers:        make([]normalizedAggregationProvider, len(config.Providers)),
		snapshotCacheTTL: config.SnapshotCacheTTL,
		gatherTimeout:    config.GatherTimeout,
		limits:           limits,
	}
	if normalized.snapshotCacheTTL == 0 {
		normalized.snapshotCacheTTL = defaults.SnapshotCacheTTL
	}
	if normalized.gatherTimeout == 0 {
		normalized.gatherTimeout = defaults.GatherTimeout
	}

	names := make(map[string]struct{}, len(config.Providers))
	for index, provider := range config.Providers {
		if isNilSnapshotProvider(provider) {
			return normalizedAggregationConfig{}, fmt.Errorf("%w: provider %d is nil", ErrAggregationInvalidConfig, index)
		}
		name := provider.Name()
		if name == "" {
			return normalizedAggregationConfig{}, fmt.Errorf("%w: provider %d name is empty", ErrAggregationInvalidConfig, index)
		}
		if !utf8.ValidString(name) {
			return normalizedAggregationConfig{}, fmt.Errorf("%w: provider %d name is not valid UTF-8", ErrAggregationInvalidConfig, index)
		}
		if int64(len(name)) > limits.MaxSourceIDBytes {
			return normalizedAggregationConfig{}, fmt.Errorf("%w: provider %d name exceeds %d bytes", ErrAggregationInvalidConfig, index, limits.MaxSourceIDBytes)
		}
		if _, exists := names[name]; exists {
			return normalizedAggregationConfig{}, fmt.Errorf("%w: duplicate provider name %q", ErrAggregationInvalidConfig, name)
		}
		ownedName := strings.Clone(name)
		names[ownedName] = struct{}{}
		normalized.providers[index] = normalizedAggregationProvider{name: ownedName, provider: provider}
	}
	return normalized, nil
}

func newAggregationRunner(config AggregationConfig) (*aggregationRunner, error) {
	normalized, err := normalizeAggregationConfig(config)
	if err != nil {
		return nil, err
	}
	return &aggregationRunner{config: normalized, now: time.Now}, nil
}

type aggregationLocalCollectFunc func(context.Context, SnapshotAppender, SnapshotAppender) error

type aggregationGenerationInitializer func(context.Context, time.Time) (*aggregationGenerationMerger, error)

func (r *aggregationRunner) run(ctx context.Context, local SourceSnapshotResult) (*aggregationBuildResult, error) {
	return r.runGeneration(ctx, func(_ context.Context, capturedAt time.Time) (*aggregationGenerationMerger, error) {
		return newAggregationGenerationMerger(capturedAt, local, r.config.limits)
	})
}

func (r *aggregationRunner) runWithLocalCollector(ctx context.Context, local SourceDescriptor, namespace, subsystem string, collect aggregationLocalCollectFunc) (*aggregationBuildResult, error) {
	if collect == nil {
		return nil, fmt.Errorf("%w: local collector is nil", ErrAggregationInvalidConfig)
	}
	return r.runGeneration(ctx, func(gatherCtx context.Context, capturedAt time.Time) (*aggregationGenerationMerger, error) {
		merger, sourceID, err := newAggregationDirectGenerationMerger(capturedAt, namespace, subsystem, local, r.config.limits)
		if err != nil {
			return nil, err
		}
		business := newAggregationDirectSourceAppender(merger, sourceID, true)
		internal := newAggregationDirectSourceAppender(merger, sourceID, false)
		if err := collect(gatherCtx, business, internal); err != nil {
			merger.abort()
			return nil, err
		}
		if cause := context.Cause(gatherCtx); cause != nil {
			merger.abort()
			return nil, cause
		}
		return merger, nil
	})
}

func (r *aggregationRunner) runGeneration(ctx context.Context, initialize aggregationGenerationInitializer) (*aggregationBuildResult, error) {
	if r == nil || r.now == nil {
		return nil, fmt.Errorf("%w: runner is not initialized", ErrAggregationInvalidConfig)
	}
	if ctx == nil {
		return nil, fmt.Errorf("%w: gather context is nil", ErrAggregationInvalidConfig)
	}

	gatherCtx, cancel := context.WithTimeout(ctx, r.config.gatherTimeout)
	defer cancel()

	merger, err := initialize(gatherCtx, r.now())
	if err != nil {
		return nil, err
	}
	defer merger.abort()

	result := &aggregationBuildResult{SucceededSources: 1}
	generation := &aggregationGenerationLifecycle{}

	for _, configured := range r.config.providers {
		if err := generation.fatal.load(); err != nil {
			return nil, generation.abort(nil)
		}
		if cause := context.Cause(gatherCtx); cause != nil {
			return nil, generation.abort(cause)
		}
		invocation := newAggregationProviderInvocation(configured.name, merger, result, generation, r.ops.afterEmitEnter, r.ops.afterEmitWinner, r.ops.beforeConcurrentFatal)
		providerErr := configured.provider.GatherSnapshots(gatherCtx, invocation.emit)
		invocation.deactivate()
		if err := generation.fatal.load(); err != nil {
			return nil, generation.abort(nil)
		}
		if cause := context.Cause(gatherCtx); cause != nil {
			return nil, generation.abort(cause)
		}
		if providerErr != nil {
			generation.fatal.set(fmt.Errorf("aggregation provider %q: %w", configured.name, providerErr))
			return nil, generation.abort(nil)
		}
	}

	if cause := context.Cause(gatherCtx); cause != nil {
		return nil, generation.abort(cause)
	}
	if r.ops.beforeSeal != nil {
		r.ops.beforeSeal()
	}
	if err := generation.seal(); err != nil {
		return nil, err
	}
	if r.ops.afterSeal != nil {
		r.ops.afterSeal()
	}
	built, err := merger.Finish()
	if err != nil {
		return nil, err
	}
	result.Snapshot = built
	result.Partial = result.FailedSources > 0
	return result, nil
}

func isNilSnapshotProvider(provider SnapshotProvider) bool {
	if provider == nil {
		return true
	}
	value := reflect.ValueOf(provider)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}
