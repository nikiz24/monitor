package monitor

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"

	dto "github.com/prometheus/client_model/go"
)

type aggregationRunnerTestProvider struct {
	name   string
	gather func(context.Context, SnapshotEmitFunc) error
}

func (p *aggregationRunnerTestProvider) Name() string { return p.name }

func (p *aggregationRunnerTestProvider) GatherSnapshots(ctx context.Context, emit SnapshotEmitFunc) error {
	if p.gather != nil {
		return p.gather(ctx, emit)
	}
	return nil
}

func TestAggregationConfigDefaultsAndZeroNormalization(t *testing.T) {
	want := AggregationConfig{
		SnapshotCacheTTL: time.Second,
		GatherTimeout:    10 * time.Second,
		Limits:           DefaultAggregationLimits(),
	}
	if got := DefaultAggregationConfig(); !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultAggregationConfig() = %+v, want %+v", got, want)
	}

	got, err := normalizeAggregationConfig(AggregationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if got.snapshotCacheTTL != want.SnapshotCacheTTL || got.gatherTimeout != want.GatherTimeout || !reflect.DeepEqual(got.limits, want.Limits) {
		t.Fatalf("normalized zero config = %+v, want defaults %+v", got, want)
	}
}

func TestAggregationConfigRejectsNegativeDurations(t *testing.T) {
	for _, test := range []struct {
		name   string
		config AggregationConfig
	}{
		{name: "snapshot cache TTL", config: AggregationConfig{SnapshotCacheTTL: -time.Nanosecond}},
		{name: "gather timeout", config: AggregationConfig{GatherTimeout: -time.Nanosecond}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := normalizeAggregationConfig(test.config); !errors.Is(err, ErrAggregationInvalidConfig) {
				t.Fatalf("normalizeAggregationConfig() error = %v, want ErrAggregationInvalidConfig", err)
			}
		})
	}
}

func TestAggregationConfigValidatesProviders(t *testing.T) {
	invalidUTF8 := string([]byte{0xff})
	typedNil := (*aggregationRunnerTestProvider)(nil)
	for _, test := range []struct {
		name      string
		providers []SnapshotProvider
		limits    AggregationLimits
	}{
		{name: "nil", providers: []SnapshotProvider{nil}},
		{name: "typed nil", providers: []SnapshotProvider{typedNil}},
		{name: "empty name", providers: []SnapshotProvider{&aggregationRunnerTestProvider{}}},
		{name: "invalid UTF-8 name", providers: []SnapshotProvider{&aggregationRunnerTestProvider{name: invalidUTF8}}},
		{name: "duplicate name", providers: []SnapshotProvider{
			&aggregationRunnerTestProvider{name: "worker"},
			&aggregationRunnerTestProvider{name: "worker"},
		}},
		{name: "name byte limit", providers: []SnapshotProvider{
			&aggregationRunnerTestProvider{name: "workers"},
		}, limits: AggregationLimits{MaxSourceIDBytes: int64(len("workers") - 1)}},
		{name: "provider count limit", providers: []SnapshotProvider{
			&aggregationRunnerTestProvider{name: "one"},
			&aggregationRunnerTestProvider{name: "two"},
		}, limits: AggregationLimits{MaxSources: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := normalizeAggregationConfig(AggregationConfig{Providers: test.providers, Limits: test.limits})
			if !errors.Is(err, ErrAggregationInvalidConfig) {
				t.Fatalf("normalizeAggregationConfig() error = %v, want ErrAggregationInvalidConfig", err)
			}
		})
	}
}

func TestAggregationConfigClonesProviderSliceAndNames(t *testing.T) {
	first := &aggregationRunnerTestProvider{name: "first"}
	second := &aggregationRunnerTestProvider{name: "second"}
	providers := []SnapshotProvider{first}

	got, err := normalizeAggregationConfig(AggregationConfig{Providers: providers})
	if err != nil {
		t.Fatal(err)
	}
	providers[0] = second
	first.name = "mutated"

	if len(got.providers) != 1 || got.providers[0].provider != first || got.providers[0].name != "first" {
		t.Fatalf("normalized providers changed with caller input: %+v", got.providers)
	}
}

func TestAggregationRunnerMergesAllSourcesWithOneGenerationTime(t *testing.T) {
	worker := aggregationTestRegistrySnapshot(t, "worker", "jobs", time.Unix(2, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 2, nil)
	})
	provider := &aggregationRunnerTestProvider{name: "workers"}
	provider.gather = func(_ context.Context, emit SnapshotEmitFunc) error {
		return emit(SourceSnapshotResult{Source: aggregationTestSource("worker-1"), Snapshot: worker})
	}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	generationTime := time.Unix(100, 123).UTC()
	runner.now = func() time.Time { return generationTime }

	result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Snapshot == nil {
		t.Fatal("runner returned no canonical snapshot")
	}
	if result.Partial || result.SucceededSources != 2 || result.FailedSources != 0 {
		t.Fatalf("build result = %+v, want 2 successes and no failures", result)
	}
	if result.Snapshot.CapturedAt != generationTime {
		t.Fatalf("CapturedAt = %v, want %v", result.Snapshot.CapturedAt, generationTime)
	}
	if got, want := aggregationFamilyNames(result.Snapshot), []string{"local_base_work", "worker_jobs_work"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("families = %v, want %v", got, want)
	}
}

