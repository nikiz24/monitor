package monitor

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"testing"
	"time"
	"unsafe"
	"weak"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

const task12SeriesCount = 100_000

func task6BDirect100KRequiredConstructionPeak() int64 {
	switch {
	case strconv.IntSize == 32 && unsafe.Sizeof(uintptr(0)) == 4:
		return 64_972_020
	case strconv.IntSize == 64 && unsafe.Sizeof(uintptr(0)) == 8:
		return 70_173_612
	default:
		panic("unsupported integer and pointer size")
	}
}

func TestAggregationDirectLocal100000SeriesFitsRequiredConstructionPeak(t *testing.T) {
	requiredPeak := task6BDirect100KRequiredConstructionPeak()
	below := newTask6BAggregationManager100000Series(t, requiredPeak-1)
	if _, err := below.buildAggregatedSnapshotUnrecorded(context.Background()); !errors.Is(err, ErrAggregationLimit) {
		t.Fatalf("direct build at required-1 = %v, want ErrAggregationLimit", err)
	}
	impl := newTask6BAggregationManager100000Series(t, requiredPeak)
	built, err := impl.buildAggregatedSnapshotUnrecorded(context.Background())
	if err != nil {
		t.Fatalf("direct build at required peak %d: %v", requiredPeak, err)
	}
	if got, want := len(built.Samples), task12SeriesCount+internalMetricSeriesCount+aggregationInternalMetricSeriesCount; got != want {
		t.Fatalf("direct samples = %d, want %d", got, want)
	}
	if built.EstimatedBytes > requiredPeak {
		t.Fatalf("direct estimated bytes = %d, required peak %d", built.EstimatedBytes, requiredPeak)
	}
	t.Logf("direct required construction peak=%d EstimatedBytes=%d", requiredPeak, built.EstimatedBytes)
}

func TestAggregationIntermediateLocal100000SeriesExceedsDirectRequiredConstructionPeak(t *testing.T) {
	maxSnapshotBytes := task6BDirect100KRequiredConstructionPeak()
	impl := newTask6BAggregationManager100000Series(t, maxSnapshotBytes)
	oldBuilt, oldErr := buildAggregationWithIntermediateLocalForTest(impl)
	if oldBuilt != nil || !errors.Is(oldErr, ErrSnapshotLimit) {
		t.Fatalf("intermediate baseline = (%p, %v), want nil/ErrSnapshotLimit", oldBuilt, oldErr)
	}
}

func TestAggregationDirectLocal100000SeriesAvoidsIntermediateSnapshotAllocation(t *testing.T) {
	const maxSnapshotBytes = int64(128 << 20)
	impl := newTask6BAggregationManager100000Series(t, maxSnapshotBytes)

	var oldBuilt *snapshot
	var oldErr error
	oldAllocated := task12TotalAlloc(func() {
		oldBuilt, oldErr = buildAggregationWithIntermediateLocalForTest(impl)
	})
	if oldErr != nil {
		t.Fatalf("intermediate baseline build: %v", oldErr)
	}
	oldEstimated := oldBuilt.EstimatedBytes
	oldBuilt = nil

	var directBuilt *snapshot
	var directErr error
	directAllocated := task12TotalAlloc(func() {
		directBuilt, directErr = impl.buildAggregatedSnapshotUnrecorded(context.Background())
	})
	if directErr != nil {
		t.Fatalf("direct aggregate build: %v", directErr)
	}
	if directAllocated >= oldAllocated {
		t.Fatalf("direct TotalAlloc = %d, want below intermediate baseline %d", directAllocated, oldAllocated)
	}
	if saved := oldAllocated - directAllocated; saved < 16<<20 {
		t.Fatalf("direct allocation savings = %d, want at least 16 MiB", saved)
	}
	t.Logf("100K aggregation old_TotalAlloc=%d direct_TotalAlloc=%d saved=%d old_estimated=%d direct_estimated=%d limit=%d",
		oldAllocated, directAllocated, oldAllocated-directAllocated, oldEstimated, directBuilt.EstimatedBytes, maxSnapshotBytes)
}