func TestAggregationRunnerDirectLocalCollectorBuildsQualifiedSourceSnapshot(t *testing.T) {
	runner := aggregationTestRunner(t, AggregationConfig{})
	generationTime := time.Unix(100, 123).UTC()
	runner.now = func() time.Time { return generationTime }
	localSource := SourceDescriptor{
		SourceID:     "private-local",
		ServiceName:  "master",
		InstanceIP:   "192.0.2.1",
		CustomLabels: map[string]string{"environment": "test"},
	}

	result, err := runner.runWithLocalCollector(context.Background(), localSource, "local", "api",
		func(_ context.Context, business, internal SnapshotAppender) error {
			if err := internal.AppendScalar(internalMetricSnapshotSeries, Gauge, 7, nil); err != nil {
				return err
			}
			if err := business.AppendScalar("work_total", Counter, 2, []SnapshotLabel{{Name: "route", Value: "/local"}}); err != nil {
				return err
			}
			return business.AppendHistogram("latency_seconds", testClassicHistogram(2, false), []SnapshotLabel{{Name: "route", Value: "/local"}})
		})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Snapshot == nil || result.SucceededSources != 1 || result.FailedSources != 0 || result.Partial {
		t.Fatalf("direct local result = %+v", result)
	}
	if result.Snapshot.CapturedAt != generationTime {
		t.Fatalf("CapturedAt = %v, want %v", result.Snapshot.CapturedAt, generationTime)
	}
	if got, want := aggregationFamilyNames(result.Snapshot), []string{
		"local_api_latency_seconds",
		"local_api_monitor_snapshot_series",
		"local_api_work_total",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("families = %v, want %v", got, want)
	}
	for _, family := range result.Snapshot.Families {
		if family.SampleCount != 1 {
			t.Fatalf("family %q sample count = %d", family.Name, family.SampleCount)
		}
		sample := result.Snapshot.Samples[family.SampleStart]
		labels := aggregationPublishedLabels(result.Snapshot, sample)
		wantSource := []SnapshotLabel{
			{Name: "_instance_", Value: "192.0.2.1"},
			{Name: "_target_", Value: "master"},
			{Name: "environment", Value: "test"},
			{Name: "instance", Value: "192.0.2.1"},
		}
		if family.Name != "local_api_monitor_snapshot_series" {
			wantSource = append(wantSource, SnapshotLabel{Name: "route", Value: "/local"})
		}
		if !reflect.DeepEqual(labels, wantSource) {
			t.Fatalf("family %q labels = %#v, want %#v", family.Name, labels, wantSource)
		}
	}
}

func TestAggregationRunnerDirectLocalHistogramLimitsUseNormalizedBuckets(t *testing.T) {
	runner := aggregationTestRunner(t, AggregationConfig{Limits: AggregationLimits{
		MaxExpandedSeries:            4,
		MaxHistogramBucketsPerSeries: 1,
		MaxTotalHistogramBuckets:     1,
	}})
	result, err := runner.runWithLocalCollector(context.Background(), aggregationTestSource("local"), "local", "api",
		func(_ context.Context, business, _ SnapshotAppender) error {
			return business.AppendHistogram("latency_seconds", testClassicHistogram(1, true), nil)
		})
	if err != nil {
		t.Fatalf("normalized exact-boundary histogram rejected: %v", err)
	}
	if result == nil || result.Snapshot == nil {
		t.Fatal("direct local result has no canonical snapshot")
	}
	for _, family := range result.Snapshot.Families {
		if family.Name != "local_api_latency_seconds" {
			continue
		}
		histogram := result.Snapshot.Samples[family.SampleStart].Histogram
		if histogram == nil || len(histogram.Bucket) != 1 || histogram.Bucket[0].GetUpperBound() != 1 {
			t.Fatalf("canonical histogram = %#v, want one finite bucket", histogram)
		}
		return
	}
	t.Fatalf("canonical families = %v, want local_api_latency_seconds", aggregationFamilyNames(result.Snapshot))
}

func TestAggregationRunnerDirectLocalValidatedHistogramPreservesErrors(t *testing.T) {
	run := func(histogram *dto.Histogram, limits AggregationLimits) error {
		t.Helper()
		runner := aggregationTestRunner(t, AggregationConfig{Limits: limits})
		_, err := runner.runWithLocalCollector(context.Background(), aggregationTestSource("local"), "local", "api",
			func(_ context.Context, business, _ SnapshotAppender) error {
				return business.AppendHistogram("latency_seconds", histogram, nil)
			})
		return err
	}

	t.Run("finite buckets still enforce aggregation limit", func(t *testing.T) {
		err := run(testClassicHistogram(2, false), AggregationLimits{MaxHistogramBucketsPerSeries: 1})
		if !errors.Is(err, ErrAggregationLimit) {
			t.Fatalf("finite bucket limit error = %v, want ErrAggregationLimit", err)
		}
	})

	t.Run("malformed terminal infinity remains malformed", func(t *testing.T) {
		histogram := testClassicHistogram(1, true)
		invalidCount := uint64(1)
		histogram.Bucket[1].CumulativeCount = &invalidCount
		err := run(histogram, AggregationLimits{
			MaxExpandedSeries:            5,
			MaxHistogramBucketsPerSeries: 2,
			MaxTotalHistogramBuckets:     2,
		})
		if !errors.Is(err, ErrMalformedHistogram) {
			t.Fatalf("malformed terminal infinity error = %v, want ErrMalformedHistogram", err)
		}
	})
}

func TestAggregationRunnerRejectsFlatFamilyAliasTypeConflict(t *testing.T) {
	err := runAggregationFlatFamilyAlias(t,
		func(app SnapshotAppender) error { return app.AppendScalar("d", Counter, 1, nil) },
		func(app SnapshotAppender) error { return app.AppendScalar("d", Gauge, 2, nil) },
	)
	if !errors.Is(err, ErrMetricTypeConflict) {
		t.Fatalf("flat family alias type error = %v, want ErrMetricTypeConflict", err)
	}
}

func TestAggregationRunnerRejectsFlatFamilyAliasDuplicateSeries(t *testing.T) {
	err := runAggregationFlatFamilyAlias(t,
		func(app SnapshotAppender) error { return app.AppendScalar("d", Counter, 1, nil) },
		func(app SnapshotAppender) error { return app.AppendScalar("d", Counter, 2, nil) },
	)
	if !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("flat family alias duplicate error = %v, want ErrDuplicateSeries", err)
	}
}

func TestAggregationRunnerRejectsFlatHistogramDerivedFamilyAliases(t *testing.T) {
	for _, test := range []struct {
		name     string
		local    func(SnapshotAppender) error
		provider func(SnapshotAppender) error
	}{
		{
			name:     "histogram then explicit derived family",
			local:    func(app SnapshotAppender) error { return app.AppendHistogram("d", testClassicHistogram(1, false), nil) },
			provider: func(app SnapshotAppender) error { return app.AppendScalar("d_bucket", Gauge, 1, nil) },
		},
		{
			name:     "explicit derived family then histogram",
			local:    func(app SnapshotAppender) error { return app.AppendScalar("d_bucket", Gauge, 1, nil) },
			provider: func(app SnapshotAppender) error { return app.AppendHistogram("d", testClassicHistogram(1, false), nil) },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := runAggregationFlatFamilyAlias(t, test.local, test.provider)
			if !errors.Is(err, ErrMetricTypeConflict) {
				t.Fatalf("flat histogram alias error = %v, want ErrMetricTypeConflict", err)
			}
		})
	}
}

func runAggregationFlatFamilyAlias(t *testing.T, localCollect, providerCollect func(SnapshotAppender) error) error {
	t.Helper()
	providerSnapshot := aggregationTestRegistrySnapshot(t, "a_b", "c", time.Unix(2, 0), providerCollect)
	source := aggregationTestSource("same-source-labels")
	provider := &aggregationRunnerTestProvider{name: "aliases", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		return emit(SourceSnapshotResult{Source: source, Snapshot: providerSnapshot})
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	_, err := runner.runWithLocalCollector(context.Background(), source, "a", "b_c",
		func(_ context.Context, business, _ SnapshotAppender) error { return localCollect(business) })
	return err
}

func TestAggregationRunnerBuildsPartialGenerationForSourceFailures(t *testing.T) {
	worker := aggregationTestRegistrySnapshot(t, "worker", "jobs", time.Unix(2, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 2, nil)
	})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		if err := emit(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "failed"}, Err: errors.New("worker unavailable")}); err != nil {
			return err
		}
		return emit(SourceSnapshotResult{Source: aggregationTestSource("healthy"), Snapshot: worker})
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})

	result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Snapshot == nil || !result.Partial || result.SucceededSources != 2 || result.FailedSources != 1 {
		t.Fatalf("build result = %+v, want partial 2 successes/1 failure", result)
	}
	if got, want := aggregationFamilyNames(result.Snapshot), []string{"local_base_work", "worker_jobs_work"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("families = %v, want successful sources only %v", got, want)
	}
}

func TestAggregationRunnerProviderErrorFailsWholeGeneration(t *testing.T) {
	upstream := errors.New("provider discovery failed")
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(context.Context, SnapshotEmitFunc) error {
		return upstream
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})

	result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if result != nil || !errors.Is(err, upstream) {
		t.Fatalf("result/error = %#v/%v, want nil/provider error", result, err)
	}
}

func TestAggregationRunnerLocalFailureIsFatalAndSkipsProviders(t *testing.T) {
	called := false
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(context.Context, SnapshotEmitFunc) error {
		called = true
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	local := aggregationRunnerLocalSnapshot(t)
	local.Snapshot = nil
	local.Err = errors.New("local failed")

	result, err := runner.run(context.Background(), local)
	if result != nil || !errors.Is(err, ErrAggregationSourceResult) || called {
		t.Fatalf("result/error/called = %#v/%v/%v, want fatal local failure before providers", result, err, called)
	}
}

func TestAggregationRunnerLatchesSwallowedEmitContractErrors(t *testing.T) {
	value := aggregationTestRegistrySnapshot(t, "worker", "jobs", time.Unix(2, 0), func(SnapshotAppender) error { return nil })
	for _, test := range []struct {
		name   string
		result SourceSnapshotResult
	}{
		{name: "neither snapshot nor error", result: SourceSnapshotResult{Source: SourceDescriptor{SourceID: "worker"}}},
		{name: "both snapshot and error", result: SourceSnapshotResult{Source: aggregationTestSource("worker"), Snapshot: value, Err: errors.New("failed")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
				_ = emit(test.result)
				return nil
			}}
			runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})

			result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
			if result != nil || !errors.Is(err, ErrAggregationSourceResult) {
				t.Fatalf("result/error = %#v/%v, want nil/ErrAggregationSourceResult", result, err)
			}
		})
	}
}