func newTask6BAggregationManager100000Series(t *testing.T, maxSnapshotBytes int64) *managerImpl {
	t.Helper()
	manager, err := NewManager(Config{
		Namespace:      "bench",
		Subsystem:      "aggregate",
		ServiceName:    "master",
		InstanceIP:     "127.0.0.1",
		RemoteWriteURL: "http://127.0.0.1:9090/api/v1/write",
		CustomLabels:   map[string]string{"environment": "production"},
		Aggregation: &AggregationConfig{Limits: AggregationLimits{
			MaxSnapshotBytes: maxSnapshotBytes,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	impl := manager.(*managerImpl)
	t.Cleanup(impl.Stop)
	collector := newTask5LabeledCounterCollector(task12SeriesCount)
	if err := impl.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	return impl
}

func buildAggregationWithIntermediateLocalForTest(manager *managerImpl) (*snapshot, error) {
	limits := manager.aggregationConfig.limits
	localBuilt, err := manager.collectSnapshot(context.Background(), snapshotBuildConfig{
		capturedAt:       time.Now(),
		namespace:        manager.config.Namespace,
		subsystem:        manager.config.Subsystem,
		maxSeries:        normalizedInt64ToInt(limits.MaxSeries),
		maxBytes:         limits.MaxSnapshotBytes,
		maxLabels:        normalizedInt64ToInt(limits.MaxLabelsPerSeries),
		maxLabelBytes:    normalizedInt64ToInt(limits.MaxLabelBytesPerSeries),
		unqualifiedNames: true,
	}, true, true)
	if err != nil {
		return nil, err
	}
	result, err := manager.aggregationRunner.run(context.Background(), SourceSnapshotResult{
		Source: SourceDescriptor{
			SourceID:     localAggregationSourceID,
			ServiceName:  manager.config.ServiceName,
			InstanceIP:   manager.config.InstanceIP,
			CustomLabels: manager.config.CustomLabels,
		},
		Snapshot: &RegistrySnapshot{
			SchemaVersion: RegistrySnapshotSchemaVersionV1,
			CapturedAt:    localBuilt.CapturedAt,
			Namespace:     manager.config.Namespace,
			Subsystem:     manager.config.Subsystem,
			snapshot:      localBuilt,
		},
	})
	if err != nil {
		return nil, err
	}
	return result.Snapshot, nil
}

func TestExporter100000SeriesFitsSnapshotBudgetAndIncludesSelfMetrics(t *testing.T) {
	const targetMaxSnapshotBytes = int64(128 << 20)
	manager, _ := newTask12ExporterManager100000Series(t, targetMaxSnapshotBytes)
	defer manager.Stop()

	var built *snapshot
	var buildErr error
	canonicalAllocated := task12TotalAlloc(func() {
		built, buildErr = manager.buildSnapshotUnrecorded(context.Background())
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	if got, want := len(built.Samples), task12SeriesCount+internalMetricSeriesCount; got != want {
		t.Fatalf("snapshot series = %d, want %d business+self series", got, want)
	}
	if canonicalAllocated > 64<<20 {
		t.Fatalf("100K canonical build TotalAlloc = %d, want at most 64 MiB", canonicalAllocated)
	}

	plan, err := planExposition(built, targetMaxSnapshotBytes)
	if err != nil {
		t.Fatal(err)
	}
	if plan.requiredBytes >= targetMaxSnapshotBytes {
		t.Fatalf("planned peak = %d, want below MaxSnapshotBytes %d (canonical=%d TotalAlloc=%d)", plan.requiredBytes, targetMaxSnapshotBytes, built.EstimatedBytes, canonicalAllocated)
	}
	var encodeErr error
	expositionAllocated := task12TotalAlloc(func() {
		encodeErr = encodeExposition(built, targetMaxSnapshotBytes)
	})
	if encodeErr != nil {
		t.Fatal(encodeErr)
	}
	if expositionAllocated > 64<<20 {
		t.Fatalf("100K exposition TotalAlloc = %d, want at most 64 MiB", expositionAllocated)
	}
	actualRetained := built.EstimatedBytes + int64(cap(built.textPayload)) + int64(cap(built.gzipPayload))
	if actualRetained >= targetMaxSnapshotBytes {
		t.Fatalf("actual retained canonical+identity+gzip = %d, want below MaxSnapshotBytes %d", actualRetained, targetMaxSnapshotBytes)
	}
	t.Logf("100K+self=%d canonical=%d TotalAlloc=%d identity=%d/%d gzip=%d/%d exposition_TotalAlloc=%d build_plus_encode_TotalAlloc=%d actual_retained=%d planned_peak=%d",
		len(built.Samples), built.EstimatedBytes, canonicalAllocated,
		len(built.textPayload), cap(built.textPayload), len(built.gzipPayload), cap(built.gzipPayload),
		expositionAllocated, canonicalAllocated+expositionAllocated, actualRetained, plan.requiredBytes)
	runtime.KeepAlive(built)
}

func TestExporter100000SeriesOverBudgetPreflightAvoidsLargeAllocation(t *testing.T) {
	manager, _ := newTask12ExporterManager100000Series(t, 1<<20)
	defer manager.Stop()

	var built *snapshot
	var buildErr error
	allocated := task12TotalAlloc(func() {
		built, buildErr = manager.buildSnapshotUnrecorded(context.Background())
	})
	if built != nil || !errors.Is(buildErr, ErrSnapshotLimit) {
		t.Fatalf("over-budget build = (%p, %v), want nil/ErrSnapshotLimit", built, buildErr)
	}
	if allocated > 1<<20 {
		t.Fatalf("over-budget preflight TotalAlloc = %d, want at most 1 MiB", allocated)
	}
	t.Logf("100K over-budget preflight TotalAlloc=%d", allocated)
}

func TestExporter100000SeriesOfficialTextParser(t *testing.T) {
	manager, _ := newTask12ExporterManager100000Series(t, 128<<20)
	defer manager.Stop()
	built, err := manager.buildSnapshotUnrecorded(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := encodeExposition(built, manager.exporterConfig.MaxSnapshotBytes); err != nil {
		t.Fatal(err)
	}

	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(built.textPayload))
	if err != nil {
		t.Fatalf("parse 100K exposition: %v", err)
	}
	const businessFamily = "bench_pull_requests_total"
	business := families[businessFamily]
	if business == nil {
		t.Fatalf("business family %q is absent", businessFamily)
	}
	if got := len(business.Metric); got != task12SeriesCount {
		t.Fatalf("business samples = %d, want %d", got, task12SeriesCount)
	}

	selfSeries := 0
	for _, baseName := range internalMetricFamilyNames {
		familyName := "bench_pull_" + baseName
		family := families[familyName]
		if family == nil {
			t.Fatalf("self-metric family %q is absent", familyName)
		}
		selfSeries += len(family.Metric)
	}
	if selfSeries != internalMetricSeriesCount {
		t.Fatalf("self-metric samples = %d, want %d", selfSeries, internalMetricSeriesCount)
	}
	if got, want := len(built.Samples), task12SeriesCount+internalMetricSeriesCount; got != want {
		t.Fatalf("canonical business+self samples = %d, want %d", got, want)
	}
	typeLine := []byte("# TYPE " + businessFamily + " counter\n")
	if got := bytes.Count(built.textPayload, typeLine); got != 1 {
		t.Fatalf("business TYPE lines = %d, want 1", got)
	}
}

func TestSnapshotCacheLifecycleClearsAllSnapshotBacking(t *testing.T) {
	for _, operation := range []string{"expire", "replace", "close"} {
		t.Run(operation, func(t *testing.T) {
			cache := newSnapshotCache(time.Hour, nil)
			refs, finalized := task12PublishThenRetire(t, cache, operation)
			task12WaitForGC(t, func() bool {
				return task12SnapshotStorageCleared(refs) && task12ChannelClosed(finalized)
			})
			if !task12SnapshotStorageCleared(refs) {
				t.Fatal("snapshot canonical/text/gzip backing remains reachable")
			}
			if !task12ChannelClosed(finalized) {
				t.Fatal("snapshot finalizer did not run")
			}
			cache.Close()
			runtime.KeepAlive(cache)
		})
	}
}

func TestCanonicalSnapshotInternsSourceLabelsAcross100000Series(t *testing.T) {
	const (
		seriesCount = 100_000
		labelCount  = 5
		budget      = int64(128 << 20)
	)
	for _, sourceCount := range []int{100, 500} {
		t.Run(strconv.Itoa(sourceCount)+" sources", func(t *testing.T) {
			var built *snapshot
			var buildErr error
			allocated := task12TotalAlloc(func() {
				built, buildErr = buildInternedSourceSnapshot(t, sourceCount, seriesCount, labelCount, budget)
			})
			if buildErr != nil {
				t.Fatal(buildErr)
			}
			if got := len(built.Samples); got != seriesCount {
				t.Fatalf("samples = %d, want %d", got, seriesCount)
			}
			if got := len(built.SourceLabelSets); got != sourceCount {
				t.Fatalf("source label sets = %d, want %d", got, sourceCount)
			}
			if got, want := len(built.SourceLabels), sourceCount*labelCount; got != want {
				t.Fatalf("source labels = %d, want %d rather than %d per-series copies", got, want, seriesCount*labelCount)
			}
			if got := len(built.Labels); got != seriesCount {
				t.Fatalf("business labels = %d, want %d", got, seriesCount)
			}
			if built.EstimatedBytes >= budget {
				t.Fatalf("canonical estimate = %d, want below %d", built.EstimatedBytes, budget)
			}
			if allocated >= uint64(budget) {
				t.Fatalf("canonical TotalAlloc = %d, want below %d", allocated, budget)
			}
			plan, err := planExposition(built, budget)
			if err != nil {
				t.Fatal(err)
			}
			if plan.requiredBytes >= budget {
				t.Fatalf("planned retained/peak bytes = %d, want below %d", plan.requiredBytes, budget)
			}
			t.Logf("sources=%d source_labels=%d canonical=%d TotalAlloc=%d planned_peak=%d", sourceCount, len(built.SourceLabels), built.EstimatedBytes, allocated, plan.requiredBytes)
			runtime.KeepAlive(built)
		})
	}
}

func TestSnapshotBuilder100000FamiliesAccountsDualFamilyIndexPeak(t *testing.T) {
	const (
		familyCount = 100_000
		budget      = int64(96 << 20)
	)
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 0),
		namespace:  "bench",
		subsystem:  "families",
		maxBytes:   budget,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := builder.reserveSnapshotCapacity(snapshotCapacityHint{
		sampleCount: familyCount,
		familyCount: familyCount,
	}); err != nil {
		t.Fatal(err)
	}
	if cap(builder.families) < familyCount || builder.familyIndexCapacity < familyCount ||
		builder.canonicalFamilyIndexCapacity < familyCount {
		t.Fatalf("reserved family capacities = slice %d indexes %d/%d, want at least %d",
			cap(builder.families), builder.familyIndexCapacity, builder.canonicalFamilyIndexCapacity, familyCount)
	}

	var appendErr error
	allocated := task12TotalAlloc(func() {
		for index := 0; index < familyCount; index++ {
			if appendErr = builder.AppendScalar("family_"+strconv.Itoa(index), Gauge, float64(index), nil); appendErr != nil {
				return
			}
		}
	})
	if appendErr != nil {
		t.Fatal(appendErr)
	}
	if builder.familyIndexCapacity < familyCount {
		t.Fatalf("family index capacity = %d, want at least %d", builder.familyIndexCapacity, familyCount)
	}
	if builder.canonicalFamilyIndexCapacity < familyCount {
		t.Fatalf("canonical family index capacity = %d, want at least %d", builder.canonicalFamilyIndexCapacity, familyCount)
	}
	owned, err := builder.currentOwnedBackingBytes()
	if err != nil {
		t.Fatal(err)
	}
	finalBuilderBytes, ok := addEstimate(builder.estimatedBytes, owned)
	if !ok || finalBuilderBytes > budget {
		t.Fatalf("final builder logical+owned bytes = %d, budget %d", finalBuilderBytes, budget)
	}
	familyIndexCapacity := builder.familyIndexCapacity
	familyIndexBytes, ok := plannedAllocationBytes(familyIndexCapacity, snapshotFamilyIndexCapacityEstimate)
	if !ok {
		t.Fatal("family index backing estimate overflowed")
	}
	canonicalFamilyIndexCapacity := builder.canonicalFamilyIndexCapacity
	canonicalFamilyIndexBytes, ok := plannedAllocationBytes(canonicalFamilyIndexCapacity, snapshotCanonicalFamilyIndexCapacityEstimate)
	if !ok {
		t.Fatal("canonical family index backing estimate overflowed")
	}
	built, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(built.Families); got != familyCount {
		t.Fatalf("families = %d, want %d", got, familyCount)
	}
	if got := len(built.Samples); got != familyCount {
		t.Fatalf("samples = %d, want %d", got, familyCount)
	}
	t.Logf("100K family builder canonical=%d final_builder=%d structured_index=%d/%d canonical_index=%d/%d TotalAlloc=%d budget=%d",
		built.EstimatedBytes, finalBuilderBytes, familyIndexCapacity, familyIndexBytes,
		canonicalFamilyIndexCapacity, canonicalFamilyIndexBytes, allocated, budget)
	runtime.KeepAlive(built)
}

func buildInternedSourceSnapshot(t *testing.T, sourceCount, seriesCount, sourceLabelCount int, budget int64) (*snapshot, error) {
	t.Helper()
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 0),
		namespace:  "bench",
		subsystem:  "sources",
		maxBytes:   budget,
	})
	if err != nil {
		return nil, err
	}
	labelDataBytes := int64(0)
	for index := 0; index < seriesCount; index++ {
		labelDataBytes += int64(len("series") + len(strconv.Itoa(index)))
	}
	if err := builder.reserveSnapshotCapacity(snapshotCapacityHint{
		sampleCount:         seriesCount,
		labelCount:          seriesCount,
		labelDataBytes:      labelDataBytes,
		maxSampleLabels:     1,
		maxSampleLabelBytes: int64(len("series") + len(strconv.Itoa(seriesCount-1))),
	}); err != nil {
		return nil, err
	}
	sourceIDs := make([]sourceLabelSetID, sourceCount)
	for source := 0; source < sourceCount; source++ {
		labels := make([]SnapshotLabel, sourceLabelCount)
		for label := range labels {
			labels[label] = SnapshotLabel{
				Name:  "source_label_" + strconv.Itoa(label),
				Value: "source_" + strconv.Itoa(source) + "_value_" + strconv.Itoa(label),
			}
		}
		sourceIDs[source], err = builder.internSourceLabelSet(labels)
		if err != nil {
			return nil, err
		}
	}
	for index := 0; index < seriesCount; index++ {
		appender := sourceSnapshotAppender{builder: builder, sourceLabelSetID: sourceIDs[index%sourceCount]}
		if err := appender.AppendScalar("requests_total", Counter, float64(index), []SnapshotLabel{{Name: "series", Value: strconv.Itoa(index)}}); err != nil {
			return nil, err
		}
	}
	return builder.Finish()
}

func TestSnapshotCacheLifecycleClearsSourceLabelBacking(t *testing.T) {
	for _, operation := range []string{"expire", "replace", "close"} {
		t.Run(operation, func(t *testing.T) {
			cache := newSnapshotCache(time.Hour, nil)
			refs := publishSourceSnapshotThenRetire(t, cache, operation)
			task12WaitForGC(t, func() bool { return refs.cleared() })
			if !refs.cleared() {
				t.Fatal("retired source label sets, labels, or arena remain reachable")
			}
			cache.Close()
			runtime.KeepAlive(cache)
		})
	}
}

type weakSourceSnapshotRefs struct {
	snapshot weak.Pointer[snapshot]
	sets     weak.Pointer[snapshotLabelSet]
	labels   weak.Pointer[snapshotLabel]
	arena    weak.Pointer[byte]
}

func (refs weakSourceSnapshotRefs) cleared() bool {
	return refs.snapshot.Value() == nil && refs.sets.Value() == nil && refs.labels.Value() == nil && refs.arena.Value() == nil
}

//go:noinline
func publishSourceSnapshotThenRetire(t *testing.T, cache *snapshotCache, operation string) weakSourceSnapshotRefs {
	t.Helper()
	built, err := buildInternedSourceSnapshot(t, 2, 4, 5, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	refs := weakSourceSnapshotRefs{
		snapshot: weak.Make(built),
		sets:     weak.Make(unsafe.SliceData(built.SourceLabelSets)),
		labels:   weak.Make(unsafe.SliceData(built.SourceLabels)),
		arena:    weak.Make(unsafe.StringData(built.labelArena)),
	}
	entry, err := cache.publish(built)
	if err != nil {
		t.Fatal(err)
	}
	switch operation {
	case "expire":
		cache.expire(entry.generation)
	case "replace":
		if _, err := cache.publish(&snapshot{}); err != nil {
			t.Fatal(err)
		}
	case "close":
		cache.Close()
	default:
		t.Fatalf("unknown operation %q", operation)
	}
	runtime.KeepAlive(built)
	return refs
}

func TestExporterSlowResponsesBoundPayloadGenerations(t *testing.T) {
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
		releaseFirst()
		t.Fatal(err)
	}
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil {
		releaseFirst()
		t.Fatal(err)
	}
	if got := cache.retiredGenerations + 1; got != 2 {
		releaseFirst()
		releaseSecond()
		t.Fatalf("current+retired generations = %d, want 2", got)
	}
	if _, err := cache.publish(&snapshot{textPayload: []byte("third")}); !errors.Is(err, ErrRetiredPayloadBusy) {
		releaseFirst()
		releaseSecond()
		t.Fatalf("third publication error = %v, want ErrRetiredPayloadBusy", err)
	}
	if cache.current.Load() != second {
		releaseFirst()
		releaseSecond()
		t.Fatal("failed third publication replaced the current generation")
	}

	releaseFirst()
	third, err := cache.publish(&snapshot{textPayload: []byte("third")})
	if err != nil {
		releaseSecond()
		t.Fatalf("publication after retired response release failed: %v", err)
	}
	if cache.current.Load() != third {
		releaseSecond()
		t.Fatal("publication after release did not become current")
	}
	releaseSecond()
	if got := cache.retiredGenerations; got != 0 {
		t.Fatalf("retired generations after releases = %d, want 0", got)
	}
}

func TestExporterErrorCallbacksDoNotRetainSnapshotOrOtherEncoding(t *testing.T) {
	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	callbackDone := make(chan struct{})
	var callbackOnce sync.Once
	dispatcher := newExporterErrorDispatcher(func(error) {
		callbackOnce.Do(func() { close(callbackStarted) })
		<-releaseCallback
		close(callbackDone)
	})

	var refs weakSnapshotStorageRefs
	var finalized <-chan struct{}
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) {
		built, tracked := newWeakTrackedSnapshot()
		refs = tracked
		finalized = task12SnapshotFinalizer(built)
		return built, nil
	})
	exporter := &exporterServer{
		config:        PrometheusExporterConfig{Path: "/metrics"},
		cache:         cache,
		semaphore:     make(chan struct{}, 1),
		onOutputError: dispatcher.Dispatch,
	}
	writer := newTask12SlowFailingWriter(errors.New("client disconnected"))
	request := httptest.NewRequest(http.MethodGet, "http://example.test/metrics", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	served := make(chan struct{})
	go func() {
		exporter.ServeHTTP(writer, request)
		close(served)
	}()

	<-writer.entered
	task12ExpireCurrent(cache)
	task12WaitForGC(t, func() bool {
		return refs.snapshot.Value() == nil && refs.canonical.Value() == nil && refs.arena.Value() == nil &&
			refs.text.cleared() && task12ChannelClosed(finalized)
	})
	if refs.snapshot.Value() != nil || refs.canonical.Value() != nil || refs.arena.Value() != nil || !refs.text.cleared() {
		close(writer.release)
		close(releaseCallback)
		t.Fatal("slow gzip response retained canonical snapshot or identity encoding")
	}
	if refs.gzip.cleared() {
		close(writer.release)
		close(releaseCallback)
		t.Fatal("selected gzip payload was collected while response Write was active")
	}

	close(writer.release)
	<-served
	<-callbackStarted
	task12WaitForGC(t, func() bool { return refs.gzip.cleared() })
	if !refs.gzip.cleared() {
		close(releaseCallback)
		t.Fatal("blocked output ErrorHandler retained the selected gzip payload")
	}

	close(releaseCallback)
	<-callbackDone
	cache.Close()
	dispatcher.Stop()
	runtime.KeepAlive(cache)
	runtime.KeepAlive(exporter)
	runtime.KeepAlive(request)
}

func newTask12ExporterManager100000Series(tb testing.TB, maxSnapshotBytes int64) (*managerImpl, *LabeledCounterCollector) {
	tb.Helper()
	manager, err := NewManager(Config{
		Namespace:   "bench",
		Subsystem:   "pull",
		ServiceName: "api",
		InstanceIP:  "127.0.0.1",
		CustomLabels: map[string]string{
			"environment": "production",
			"region":      "local",
		},
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress:          "127.0.0.1:0",
			SnapshotCacheTTL:       time.Second,
			MaxStoredSeries:        200_000,
			MaxEstimatedStoreBytes: 256 << 20,
			MaxSnapshotBytes:       maxSnapshotBytes,
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	impl := manager.(*managerImpl)
	collector := newTask5LabeledCounterCollector(task12SeriesCount)
	if err := impl.RegisterCollectorChecked(collector); err != nil {
		impl.Stop()
		tb.Fatal(err)
	}
	return impl, collector
}

func task12TotalAlloc(fn func()) uint64 {
	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

//go:noinline
func task12SnapshotFinalizer(built *snapshot) <-chan struct{} {
	finalized := make(chan struct{})
	runtime.SetFinalizer(built, func(*snapshot) { close(finalized) })
	return finalized
}

//go:noinline
func task12PublishThenRetire(t *testing.T, cache *snapshotCache, operation string) (weakSnapshotStorageRefs, <-chan struct{}) {
	t.Helper()
	built, refs := newWeakTrackedSnapshot()
	finalized := task12SnapshotFinalizer(built)
	entry, err := cache.publish(built)
	if err != nil {
		t.Fatal(err)
	}
	switch operation {
	case "expire":
		cache.expire(entry.generation)
	case "replace":
		if _, err := cache.publish(&snapshot{textPayload: []byte("replacement")}); err != nil {
			t.Fatal(err)
		}
	case "close":
		cache.Close()
	default:
		t.Fatalf("unknown retirement operation %q", operation)
	}
	runtime.KeepAlive(built)
	return refs, finalized
}

//go:noinline
func task12ExpireCurrent(cache *snapshotCache) {
	current := cache.current.Load()
	if current != nil {
		cache.expire(current.generation)
	}
	runtime.KeepAlive(cache)
}

func task12WaitForGC(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() && time.Now().Before(deadline) {
		runtime.GC()
		debug.FreeOSMemory()
		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
	}
}

func task12SnapshotStorageCleared(refs weakSnapshotStorageRefs) bool {
	return refs.snapshot.Value() == nil && refs.canonical.Value() == nil && refs.arena.Value() == nil &&
		refs.text.cleared() && refs.gzip.cleared()
}

func task12ChannelClosed(channel <-chan struct{}) bool {
	if channel == nil {
		return false
	}
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

type task12SlowFailingWriter struct {
	header  http.Header
	err     error
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newTask12SlowFailingWriter(err error) *task12SlowFailingWriter {
	return &task12SlowFailingWriter{
		header:  make(http.Header),
		err:     err,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *task12SlowFailingWriter) Header() http.Header { return w.header }
func (*task12SlowFailingWriter) WriteHeader(int)       {}

func (w *task12SlowFailingWriter) Write(payload []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	runtime.KeepAlive(payload)
	return 0, w.err
}