func TestAggregationRunnerRejectsDuplicateSourceWithinProvider(t *testing.T) {
	empty := aggregationTestRegistrySnapshot(t, "worker", "empty", time.Unix(2, 0), func(SnapshotAppender) error { return nil })
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		if err := emit(SourceSnapshotResult{Source: aggregationTestSource("same"), Snapshot: empty}); err != nil {
			return err
		}
		_ = emit(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "same"}, Err: errors.New("late failure")})
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})

	result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if result != nil || !errors.Is(err, ErrAggregationSourceResult) {
		t.Fatalf("result/error = %#v/%v, want nil/duplicate source error", result, err)
	}
}

func TestAggregationRunnerAllowsSameSourceIDAcrossProviders(t *testing.T) {
	empty := aggregationTestRegistrySnapshot(t, "worker", "empty", time.Unix(2, 0), func(SnapshotAppender) error { return nil })
	provider := func(name, ip string) SnapshotProvider {
		return &aggregationRunnerTestProvider{name: name, gather: func(_ context.Context, emit SnapshotEmitFunc) error {
			source := aggregationTestSource("same")
			source.InstanceIP = ip
			return emit(SourceSnapshotResult{Source: source, Snapshot: empty})
		}}
	}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{
		provider("first", "192.0.2.11"),
		provider("second", "192.0.2.12"),
	}})

	result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	if result.SucceededSources != 3 || result.FailedSources != 0 || result.Partial {
		t.Fatalf("build result = %+v, want three successful independently scoped sources", result)
	}
}

func TestAggregationRunnerCallsProvidersSequentiallyInConfigOrder(t *testing.T) {
	var order []string
	provider := func(name string) SnapshotProvider {
		return &aggregationRunnerTestProvider{name: name, gather: func(_ context.Context, _ SnapshotEmitFunc) error {
			order = append(order, name)
			return nil
		}}
	}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider("first"), provider("second")}})

	if _, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"first", "second"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("provider order = %v, want %v", order, want)
	}
}

func TestAggregationRunnerRejectsLateEmitAndFailsActiveGeneration(t *testing.T) {
	var late SnapshotEmitFunc
	secondEntered := make(chan struct{})
	releaseSecond := make(chan struct{})
	first := &aggregationRunnerTestProvider{name: "first", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		late = emit
		return nil
	}}
	second := &aggregationRunnerTestProvider{name: "second", gather: func(context.Context, SnapshotEmitFunc) error {
		close(secondEntered)
		<-releaseSecond
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{first, second}})
	type runResult struct {
		result *aggregationBuildResult
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
		done <- runResult{result: result, err: err}
	}()
	<-secondEntered

	lateErr := late(SourceSnapshotResult{
		Source:   aggregationTestSource("late"),
		Snapshot: aggregationTestRegistrySnapshot(t, "late", "worker", time.Unix(2, 0), func(SnapshotAppender) error { return nil }),
	})
	if !errors.Is(lateErr, ErrAggregationProviderContract) {
		t.Fatalf("late emit error = %v, want ErrAggregationProviderContract", lateErr)
	}
	close(releaseSecond)
	got := <-done
	if got.result != nil || !errors.Is(got.err, ErrAggregationProviderContract) {
		t.Fatalf("result/error = %#v/%v, want fatal late emit", got.result, got.err)
	}
}

func TestAggregationRunnerLateEmitBeforeSealFailsGeneration(t *testing.T) {
	var late SnapshotEmitFunc
	beforeSeal := make(chan struct{})
	releaseSeal := make(chan struct{})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		late = emit
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	runner.ops.beforeSeal = func() {
		close(beforeSeal)
		<-releaseSeal
	}
	local := aggregationRunnerLocalSnapshot(t)
	type runResult struct {
		result *aggregationBuildResult
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		result, err := runner.run(context.Background(), local)
		done <- runResult{result: result, err: err}
	}()
	<-beforeSeal

	lateErr := late(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "late"}, Err: errors.New("late")})
	if !errors.Is(lateErr, ErrAggregationProviderContract) {
		t.Fatalf("late emit error = %v, want ErrAggregationProviderContract", lateErr)
	}
	close(releaseSeal)
	got := <-done
	if got.result != nil || !errors.Is(got.err, ErrAggregationProviderContract) {
		t.Fatalf("result/error = %#v/%v, want pre-seal late emit to fail generation", got.result, got.err)
	}
}

func TestAggregationRunnerLateEmitAfterSealCannotFailGeneration(t *testing.T) {
	var late SnapshotEmitFunc
	afterSeal := make(chan struct{})
	releaseFinish := make(chan struct{})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		late = emit
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	runner.ops.afterSeal = func() {
		close(afterSeal)
		<-releaseFinish
	}
	local := aggregationRunnerLocalSnapshot(t)
	type runResult struct {
		result *aggregationBuildResult
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		result, err := runner.run(context.Background(), local)
		done <- runResult{result: result, err: err}
	}()
	<-afterSeal

	lateErr := late(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "late"}, Err: errors.New("late")})
	if !errors.Is(lateErr, ErrAggregationProviderContract) {
		t.Fatalf("late emit error = %v, want ErrAggregationProviderContract", lateErr)
	}
	close(releaseFinish)
	got := <-done
	if got.err != nil || got.result == nil || got.result.Snapshot == nil {
		t.Fatalf("result/error = %#v/%v, want sealed generation to publish", got.result, got.err)
	}
}

func TestAggregationRunnerWaitsForEnteredEmitAfterProviderReturns(t *testing.T) {
	callbackEntered := make(chan struct{})
	releaseCallback := make(chan struct{})
	providerReturned := make(chan struct{})
	emitDone := make(chan error, 1)
	empty := aggregationTestRegistrySnapshot(t, "worker", "empty", time.Unix(2, 0), func(SnapshotAppender) error { return nil })
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		go func() {
			emitDone <- emit(SourceSnapshotResult{Source: aggregationTestSource("worker"), Snapshot: empty})
		}()
		<-callbackEntered
		close(providerReturned)
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	runner.ops.afterEmitEnter = func() {
		close(callbackEntered)
		<-releaseCallback
	}
	local := aggregationRunnerLocalSnapshot(t)
	type runResult struct {
		result *aggregationBuildResult
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		result, err := runner.run(context.Background(), local)
		done <- runResult{result: result, err: err}
	}()
	<-providerReturned
	select {
	case got := <-done:
		t.Fatalf("run returned before entered emit completed: %#v/%v", got.result, got.err)
	default:
	}

	close(releaseCallback)
	if err := <-emitDone; err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || got.result == nil || got.result.SucceededSources != 2 {
		t.Fatalf("result/error = %#v/%v, want runner to finish after emit", got.result, got.err)
	}
}

func TestAggregationRunnerFinalLateEmitSealRaceIsLinearizable(t *testing.T) {
	for iteration := range 200 {
		var late SnapshotEmitFunc
		beforeSeal := make(chan struct{})
		startRace := make(chan struct{})
		provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
			late = emit
			return nil
		}}
		runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
		runner.ops.beforeSeal = func() {
			close(beforeSeal)
			<-startRace
		}
		local := aggregationRunnerLocalSnapshot(t)
		type runResult struct {
			result *aggregationBuildResult
			err    error
		}
		done := make(chan runResult, 1)
		lateDone := make(chan error, 1)
		go func() {
			result, err := runner.run(context.Background(), local)
			done <- runResult{result: result, err: err}
		}()
		<-beforeSeal
		go func() {
			<-startRace
			lateDone <- late(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "late"}, Err: errors.New("late")})
		}()
		close(startRace)

		lateErr := <-lateDone
		got := <-done
		if !errors.Is(lateErr, ErrAggregationProviderContract) {
			t.Fatalf("iteration %d late error = %v, want ErrAggregationProviderContract", iteration, lateErr)
		}
		if got.err == nil {
			if got.result == nil || got.result.Snapshot == nil {
				t.Fatalf("iteration %d sealed success returned %#v", iteration, got.result)
			}
			continue
		}
		if got.result != nil || !errors.Is(got.err, ErrAggregationProviderContract) {
			t.Fatalf("iteration %d result/error = %#v/%v, want linearized contract failure", iteration, got.result, got.err)
		}
	}
}

func TestAggregationRunnerRejectsEmitAfterRunReturns(t *testing.T) {
	var late SnapshotEmitFunc
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		late = emit
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	if _, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t)); err != nil {
		t.Fatal(err)
	}

	err := late(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "late"}, Err: errors.New("late")})
	if !errors.Is(err, ErrAggregationProviderContract) {
		t.Fatalf("late emit error = %v, want ErrAggregationProviderContract", err)
	}
}

func TestAggregationRunnerRetainedLateCallbackDoesNotRetainBuiltSnapshot(t *testing.T) {
	late, built := aggregationRunnerRunWithRetainedCallback(t)
	for range 10 {
		if built.Value() == nil {
			break
		}
		runtime.GC()
	}
	if built.Value() != nil {
		t.Fatal("retained provider callback kept the built snapshot alive")
	}
	if err := late(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "late"}, Err: errors.New("late")}); !errors.Is(err, ErrAggregationProviderContract) {
		t.Fatalf("late callback error = %v, want ErrAggregationProviderContract", err)
	}
	runtime.KeepAlive(late)
}

func TestAggregationRunnerRetainedLateCallbackDoesNotRetainProviderError(t *testing.T) {
	late, providerErr := aggregationRunnerRunWithRetainedCallbackAndProviderError(t)
	for range 10 {
		if providerErr.Value() == nil {
			break
		}
		runtime.GC()
	}
	if providerErr.Value() != nil {
		t.Fatal("retained provider callback kept the provider error alive")
	}
	if err := late(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "late"}, Err: errors.New("late")}); !errors.Is(err, ErrAggregationProviderContract) {
		t.Fatalf("late callback error = %v, want ErrAggregationProviderContract", err)
	}
	runtime.KeepAlive(late)
}

func TestAggregationRunnerRejectsConcurrentEmit(t *testing.T) {
	large := aggregationRunnerLargeSnapshot(t, 20_000)
	empty := aggregationTestRegistrySnapshot(t, "concurrent", "empty", time.Unix(2, 0), func(SnapshotAppender) error { return nil })
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		start := make(chan struct{})
		errs := make(chan error, 2)
		var ready sync.WaitGroup
		ready.Add(2)
		go func() {
			ready.Done()
			<-start
			errs <- emit(SourceSnapshotResult{Source: aggregationTestSource("large"), Snapshot: large})
		}()
		go func() {
			ready.Done()
			<-start
			runtime.Gosched()
			errs <- emit(SourceSnapshotResult{Source: aggregationTestSource("empty"), Snapshot: empty})
		}()
		ready.Wait()
		close(start)
		firstErr, secondErr := <-errs, <-errs
		if !errors.Is(firstErr, ErrAggregationProviderContract) && !errors.Is(secondErr, ErrAggregationProviderContract) {
			return errors.New("concurrent emit was not rejected")
		}
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})

	result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if result != nil || !errors.Is(err, ErrAggregationProviderContract) {
		t.Fatalf("result/error = %#v/%v, want fatal concurrent emit", result, err)
	}
}

func TestAggregationRunnerConcurrentEmitFatalRemainsInFlightUntilLatched(t *testing.T) {
	var entered atomic.Int32
	bothEntered := make(chan struct{})
	startCAS := make(chan struct{})
	loserBeforeFatal := make(chan struct{})
	releaseLoser := make(chan struct{})
	releaseWinner := make(chan struct{})
	empty := aggregationTestRegistrySnapshot(t, "concurrent", "empty", time.Unix(2, 0), func(SnapshotAppender) error { return nil })
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		for index := range 2 {
			go func(index int) {
				source := aggregationTestSource("worker-" + strconv.Itoa(index))
				_ = emit(SourceSnapshotResult{Source: source, Snapshot: empty})
			}(index)
		}
		<-bothEntered
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	runner.ops.afterEmitEnter = func() {
		if entered.Add(1) == 2 {
			close(bothEntered)
		}
		<-startCAS
	}
	runner.ops.beforeConcurrentFatal = func() {
		close(loserBeforeFatal)
		<-releaseLoser
	}
	runner.ops.afterEmitWinner = func() {
		<-releaseWinner
	}
	local := aggregationRunnerLocalSnapshot(t)
	type runResult struct {
		result *aggregationBuildResult
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		result, err := runner.run(context.Background(), local)
		done <- runResult{result: result, err: err}
	}()
	<-bothEntered
	close(startCAS)
	<-loserBeforeFatal

	select {
	case got := <-done:
		close(releaseLoser)
		close(releaseWinner)
		if got.err == nil {
			t.Fatalf("runner published while concurrent loser had not latched fatal: %#v", got.result)
		}
		t.Fatalf("runner returned before concurrent loser latched fatal: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseLoser)
	close(releaseWinner)
	got := <-done
	if got.result != nil || !errors.Is(got.err, ErrAggregationProviderContract) {
		t.Fatalf("result/error = %#v/%v, want concurrent emit contract failure", got.result, got.err)
	}
}

func TestAggregationRunnerWaitsForContextIgnoringProviderToReturn(t *testing.T) {
	contextDone := make(chan struct{})
	release := make(chan struct{})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(ctx context.Context, _ SnapshotEmitFunc) error {
		<-ctx.Done()
		close(contextDone)
		<-release
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{
		Providers:     []SnapshotProvider{provider},
		GatherTimeout: time.Millisecond,
	})
	done := make(chan error, 1)
	go func() {
		_, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
		done <- err
	}()
	<-contextDone
	select {
	case err := <-done:
		t.Fatalf("run returned before provider: %v", err)
	default:
	}
	close(release)
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run error = %v, want context deadline", err)
	}
}

func TestAggregationRunnerPropagatesParentCancellation(t *testing.T) {
	entered := make(chan struct{})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(ctx context.Context, _ SnapshotEmitFunc) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runner.run(ctx, aggregationRunnerLocalSnapshot(t))
		done <- err
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context canceled", err)
	}
}

func TestAggregationRunnerPreservesParentCancellationCause(t *testing.T) {
	cause := errors.New("parent canceled with cause")
	entered := make(chan struct{})
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(ctx context.Context, _ SnapshotEmitFunc) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runner.run(ctx, aggregationRunnerLocalSnapshot(t))
		done <- err
	}()
	<-entered
	cancel(cause)
	if err := <-done; !errors.Is(err, cause) {
		t.Fatalf("run error = %v, want parent cause %v", err, cause)
	}
}

func TestAggregationRunnerFatalOrderIsEmitThenContextThenProvider(t *testing.T) {
	t.Run("emit fatal before context and provider", func(t *testing.T) {
		cause := errors.New("parent cause")
		providerErr := errors.New("provider failure")
		ctx, cancel := context.WithCancelCause(context.Background())
		provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
			_ = emit(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "invalid"}})
			cancel(cause)
			return providerErr
		}}
		runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
		result, err := runner.run(ctx, aggregationRunnerLocalSnapshot(t))
		if result != nil || !errors.Is(err, ErrAggregationSourceResult) || errors.Is(err, cause) || errors.Is(err, providerErr) {
			t.Fatalf("result/error = %#v/%v, want emit fatal only", result, err)
		}
	})

	t.Run("context before provider", func(t *testing.T) {
		cause := errors.New("parent cause")
		providerErr := errors.New("provider failure")
		ctx, cancel := context.WithCancelCause(context.Background())
		provider := &aggregationRunnerTestProvider{name: "workers", gather: func(ctx context.Context, _ SnapshotEmitFunc) error {
			cancel(cause)
			<-ctx.Done()
			return providerErr
		}}
		runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
		result, err := runner.run(ctx, aggregationRunnerLocalSnapshot(t))
		if result != nil || !errors.Is(err, cause) || errors.Is(err, providerErr) {
			t.Fatalf("result/error = %#v/%v, want context cause only", result, err)
		}
	})
}

func TestAggregationRunnerValidatesFailedSourceIdentity(t *testing.T) {
	invalidUTF8 := string([]byte{0xff})
	for _, test := range []struct {
		name     string
		sourceID string
		limits   AggregationLimits
		want     error
	}{
		{name: "empty", want: ErrAggregationSourceResult},
		{name: "invalid UTF-8", sourceID: invalidUTF8, want: ErrAggregationSourceResult},
		{name: "byte limit", sourceID: "too-long", limits: AggregationLimits{MaxSourceIDBytes: int64(len("local"))}, want: ErrAggregationLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &aggregationRunnerTestProvider{name: "p", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
				_ = emit(SourceSnapshotResult{Source: SourceDescriptor{SourceID: test.sourceID}, Err: errors.New("failed")})
				return nil
			}}
			runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}, Limits: test.limits})
			result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
			if result != nil || !errors.Is(err, test.want) {
				t.Fatalf("result/error = %#v/%v, want nil/%v", result, err, test.want)
			}
		})
	}
}

func TestAggregationRunnerAppliesSourceLimitAcrossProvidersAndFailures(t *testing.T) {
	provider := func(name, sourceID string) SnapshotProvider {
		return &aggregationRunnerTestProvider{name: name, gather: func(_ context.Context, emit SnapshotEmitFunc) error {
			_ = emit(SourceSnapshotResult{Source: SourceDescriptor{SourceID: sourceID}, Err: errors.New("failed")})
			return nil
		}}
	}
	runner := aggregationTestRunner(t, AggregationConfig{
		Providers: []SnapshotProvider{provider("first", "one"), provider("second", "two")},
		Limits:    AggregationLimits{MaxSources: 2},
	})

	result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if result != nil || !errors.Is(err, ErrAggregationLimit) {
		t.Fatalf("result/error = %#v/%v, want source limit across providers", result, err)
	}
}

func TestAggregationRunnerUsesEarlierParentDeadline(t *testing.T) {
	parentDeadline := time.Now().Add(time.Hour)
	ctx, cancel := context.WithDeadline(context.Background(), parentDeadline)
	defer cancel()
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(ctx context.Context, _ SnapshotEmitFunc) error {
		deadline, ok := ctx.Deadline()
		if !ok || !deadline.Equal(parentDeadline) {
			return errors.New("provider did not receive parent deadline")
		}
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{
		Providers:     []SnapshotProvider{provider},
		GatherTimeout: 2 * time.Hour,
	})

	if _, err := runner.run(ctx, aggregationRunnerLocalSnapshot(t)); err != nil {
		t.Fatal(err)
	}
}

func TestAggregationRunnerReleasesEmittedInputsBeforeGenerationFinishes(t *testing.T) {
	refsReady := make(chan aggregationRunnerInputWeakRefs, 1)
	secondEntered := make(chan struct{})
	releaseSecond := make(chan struct{})
	first := &aggregationRunnerTestProvider{name: "first", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		refs, err := aggregationRunnerEmitOwnedInputs(emit)
		refsReady <- refs
		return err
	}}
	second := &aggregationRunnerTestProvider{name: "second", gather: func(context.Context, SnapshotEmitFunc) error {
		close(secondEntered)
		<-releaseSecond
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{first, second}})
	local := aggregationRunnerLocalSnapshot(t)
	type runResult struct {
		result *aggregationBuildResult
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		result, err := runner.run(context.Background(), local)
		done <- runResult{result: result, err: err}
	}()
	refs := <-refsReady
	<-secondEntered
	for range 10 {
		if refs.cleared() {
			break
		}
		runtime.GC()
	}
	if !refs.cleared() {
		t.Fatalf("runner retained inputs: wrapper=%v canonical=%v custom=%v error=%v",
			refs.wrapper.Value() != nil, refs.canonical.Value() != nil, refs.customString.Value() != nil, refs.sourceErr.Value() != nil)
	}
	close(releaseSecond)
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.result == nil || !got.result.Partial || got.result.SucceededSources != 2 || got.result.FailedSources != 1 {
		t.Fatalf("build result = %+v, want owned partial generation", got.result)
	}
}

func aggregationTestRunner(t *testing.T, config AggregationConfig) *aggregationRunner {
	t.Helper()
	runner, err := newAggregationRunner(config)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func aggregationRunnerLocalSnapshot(t *testing.T) SourceSnapshotResult {
	t.Helper()
	return SourceSnapshotResult{
		Source: aggregationTestSource("local"),
		Snapshot: aggregationTestRegistrySnapshot(t, "local", "base", time.Unix(1, 0), func(app SnapshotAppender) error {
			return app.AppendScalar("work", Gauge, 1, nil)
		}),
	}
}

func aggregationRunnerLargeSnapshot(t *testing.T, samples int) *RegistrySnapshot {
	t.Helper()
	return aggregationTestRegistrySnapshot(t, "concurrent", "large", time.Unix(2, 0), func(app SnapshotAppender) error {
		for index := range samples {
			if err := app.AppendScalar("work", Gauge, float64(index), []SnapshotLabel{{Name: "id", Value: strconv.Itoa(index)}}); err != nil {
				return err
			}
		}
		return nil
	})
}

//go:noinline
func aggregationRunnerRunWithRetainedCallback(t *testing.T) (SnapshotEmitFunc, weak.Pointer[snapshot]) {
	t.Helper()
	var late SnapshotEmitFunc
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		late = emit
		return nil
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	result, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	built := weak.Make(result.Snapshot)
	runtime.KeepAlive(result)
	return late, built
}

//go:noinline
func aggregationRunnerRunWithRetainedCallbackAndProviderError(t *testing.T) (SnapshotEmitFunc, weak.Pointer[aggregationRunnerOwnedError]) {
	t.Helper()
	var late SnapshotEmitFunc
	providerErrReady := make(chan weak.Pointer[aggregationRunnerOwnedError], 1)
	provider := &aggregationRunnerTestProvider{name: "workers", gather: func(_ context.Context, emit SnapshotEmitFunc) error {
		late = emit
		providerErr := &aggregationRunnerOwnedError{marker: 1}
		providerErrReady <- weak.Make(providerErr)
		return providerErr
	}}
	runner := aggregationTestRunner(t, AggregationConfig{Providers: []SnapshotProvider{provider}})
	_, err := runner.run(context.Background(), aggregationRunnerLocalSnapshot(t))
	if err == nil {
		t.Fatal("provider error did not fail generation")
	}
	providerErr := <-providerErrReady
	runtime.KeepAlive(err)
	return late, providerErr
}

type aggregationRunnerOwnedError struct{ marker byte }

func (*aggregationRunnerOwnedError) Error() string { return "owned failure" }

type aggregationRunnerInputWeakRefs struct {
	wrapper      weak.Pointer[RegistrySnapshot]
	canonical    weak.Pointer[snapshot]
	customString weak.Pointer[byte]
	sourceErr    weak.Pointer[aggregationRunnerOwnedError]
}

func (r aggregationRunnerInputWeakRefs) cleared() bool {
	return r.wrapper.Value() == nil && r.canonical.Value() == nil && r.customString.Value() == nil && r.sourceErr.Value() == nil
}

//go:noinline
func aggregationRunnerEmitOwnedInputs(emit SnapshotEmitFunc) (aggregationRunnerInputWeakRefs, error) {
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:       time.Unix(2, 0),
		namespace:        "owned",
		subsystem:        "worker",
		unqualifiedNames: true,
	})
	if err != nil {
		return aggregationRunnerInputWeakRefs{}, err
	}
	if err := builder.AppendScalar("work", Gauge, 1, []SnapshotLabel{{Name: "kind", Value: "business"}}); err != nil {
		return aggregationRunnerInputWeakRefs{}, err
	}
	canonical, err := builder.Finish()
	if err != nil {
		return aggregationRunnerInputWeakRefs{}, err
	}
	value := &RegistrySnapshot{
		SchemaVersion: RegistrySnapshotSchemaVersionV1,
		CapturedAt:    time.Unix(2, 0),
		Namespace:     "owned",
		Subsystem:     "worker",
		snapshot:      canonical,
	}
	customBacking := []byte("owned-source")
	customValue := unsafe.String(unsafe.SliceData(customBacking), len(customBacking))
	failure := &aggregationRunnerOwnedError{}
	refs := aggregationRunnerInputWeakRefs{
		wrapper:      weak.Make(value),
		canonical:    weak.Make(canonical),
		customString: weak.Make(unsafe.SliceData(customBacking)),
		sourceErr:    weak.Make(failure),
	}
	source := aggregationTestSource("owned-success")
	source.CustomLabels = map[string]string{"source_group": customValue}
	if err := emit(SourceSnapshotResult{Source: source, Snapshot: value}); err != nil {
		return refs, err
	}
	if err := emit(SourceSnapshotResult{Source: SourceDescriptor{SourceID: "owned-failure"}, Err: failure}); err != nil {
		return refs, err
	}
	runtime.KeepAlive(value)
	runtime.KeepAlive(customBacking)
	runtime.KeepAlive(failure)
	return refs, nil
}
