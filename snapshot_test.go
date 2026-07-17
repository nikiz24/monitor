package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type snapshotLegacyCollector struct {
	name    string
	metrics []Metric
}

func (c snapshotLegacyCollector) Name() string { return c.name }

func (c snapshotLegacyCollector) Collect() []Metric {
	return append([]Metric(nil), c.metrics...)
}

type snapshotStaticCollector struct {
	name      string
	collect   func() []Metric
	collectTo func(SnapshotAppender) error
}

type snapshotPairStaticCollector struct {
	name       string
	metricName string
	value      float64
	labelPairs []string
}

type cancellingLegacyCollector struct {
	metrics []Metric
	cancel  context.CancelFunc
}

func (c cancellingLegacyCollector) Name() string { return "legacy-cancelling" }

func (c cancellingLegacyCollector) Collect() []Metric {
	c.cancel()
	return c.metrics
}

func (c snapshotStaticCollector) Name() string { return c.name }

func (c snapshotStaticCollector) Collect() []Metric {
	if c.collect == nil {
		panic("legacy Collect called for SnapshotCollector")
	}
	return c.collect()
}

func (c snapshotStaticCollector) CollectTo(app SnapshotAppender) error {
	return c.collectTo(app)
}

func (c snapshotPairStaticCollector) Name() string      { return c.name }
func (c snapshotPairStaticCollector) Collect() []Metric { return nil }

func (c snapshotPairStaticCollector) CollectTo(app SnapshotAppender) error {
	pairs, ok := app.(snapshotPairAppender)
	if !ok {
		return errors.New("snapshot appender does not support scalar pairs")
	}
	return pairs.appendScalarPairs(c.metricName, Counter, c.value, c.labelPairs)
}

func newTestSnapshotBuilder(t *testing.T, mutate ...func(*snapshotBuildConfig)) *snapshotBuilder {
	t.Helper()
	cfg := snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 123),
		namespace:  "app",
		subsystem:  "test",
		commonLabels: []SnapshotLabel{
			{Name: "zone", Value: "west"},
			{Name: "instance", Value: "127.0.0.1"},
		},
	}
	for _, fn := range mutate {
		fn(&cfg)
	}
	b, err := newSnapshotBuilder(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func configureSnapshotLabelLimits(config *snapshotBuildConfig, maxLabels, maxLabelBytes int) {
	config.maxLabels = maxLabels
	config.maxLabelBytes = maxLabelBytes
}

func newSnapshotOnlyManager(t *testing.T, collectors ...Collector) *managerImpl {
	t.Helper()
	mgr, err := NewManager(Config{
		Namespace:   "app",
		Subsystem:   "test",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	for _, collector := range collectors {
		impl.RegisterCollector(collector)
	}
	return impl
}

func newExporterSnapshotOnlyManager(t *testing.T, collectors ...Collector) *managerImpl {
	t.Helper()
	mgr, err := NewManager(Config{
		Namespace:   "app",
		Subsystem:   "test",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress: "127.0.0.1:0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	t.Cleanup(impl.Stop)
	for _, collector := range collectors {
		impl.RegisterCollector(collector)
	}
	return impl
}

func sampleLabels(s *snapshot, sample snapshotSample) []snapshotLabel {
	start := int(sample.LabelStart)
	return s.Labels[start : start+int(sample.LabelCount)]
}

func businessSnapshotFamilies(value *snapshot) []snapshotFamily {
	result := make([]snapshotFamily, 0, len(value.Families))
	for _, family := range value.Families {
		baseName := strings.TrimPrefix(family.Name, "app_test_")
		if isInternalMetricFamily(baseName) {
			continue
		}
		result = append(result, family)
	}
	return result
}

func snapshotFamilySamples(value *snapshot, family snapshotFamily) []snapshotSample {
	start := int(family.SampleStart)
	return value.Samples[start : start+int(family.SampleCount)]
}

func businessSnapshotSampleCount(value *snapshot) int {
	total := 0
	for _, family := range businessSnapshotFamilies(value) {
		total += int(family.SampleCount)
	}
	return total
}

func testClassicHistogram(finiteBucketCount int, terminalInfinity bool) *dto.Histogram {
	sampleCount := uint64(finiteBucketCount)
	if terminalInfinity {
		sampleCount++
	}
	sum := float64(sampleCount)
	buckets := make([]*dto.Bucket, 0, finiteBucketCount+1)
	for i := 0; i < finiteBucketCount; i++ {
		cumulativeCount := uint64(i + 1)
		upperBound := float64(i + 1)
		buckets = append(buckets, &dto.Bucket{CumulativeCount: &cumulativeCount, UpperBound: &upperBound})
	}
	if terminalInfinity {
		infinity := math.Inf(1)
		buckets = append(buckets, &dto.Bucket{CumulativeCount: &sampleCount, UpperBound: &infinity})
	}
	return &dto.Histogram{SampleCount: &sampleCount, SampleSum: &sum, Bucket: buckets}
}

func TestSnapshotBuilderSortsCanonicalLayout(t *testing.T) {
	common := []SnapshotLabel{{Name: "zone", Value: "west"}, {Name: "instance", Value: "127.0.0.1"}}
	originalCommon := append([]SnapshotLabel(nil), common...)
	b, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Unix(1234, 567),
		namespace:    "ns",
		subsystem:    "sub",
		commonLabels: common,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(common, originalCommon) {
		t.Fatalf("constructor mutated common labels: got %#v want %#v", common, originalCommon)
	}
	for _, stored := range b.commonLabels {
		for _, input := range common {
			if stored.Name == input.Name && (unsafe.StringData(stored.Name) != unsafe.StringData(input.Name) || unsafe.StringData(stored.Value) != unsafe.StringData(input.Value)) {
				t.Fatalf("stored common label %q cloned immutable string data", stored.Name)
			}
		}
	}
	common[0].Value = "mutated"

	if err := b.AppendScalar("z_value", Gauge, 2, []SnapshotLabel{{Name: "route", Value: "/z"}, {Name: "method", Value: "GET"}}); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("a_total", Counter, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("z_value", Gauge, 3, []SnapshotLabel{{Name: "method", Value: "GET"}, {Name: "route", Value: "/a"}}); err != nil {
		t.Fatal(err)
	}

	s, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Unix(1234, 567); !s.CapturedAt.Equal(want) {
		t.Fatalf("CapturedAt = %v, want %v", s.CapturedAt, want)
	}
	if got, want := s.CommonLabels, []snapshotLabel{{Name: "instance", Value: "127.0.0.1"}, {Name: "zone", Value: "west"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("common labels = %#v, want %#v", got, want)
	}
	if got, want := s.Families, []snapshotFamily{
		{Name: "ns_sub_a_total", MetricType: Counter, SampleStart: 0, SampleCount: 1},
		{Name: "ns_sub_z_value", MetricType: Gauge, SampleStart: 1, SampleCount: 2},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("families = %#v, want %#v", got, want)
	}
	if got, want := sampleLabels(s, s.Samples[1]), []snapshotLabel{{Name: "method", Value: "GET"}, {Name: "route", Value: "/a"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("first z sample labels = %#v, want %#v", got, want)
	}
	if got, want := sampleLabels(s, s.Samples[2]), []snapshotLabel{{Name: "method", Value: "GET"}, {Name: "route", Value: "/z"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("second z sample labels = %#v, want %#v", got, want)
	}
}

func TestLegacySnapshotTimestampStorageIsOptionalAlignedAndCollectable(t *testing.T) {
	canonical := newTestSnapshotBuilder(t)
	if err := canonical.AppendScalar("value", Gauge, 1, nil); err != nil {
		t.Fatal(err)
	}
	canonicalSnapshot, err := canonical.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if canonicalSnapshot.legacyRemoteWrite || canonicalSnapshot.legacyTimestamps != nil {
		t.Fatalf("canonical snapshot retained legacy timestamps: %#v", canonicalSnapshot.legacyTimestamps)
	}

	legacy, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:        time.Unix(1_700_000_000, 0),
		namespace:         "app",
		subsystem:         "test",
		legacyRemoteWrite: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	first := time.Unix(1_700_000_001, 123_000_000)
	second := time.Unix(1_700_000_002, 456_000_000)
	if err := legacy.appendScalarAt("z_value", Gauge, 2, nil, second.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := legacy.appendScalarAt("a_value", Gauge, 1, nil, first.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	legacySnapshot, err := legacy.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := legacySnapshot.legacyTimestamps, []int64{first.UnixMilli(), second.UnixMilli()}; !reflect.DeepEqual(got, want) {
		t.Fatalf("sorted legacy timestamps = %v, want %v", got, want)
	}
	if got := []string{legacySnapshot.Families[0].Name, legacySnapshot.Families[1].Name}; !reflect.DeepEqual(got, []string{"app_test_a_value", "app_test_z_value"}) {
		t.Fatalf("sorted legacy families = %v", got)
	}
	weakTimestamps := weak.Make(unsafe.SliceData(legacySnapshot.legacyTimestamps))
	legacySnapshot = nil
	runtime.GC()
	runtime.GC()
	if weakTimestamps.Value() != nil {
		t.Fatal("legacy timestamp backing remains reachable after snapshot release")
	}
}

func TestSnapshotLabelTupleEncodingPreservesLexicalOrder(t *testing.T) {
	tuples := [][]snapshotLabel{
		nil,
		{{Name: "a", Value: ""}},
		{{Name: "a", Value: "\x00"}},
		{{Name: "a", Value: "\x00a"}},
		{{Name: "a", Value: "\x01"}},
		{{Name: "a", Value: "a"}},
		{{Name: "a", Value: "a\x00"}},
		{{Name: "a", Value: "aa"}},
		{{Name: "a", Value: "é"}},
		{{Name: "a", Value: "中"}},
		{{Name: "a", Value: "x"}, {Name: "b", Value: ""}},
		{{Name: "a", Value: "x"}, {Name: "b", Value: "\x00"}},
	}
	encoded := make([][]byte, len(tuples))
	seen := make(map[string]int, len(tuples))
	for i, tuple := range tuples {
		size, ok := snapshotLabelTupleKeySize(tuple)
		if !ok {
			t.Fatalf("tuple %d size overflow", i)
		}
		encoded[i] = appendSnapshotLabelTupleKey(make([]byte, 0, size), tuple)
		if int64(len(encoded[i])) != size {
			t.Fatalf("tuple %d encoded size = %d, want %d", i, len(encoded[i]), size)
		}
		if previous, exists := seen[string(encoded[i])]; exists {
			t.Fatalf("tuples %d and %d have the same encoding %x", previous, i, encoded[i])
		}
		seen[string(encoded[i])] = i
	}
	for left := range tuples {
		for right := range tuples {
			want := compareSnapshotLabels(tuples[left], tuples[right])
			got := bytes.Compare(encoded[left], encoded[right])
			if sign(got) != sign(want) {
				t.Fatalf("encoded order tuple %d vs %d = %d, want %d", left, right, got, want)
			}
		}
	}
}

func TestSnapshotBuilderTupleOrderingIsInsertionIndependent(t *testing.T) {
	values := []string{"a\x00", "", "中", "\x01", "aa", "\x00a", "a", "é", "\x00"}
	build := func(reverse bool) *snapshot {
		b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
		for i := range values {
			index := i
			if reverse {
				index = len(values) - 1 - i
			}
			if err := b.AppendScalar("value", Gauge, float64(index), []SnapshotLabel{{Name: "key", Value: values[index]}}); err != nil {
				t.Fatal(err)
			}
		}
		result, err := b.Finish()
		if err != nil {
			t.Fatal(err)
		}
		for i, sample := range result.Samples {
			if sample.sortKeyStart != 0 || sample.sortKeyLength != 0 {
				t.Fatalf("published sample %d retained sort key offset %d/%d", i, sample.sortKeyStart, sample.sortKeyLength)
			}
		}
		return result
	}

	forward := build(false)
	reverse := build(true)
	if !reflect.DeepEqual(forward.Families, reverse.Families) || len(forward.Samples) != len(reverse.Samples) {
		t.Fatalf("canonical family layout differs by insertion order:\nforward=%#v\nreverse=%#v", forward.Families, reverse.Families)
	}
	for i := range forward.Samples {
		forwardLabels := sampleLabels(forward, forward.Samples[i])
		reverseLabels := sampleLabels(reverse, reverse.Samples[i])
		if forward.Samples[i].Value != reverse.Samples[i].Value ||
			!reflect.DeepEqual(forward.Samples[i].Histogram, reverse.Samples[i].Histogram) ||
			!reflect.DeepEqual(forwardLabels, reverseLabels) {
			t.Fatalf("canonical sample %d differs by insertion order: forward=%v %#v reverse=%v %#v", i, forward.Samples[i].Value, forwardLabels, reverse.Samples[i].Value, reverseLabels)
		}
	}
	if reflect.DeepEqual(forward.Labels, reverse.Labels) {
		t.Fatal("test inputs did not exercise insertion-ordered physical label backing")
	}
}

func sign(value int) int {
	if value < 0 {
		return -1
	}
	if value > 0 {
		return 1
	}
	return 0
}

func TestSnapshotBuilderRejectsDuplicateSeriesButAllowsDifferentLabels(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	if err := b.AppendScalar("requests", Counter, 1, []SnapshotLabel{{Name: "route", Value: "/a"}}); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("requests", Counter, 2, []SnapshotLabel{{Name: "route", Value: "/b"}}); err != nil {
		t.Fatalf("different labels rejected: %v", err)
	}
	if err := b.AppendScalar("requests", Counter, 3, []SnapshotLabel{{Name: "route", Value: "/a"}}); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("duplicate error = %v, want ErrDuplicateSeries", err)
	}
}

func TestSnapshotBuilderUsesExactComparisonForHashCollisions(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	b.hashSeries = func(string, []snapshotLabel) uint64 { return 7 }
	if err := b.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "route", Value: "/a"}}); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("value", Gauge, 2, []SnapshotLabel{{Name: "route", Value: "/b"}}); err != nil {
		t.Fatalf("hash collision treated as duplicate: %v", err)
	}
	if err := b.AppendScalar("value", Gauge, 3, []SnapshotLabel{{Name: "route", Value: "/a"}}); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("exact duplicate error = %v, want ErrDuplicateSeries", err)
	}
	if len(b.collisionSeries) != 1 {
		t.Fatalf("collision index entries = %d, want 1", len(b.collisionSeries))
	}
	if got := len(b.collisionSeries[7]); got != 1 {
		t.Fatalf("collision refs = %d, want only the additional ref", got)
	}
	if err := b.AppendScalar("other_value", Gauge, 4, []SnapshotLabel{{Name: "route", Value: "/a"}}); err != nil {
		t.Fatalf("same labels in a different colliding family rejected: %v", err)
	}
}

func TestSnapshotSampleLayoutIncludesSourceLabelSetID(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("snapshot sample layout assertion is for 64-bit targets")
	}
	if got := unsafe.Sizeof(snapshotSample{}); got != 40 {
		t.Fatalf("snapshotSample size = %d, want 40", got)
	}
	sample := snapshotSample{SourceLabelSetID: sourceLabelSetID(7)}
	if sample.SourceLabelSetID != 7 {
		t.Fatalf("source label set ID = %d, want 7", sample.SourceLabelSetID)
	}
}

func TestSnapshotBaseEstimateCoversFixedSnapshotValue(t *testing.T) {
	fixedBytes := int64(unsafe.Sizeof(snapshot{}))
	if snapshotBaseEstimate < fixedBytes {
		t.Fatalf("snapshotBaseEstimate = %d, want at least fixed snapshot size %d", snapshotBaseEstimate, fixedBytes)
	}
}

func TestSnapshotBuilderInternsSourceLabelSets(t *testing.T) {
	b := newTestSnapshotBuilder(t)

	emptyID, err := b.internSourceLabelSet(nil)
	if err != nil {
		t.Fatal(err)
	}
	if emptyID != 0 || len(b.sourceLabelSets) != 0 || len(b.sourceLabels) != 0 {
		t.Fatalf("empty set = id %d, %d sets, %d labels; want 0/0/0", emptyID, len(b.sourceLabelSets), len(b.sourceLabels))
	}

	input := []SnapshotLabel{{Name: "source_zone", Value: "west"}, {Name: "_instance_", Value: "worker-1"}}
	firstID, err := b.internSourceLabelSet(input)
	if err != nil {
		t.Fatal(err)
	}
	input[0].Value = "mutated"
	secondID, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "_instance_", Value: "worker-1"}, {Name: "source_zone", Value: "west"}})
	if err != nil {
		t.Fatal(err)
	}
	if firstID != 1 || secondID != firstID {
		t.Fatalf("interned IDs = %d and %d, want 1 and 1", firstID, secondID)
	}
	if len(b.sourceLabelSets) != 1 || len(b.sourceLabels) != 2 {
		t.Fatalf("interned backing = %d sets and %d labels, want 1 and 2", len(b.sourceLabelSets), len(b.sourceLabels))
	}
	want := []snapshotLabel{{Name: "_instance_", Value: "worker-1"}, {Name: "source_zone", Value: "west"}}
	if !reflect.DeepEqual(b.sourceLabels, want) {
		t.Fatalf("source labels = %#v, want sorted copied %#v", b.sourceLabels, want)
	}
}

func TestSnapshotBuilderValidatesSourceLabelSets(t *testing.T) {
	for _, name := range []string{"_instance_", "instance", "_target_", "custom"} {
		t.Run("allows_"+name, func(t *testing.T) {
			b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
			if _, err := b.internSourceLabelSet([]SnapshotLabel{{Name: name, Value: "value"}}); err != nil {
				t.Fatalf("intern allowed source label %q: %v", name, err)
			}
		})
	}

	tests := []struct {
		name   string
		labels []SnapshotLabel
		want   error
	}{
		{name: "metric name", labels: []SnapshotLabel{{Name: "__name__", Value: "value"}}, want: ErrLabelConflict},
		{name: "histogram bucket", labels: []SnapshotLabel{{Name: "le", Value: "value"}}, want: ErrLabelConflict},
		{name: "summary quantile", labels: []SnapshotLabel{{Name: "quantile", Value: "value"}}, want: ErrLabelConflict},
		{name: "invalid name", labels: []SnapshotLabel{{Name: "bad-name", Value: "value"}}, want: ErrInvalidLabels},
		{name: "invalid utf8", labels: []SnapshotLabel{{Name: "source", Value: string([]byte{0xff})}}, want: ErrInvalidLabels},
		{name: "duplicate", labels: []SnapshotLabel{{Name: "source", Value: "a"}, {Name: "source", Value: "b"}}, want: ErrLabelConflict},
		{name: "common conflict", labels: []SnapshotLabel{{Name: "zone", Value: "west"}}, want: ErrLabelConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestSnapshotBuilder(t)
			if _, err := b.internSourceLabelSet(tt.labels); !errors.Is(err, tt.want) {
				t.Fatalf("intern error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestSourceSnapshotAppenderAppliesCombinedLabelLimitsAndConflicts(t *testing.T) {
	var _ SnapshotAppender = sourceSnapshotAppender{}
	var _ snapshotPairAppender = sourceSnapshotAppender{}
	var _ snapshotCapacityAppender = sourceSnapshotAppender{}

	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = []SnapshotLabel{{Name: "zone", Value: "west"}}
		config.maxLabels = 3
		config.maxLabelBytes = len("zone") + len("west") + len("source") + len("worker-1") + len("route") + len("a")
	})
	id, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "source", Value: "worker-1"}})
	if err != nil {
		t.Fatal(err)
	}
	appender := sourceSnapshotAppender{builder: b, sourceLabelSetID: id}
	if err := appender.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "source", Value: "business"}}); !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("source/business conflict error = %v, want ErrLabelConflict", err)
	}
	if err := appender.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "route", Value: "a"}}); err != nil {
		t.Fatalf("combined labels at limits rejected: %v", err)
	}
	if err := appender.AppendScalar("value", Gauge, 2, []SnapshotLabel{{Name: "route", Value: "b"}, {Name: "status", Value: "ok"}}); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("combined label count error = %v, want ErrSnapshotLimit", err)
	}

	tooSmall := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = []SnapshotLabel{{Name: "zone", Value: "west"}}
		config.maxLabels = 1
	})
	if _, err := tooSmall.internSourceLabelSet([]SnapshotLabel{{Name: "source", Value: "worker-1"}}); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("common plus source intern error = %v, want ErrSnapshotLimit", err)
	}
}

func TestSnapshotBuilderSourceLabelInternerUsesExactCollisionComparison(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
	b.hashSourceLabelSet = func([]snapshotLabel) uint64 { return 11 }

	first, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "source", Value: "first"}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "source", Value: "second"}})
	if err != nil {
		t.Fatal(err)
	}
	again, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "source", Value: "first"}})
	if err != nil {
		t.Fatal(err)
	}
	if first != 1 || second != 2 || again != first {
		t.Fatalf("collision IDs = %d, %d, %d; want 1, 2, 1", first, second, again)
	}
}

func TestSnapshotBuilderDetectsDuplicateAcrossSourceBusinessSegmentation(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
	b.hashSeries = func(string, []snapshotLabel) uint64 { return 7 }
	leftID, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "alpha", Value: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	rightID, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "beta", Value: "2"}})
	if err != nil {
		t.Fatal(err)
	}
	differentID, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "gamma", Value: "3"}})
	if err != nil {
		t.Fatal(err)
	}

	if err := (sourceSnapshotAppender{builder: b, sourceLabelSetID: leftID}).AppendScalar(
		"value", Gauge, 1, []SnapshotLabel{{Name: "beta", Value: "2"}},
	); err != nil {
		t.Fatal(err)
	}
	if err := (sourceSnapshotAppender{builder: b, sourceLabelSetID: rightID}).AppendScalar(
		"value", Gauge, 2, []SnapshotLabel{{Name: "alpha", Value: "1"}},
	); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("cross-segment duplicate error = %v, want ErrDuplicateSeries", err)
	}
	if err := (sourceSnapshotAppender{builder: b, sourceLabelSetID: differentID}).AppendScalar(
		"value", Gauge, 3, []SnapshotLabel{{Name: "alpha", Value: "1"}},
	); err != nil {
		t.Fatalf("different complete labels rejected under forced collision: %v", err)
	}
}

func TestSnapshotBuilderDefaultHashDetectsDuplicateAcrossSourceBusinessSegmentation(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
	leftID, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "alpha", Value: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	rightID, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "beta", Value: "2"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := (sourceSnapshotAppender{builder: b, sourceLabelSetID: leftID}).AppendScalar(
		"value", Gauge, 1, []SnapshotLabel{{Name: "beta", Value: "2"}},
	); err != nil {
		t.Fatal(err)
	}
	if err := (sourceSnapshotAppender{builder: b, sourceLabelSetID: rightID}).AppendScalar(
		"value", Gauge, 2, []SnapshotLabel{{Name: "alpha", Value: "1"}},
	); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("default merged hash duplicate error = %v, want ErrDuplicateSeries", err)
	}
}

func TestSnapshotBuilderDefaultHashMatchesPlainAndSourceSegmentationWithCommonLabels(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = []SnapshotLabel{{Name: "zone", Value: "west"}}
	})
	if err := b.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "source", Value: "worker-1"}}); err != nil {
		t.Fatal(err)
	}
	sourceID, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "source", Value: "worker-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := (sourceSnapshotAppender{builder: b, sourceLabelSetID: sourceID}).AppendScalar("value", Gauge, 2, nil); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("plain/source segmented duplicate error = %v, want ErrDuplicateSeries", err)
	}
}

func TestSnapshotBuilderSortsByMergedSourceAndBusinessLabels(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = []SnapshotLabel{{Name: "middle", Value: "common"}}
	})
	firstSource, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "zulu", Value: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	secondSource, err := b.internSourceLabelSet([]SnapshotLabel{{Name: "alpha", Value: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := (sourceSnapshotAppender{builder: b, sourceLabelSetID: firstSource}).AppendScalar(
		"value", Gauge, 1, []SnapshotLabel{{Name: "alpha", Value: "2"}},
	); err != nil {
		t.Fatal(err)
	}
	if err := (sourceSnapshotAppender{builder: b, sourceLabelSetID: secondSource}).AppendScalar(
		"value", Gauge, 2, []SnapshotLabel{{Name: "zulu", Value: "2"}},
	); err != nil {
		t.Fatal(err)
	}

	built, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if got := []float64{built.Samples[0].Value, built.Samples[1].Value}; !reflect.DeepEqual(got, []float64{2, 1}) {
		t.Fatalf("sample order = %v, want merged-label order [2 1]", got)
	}
	if len(built.SourceLabelSets) != 2 || len(built.SourceLabels) != 2 {
		t.Fatalf("published source backing = %d sets/%d labels, want 2/2", len(built.SourceLabelSets), len(built.SourceLabels))
	}
	for _, sample := range built.Samples {
		if sample.SourceLabelSetID == 0 {
			t.Fatalf("published sample lost source label set ID: %#v", sample)
		}
	}
	for _, label := range built.SourceLabels {
		if !stringAliasesSnapshotArena(label.Name, built.labelArena) || !stringAliasesSnapshotArena(label.Value, built.labelArena) {
			t.Fatalf("source label %#v does not alias compact snapshot arena", label)
		}
	}
}

func stringAliasesSnapshotArena(value, arena string) bool {
	if value == "" {
		return true
	}
	if arena == "" {
		return false
	}
	valueStart := uintptr(unsafe.Pointer(unsafe.StringData(value)))
	arenaStart := uintptr(unsafe.Pointer(unsafe.StringData(arena)))
	return valueStart >= arenaStart && valueStart+uintptr(len(value)) <= arenaStart+uintptr(len(arena))
}

func TestSnapshotBuilderPlansFirstCollisionBacking(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = 1 << 20
	})
	b.hashSeries = func(string, []snapshotLabel) uint64 { return 7 }
	if err := b.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "route", Value: "/a"}}); err != nil {
		t.Fatal(err)
	}
	if b.collisionSeries != nil || b.collisionIndexCapacity != 0 {
		t.Fatalf("primary series allocated collision backing: map=%v capacity=%d", b.collisionSeries, b.collisionIndexCapacity)
	}
	if err := b.AppendScalar("value", Gauge, 2, []SnapshotLabel{{Name: "route", Value: "/b"}}); err != nil {
		t.Fatal(err)
	}
	if b.collisionIndexCapacity != 1 || len(b.collisionSeries) != 1 {
		t.Fatalf("first collision index = len %d capacity %d, want 1/1", len(b.collisionSeries), b.collisionIndexCapacity)
	}
	if refs := b.collisionSeries[7]; len(refs) != 1 || cap(refs) != 1 {
		t.Fatalf("first collision bucket = len %d capacity %d, want 1/1", len(refs), cap(refs))
	}
}

func TestSnapshotBuilderGrowsCollisionBucketsGeometrically(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = 1 << 20
	})
	b.hashSeries = func(string, []snapshotLabel) uint64 { return 7 }
	for i := 0; i < 10; i++ {
		if err := b.AppendScalar("value", Gauge, float64(i), []SnapshotLabel{{Name: "series", Value: strconv.Itoa(i)}}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		collisionCount := i
		if collisionCount == 0 {
			continue
		}
		wantCapacity := 1
		for wantCapacity < collisionCount {
			wantCapacity *= 2
		}
		refs := b.collisionSeries[7]
		if len(refs) != collisionCount || cap(refs) != wantCapacity {
			t.Fatalf("after append %d collision bucket = len %d capacity %d, want %d/%d", i, len(refs), cap(refs), collisionCount, wantCapacity)
		}
	}
}

func TestSnapshotBuilderRejectsCollisionGrowthAtomicallyBeforeAllocation(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
	if err := b.reserveSnapshotCapacity(snapshotCapacityHint{
		sampleCount:         8,
		labelCount:          8,
		labelDataBytes:      48,
		maxSampleLabels:     1,
		maxSampleLabelBytes: 6,
	}); err != nil {
		t.Fatal(err)
	}
	b.hashSeries = func(string, []snapshotLabel) uint64 { return 7 }
	for _, value := range []string{"a", "b"} {
		if err := b.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "route", Value: value}}); err != nil {
			t.Fatal(err)
		}
	}
	originalEstimate := b.estimatedBytes
	originalLabels := append([]snapshotLabel(nil), b.labels...)
	originalSamples := append([]builderSample(nil), b.samples...)
	originalFamilies := append([]builderFamily(nil), b.families...)
	originalSeries := len(b.series)
	originalCollisionCapacity := b.collisionIndexCapacity
	originalCollisionRefs := append([]seriesRef(nil), b.collisionSeries[7]...)
	originalCollisionPointer := unsafe.SliceData(b.collisionSeries[7])
	currentOwned, err := b.currentOwnedBackingBytes()
	if err != nil {
		t.Fatal(err)
	}
	nextLogicalBytes := snapshotSampleEstimate + snapshotLabelEstimate + int64(len("route")) + 1
	b.maxBytes = b.estimatedBytes + nextLogicalBytes + currentOwned

	err = b.AppendScalar("value", Gauge, 2, []SnapshotLabel{{Name: "route", Value: "c"}})
	if !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("collision growth error = %v, want ErrSnapshotLimit", err)
	}
	if b.estimatedBytes != originalEstimate || !reflect.DeepEqual(b.labels, originalLabels) ||
		!reflect.DeepEqual(b.samples, originalSamples) || !reflect.DeepEqual(b.families, originalFamilies) ||
		len(b.series) != originalSeries || b.collisionIndexCapacity != originalCollisionCapacity ||
		!reflect.DeepEqual(b.collisionSeries[7], originalCollisionRefs) || unsafe.SliceData(b.collisionSeries[7]) != originalCollisionPointer {
		t.Fatalf("rejected collision growth changed builder: estimate=%d labels=%#v samples=%#v families=%#v series=%d collision=%#v/%d",
			b.estimatedBytes, b.labels, b.samples, b.families, len(b.series), b.collisionSeries[7], b.collisionIndexCapacity)
	}
}

func TestSnapshotBuilderAcceptedCollisionPeakStaysWithinBudget(t *testing.T) {
	const (
		series = 1_024
		budget = int64(2 << 20)
	)
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = budget
	})
	if err := b.reserveSnapshotCapacity(snapshotCapacityHint{
		sampleCount:         series,
		labelCount:          series,
		labelDataBytes:      16 * series,
		maxSampleLabels:     1,
		maxSampleLabelBytes: 16,
	}); err != nil {
		t.Fatal(err)
	}
	b.hashSeries = func(string, []snapshotLabel) uint64 { return 7 }

	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < series; i++ {
		if err := b.AppendScalar("value", Gauge, float64(i), []SnapshotLabel{{Name: "series", Value: strconv.Itoa(i)}}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	runtime.ReadMemStats(&after)
	if allocated := int64(after.TotalAlloc - before.TotalAlloc); allocated > budget {
		t.Fatalf("accepted collision construction allocated %d bytes under %d-byte budget", allocated, budget)
	}
	if refs := b.collisionSeries[7]; len(refs) != series-1 || cap(refs) != series {
		t.Fatalf("accepted collision bucket = len %d capacity %d, want %d/%d", len(refs), cap(refs), series-1, series)
	}
	if b.collisionIndexCapacity != 1 || b.collisionBucketCapacity != series {
		t.Fatalf("accepted collision tracked capacities = index %d buckets %d, want 1/%d", b.collisionIndexCapacity, b.collisionBucketCapacity, series)
	}
	runtime.KeepAlive(b)
}

func TestSnapshotBuilderInternsFamilyNameOnce(t *testing.T) {
	const sampleCount = 256
	metricName := "metric_" + strings.Repeat("x", 8<<10)
	qualifiedName := "app_test_" + metricName
	perSample := snapshotSampleEstimate + snapshotLabelEstimate + int64(len("series")) + int64(len(strconv.Itoa(sampleCount)))
	logicalBudget := snapshotBaseEstimate + snapshotFamilyEstimate + int64(len(qualifiedName)) + sampleCount*perSample
	const constructionBudget = int64(1 << 20)
	b := newTestSnapshotBuilder(t, func(c *snapshotBuildConfig) {
		c.commonLabels = nil
		c.maxBytes = constructionBudget
	})

	for i := 0; i < sampleCount; i++ {
		if err := b.AppendScalar(metricName, Gauge, float64(i), []SnapshotLabel{{Name: "series", Value: strconv.Itoa(i)}}); err != nil {
			t.Fatalf("append %d under one-name budget: %v", i, err)
		}
	}
	if len(b.families) != 1 || len(b.familyIDs) != 1 || len(b.canonicalFamilyIDs) != 1 {
		t.Fatalf("family intern state = %d families, %d structured IDs, %d canonical IDs; want 1/1/1",
			len(b.families), len(b.familyIDs), len(b.canonicalFamilyIDs))
	}
	if got := retainedBuilderFamilyNameBackings(b); got != 1 {
		t.Fatalf("builder retained %d distinct family-name backings for one family, want 1", got)
	}
	if b.estimatedBytes > logicalBudget {
		t.Fatalf("estimated bytes = %d, logical budget = %d", b.estimatedBytes, logicalBudget)
	}
	if _, retained := reflect.TypeOf(builderSample{}).FieldByName("metricType"); retained {
		t.Fatal("builderSample retains a per-series metric type; want type interned only in builderFamily")
	}
}

func retainedBuilderFamilyNameBackings(b *snapshotBuilder) int {
	backings := make(map[uintptr]struct{})
	addString := func(value string) {
		if value != "" {
			backings[uintptr(unsafe.Pointer(unsafe.StringData(value)))] = struct{}{}
		}
	}
	addStringField := func(value reflect.Value, fieldName string) {
		field := value.FieldByName(fieldName)
		if !field.IsValid() || field.Kind() != reflect.String || field.Len() == 0 {
			return
		}
		addString(field.String())
	}
	familyStore := reflect.ValueOf(b).Elem().FieldByName("families")
	switch familyStore.Kind() {
	case reflect.Map:
		for _, key := range familyStore.MapKeys() {
			if key.Kind() == reflect.String {
				addString(key.String())
			}
		}
	case reflect.Slice:
		for i := 0; i < familyStore.Len(); i++ {
			addStringField(familyStore.Index(i), "name")
		}
	}
	for _, sample := range b.samples {
		addStringField(reflect.ValueOf(sample), "familyName")
	}
	for _, ref := range b.series {
		addStringField(reflect.ValueOf(ref), "name")
	}
	for _, refs := range b.collisionSeries {
		for _, ref := range refs {
			addStringField(reflect.ValueOf(ref), "name")
		}
	}
	for name := range b.canonicalFamilyIDs {
		addString(name)
	}
	return len(backings)
}

func TestSnapshotBuilderCanonicalAliasDoesNotCacheStructuredAlias(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.namespace = "a"
		config.subsystem = "b_c"
		config.commonLabels = nil
	})
	if err := b.AppendScalar("d", Counter, 1, []SnapshotLabel{{Name: "kind", Value: "local"}}); err != nil {
		t.Fatal(err)
	}
	aliasKey := snapshotFamilyIndexKey{namespace: "a_b", subsystem: "c", name: "d"}
	if err := b.appendOwnedScalarWithSourceLabelSet("a_b_c_d", aliasKey, Counter, 2,
		[]SnapshotLabel{{Name: "kind", Value: "provider"}}, 0, false); err != nil {
		t.Fatal(err)
	}
	if len(b.families) != 1 || len(b.familyIDs) != 1 || len(b.canonicalFamilyIDs) != 1 {
		t.Fatalf("alias indexes = %d families/%d structured/%d canonical, want 1/1/1",
			len(b.families), len(b.familyIDs), len(b.canonicalFamilyIDs))
	}
	if _, cached := b.familyIDs[aliasKey]; cached {
		t.Fatal("canonical alias was cached in the structured family index")
	}
}

func TestSnapshotBuilderRejectsFamilyTypeConflictAndSummary(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	if err := b.AppendScalar("value", Gauge, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("value", Counter, 2, []SnapshotLabel{{Name: "kind", Value: "other"}}); !errors.Is(err, ErrMetricTypeConflict) {
		t.Fatalf("type conflict error = %v, want ErrMetricTypeConflict", err)
	}
	if err := b.AppendScalar("summary", Summary, 1, nil); !errors.Is(err, ErrUnsupportedSummary) {
		t.Fatalf("summary error = %v, want ErrUnsupportedSummary", err)
	}
	if err := b.AppendScalar("histogram", Histogram, 1, nil); !errors.Is(err, ErrMalformedHistogram) {
		t.Fatalf("flat histogram error = %v, want ErrMalformedHistogram", err)
	}
}

func TestSnapshotBuilderRejectsHistogramDerivedFamilyConflicts(t *testing.T) {
	for _, suffix := range []string{"bucket", "sum", "count"} {
		for _, explicitType := range []MetricType{Gauge, Histogram} {
			for _, histogramFirst := range []bool{false, true} {
				name := fmt.Sprintf("%s_explicit_%d_histogram_first_%t", suffix, explicitType, histogramFirst)
				t.Run(name, func(t *testing.T) {
					b := newTestSnapshotBuilder(t)
					appendFamily := func(family string, metricType MetricType) error {
						if metricType == Histogram {
							return b.AppendHistogram(family, testClassicHistogram(1, false), nil)
						}
						return b.AppendScalar(family, metricType, 1, nil)
					}

					firstName, firstType := "latency_"+suffix, explicitType
					secondName, secondType := "latency", Histogram
					if histogramFirst {
						firstName, firstType, secondName, secondType = secondName, secondType, firstName, firstType
					}
					if err := appendFamily(firstName, firstType); err != nil {
						t.Fatalf("first Append(%q, %d) error = %v", firstName, firstType, err)
					}
					if err := appendFamily(secondName, secondType); !errors.Is(err, ErrMetricTypeConflict) {
						t.Fatalf("second Append(%q, %d) error = %v, want ErrMetricTypeConflict", secondName, secondType, err)
					}
					built, err := b.Finish()
					if err != nil {
						t.Fatal(err)
					}
					if got := len(built.Families); got != 1 {
						t.Fatalf("families after rejected append = %d, want 1", got)
					}
				})
			}
		}
	}
}

func TestSnapshotBuilderRejectsInvalidNamesAndLabels(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*snapshotBuildConfig)
		metric string
		labels []SnapshotLabel
		want   error
	}{
		{name: "raw metric", metric: "bad-name", want: ErrInvalidMetricName},
		{name: "final metric", mutate: func(c *snapshotBuildConfig) { c.namespace = "bad-namespace" }, metric: "value", want: ErrInvalidMetricName},
		{name: "label name", metric: "value", labels: []SnapshotLabel{{Name: "bad-name", Value: "x"}}, want: ErrInvalidLabels},
		{name: "label utf8", metric: "value", labels: []SnapshotLabel{{Name: "route", Value: string([]byte{0xff})}}, want: ErrInvalidLabels},
		{name: "duplicate label", metric: "value", labels: []SnapshotLabel{{Name: "route", Value: "a"}, {Name: "route", Value: "b"}}, want: ErrLabelConflict},
		{name: "common collision", metric: "value", labels: []SnapshotLabel{{Name: "zone", Value: "east"}}, want: ErrLabelConflict},
	}
	for _, reserved := range []string{"__name__", "_instance_", "instance", "_target_", "le", "quantile"} {
		tests = append(tests, struct {
			name   string
			mutate func(*snapshotBuildConfig)
			metric string
			labels []SnapshotLabel
			want   error
		}{name: "reserved " + reserved, metric: "value", labels: []SnapshotLabel{{Name: reserved, Value: "x"}}, want: ErrLabelConflict})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestSnapshotBuilder(t, func(c *snapshotBuildConfig) {
				if tt.mutate != nil {
					tt.mutate(c)
				}
			})
			if err := b.AppendScalar(tt.metric, Gauge, 1, tt.labels); !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestSnapshotBuilderRejectsInvalidCommonLabels(t *testing.T) {
	for _, labels := range [][]SnapshotLabel{
		{{Name: "bad-name", Value: "x"}},
		{{Name: "zone", Value: string([]byte{0xff})}},
		{{Name: "zone", Value: "a"}, {Name: "zone", Value: "b"}},
	} {
		_, err := newSnapshotBuilder(snapshotBuildConfig{namespace: "app", subsystem: "test", commonLabels: labels})
		if err == nil {
			t.Fatalf("common labels %#v accepted", labels)
		}
	}
}

func TestSnapshotBuilderRejectsCommonLabelsBeforeCopying(t *testing.T) {
	labels := make([]SnapshotLabel, 1024)
	for i := range labels {
		labels[i] = SnapshotLabel{Name: "label_" + strconv.Itoa(i), Value: "value"}
	}
	config := snapshotBuildConfig{
		namespace:    "app",
		subsystem:    "test",
		commonLabels: labels,
		maxBytes:     snapshotBaseEstimate,
	}

	var builder *snapshotBuilder
	var err error
	allocs, measured := measuredAllocsPerRun(5, func() {
		builder, err = newSnapshotBuilder(config)
	})
	if builder != nil || !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("builder=%v error=%v, want nil ErrSnapshotLimit", builder, err)
	}
	if measured && allocs > 8 {
		t.Fatalf("oversized common-label rejection allocated %.0f objects, want at most 8 without per-label clones", allocs)
	}
	t.Logf("oversized 1024-label rejection allocations: %.0f", allocs)

	for _, tt := range []struct {
		name          string
		labels        []SnapshotLabel
		maxLabels     int
		maxLabelBytes int
	}{
		{name: "count", labels: []SnapshotLabel{{Name: "a", Value: "b"}, {Name: "c", Value: "d"}}, maxLabels: 1},
		{name: "bytes", labels: []SnapshotLabel{{Name: "a", Value: "bc"}}, maxLabelBytes: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			builder, err := newSnapshotBuilder(snapshotBuildConfig{
				namespace:     "app",
				subsystem:     "test",
				commonLabels:  tt.labels,
				maxLabels:     tt.maxLabels,
				maxLabelBytes: tt.maxLabelBytes,
			})
			if builder != nil || !errors.Is(err, ErrSnapshotLimit) {
				t.Fatalf("builder=%v error=%v, want nil ErrSnapshotLimit", builder, err)
			}
		})
	}
}

func TestSnapshotBuilderRejectsCommonLabelConstructionPeakBeforeAllocation(t *testing.T) {
	const (
		labelCount = 4_000
		budget     = int64(1 << 20)
	)
	labels := make([]SnapshotLabel, labelCount)
	logicalBytes := snapshotBaseEstimate
	for i := range labels {
		labels[i] = SnapshotLabel{Name: "label_" + strconv.Itoa(i), Value: "value"}
		logicalBytes += snapshotLabelEstimate + int64(len(labels[i].Name)+len(labels[i].Value))
	}
	if logicalBytes >= budget {
		t.Fatalf("test logical bytes = %d, want below construction budget %d", logicalBytes, budget)
	}
	config := snapshotBuildConfig{
		namespace:    "app",
		subsystem:    "test",
		commonLabels: labels,
		maxBytes:     budget,
	}

	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	builder, err := newSnapshotBuilder(config)
	runtime.ReadMemStats(&after)
	if builder != nil || !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("builder returned=%t error=%v, want nil ErrSnapshotLimit for construction peak", builder != nil, err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<10 {
		t.Fatalf("rejected common-label construction allocated %d bytes, want at most %d", allocated, uint64(64<<10))
	}
	runtime.KeepAlive(labels)
}

func TestSnapshotBuilderEnforcesFullLabelLimits(t *testing.T) {
	tests := []struct {
		name          string
		pairs         bool
		maxLabels     int
		maxLabelBytes int
		want          error
	}{
		{name: "public exact count", maxLabels: 2},
		{name: "public count one over", maxLabels: 1, want: ErrSnapshotLimit},
		{name: "public exact bytes", maxLabelBytes: 5},
		{name: "public bytes one over", maxLabelBytes: 4, want: ErrSnapshotLimit},
		{name: "pairs exact count", pairs: true, maxLabels: 2},
		{name: "pairs count one over", pairs: true, maxLabels: 1, want: ErrSnapshotLimit},
		{name: "pairs exact bytes", pairs: true, maxLabelBytes: 5},
		{name: "pairs bytes one over", pairs: true, maxLabelBytes: 4, want: ErrSnapshotLimit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
				config.commonLabels = []SnapshotLabel{{Name: "c", Value: "v"}}
				configureSnapshotLabelLimits(config, tt.maxLabels, tt.maxLabelBytes)
			})
			var err error
			if tt.pairs {
				err = b.appendScalarPairs("value", Gauge, 1, []string{"a", "bc"})
			} else {
				err = b.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "a", Value: "bc"}})
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			wantSamples := 1
			if tt.want != nil {
				wantSamples = 0
			}
			if len(b.samples) != wantSamples {
				t.Fatalf("samples = %d, want %d", len(b.samples), wantSamples)
			}
		})
	}
}

func TestSnapshotBuilderLimitIsAtomic(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	if err := b.AppendScalar("kept", Gauge, 1, nil); err != nil {
		t.Fatal(err)
	}
	constructionBudget := b.maxBytes
	b.maxBytes = b.estimatedBytes + 1
	if err := b.AppendScalar("rejected", Gauge, 2, []SnapshotLabel{{Name: "large", Value: "a large value"}}); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("limit error = %v, want ErrSnapshotLimit", err)
	}
	// The reduced limit proves logical rejection; restore the construction
	// budget before Finish accounts for already-owned backing.
	b.maxBytes = constructionBudget
	s, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Families) != 1 || len(s.Samples) != 1 || s.Families[0].Name != "app_test_kept" {
		t.Fatalf("partial rejected series remained: families=%#v samples=%#v", s.Families, s.Samples)
	}
}

func TestSnapshotBuilderDuplicatePairRollbackRestoresLabelBacking(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	pairs := []string{"route", "/v1"}
	if err := b.appendScalarPairs("requests", Counter, 1, pairs); err != nil {
		t.Fatal(err)
	}
	b.labels = b.labels[:len(b.labels):len(b.labels)]
	originalLabels := b.labels
	originalPointer := unsafe.SliceData(b.labels)
	originalEstimate := b.estimatedBytes
	originalSamples := len(b.samples)
	originalFamilies := len(b.families)
	originalSeries := len(b.series)
	originalCollisions := len(b.collisionSeries)

	if err := b.appendScalarPairs("requests", Counter, 2, pairs); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("duplicate error = %v, want ErrDuplicateSeries", err)
	}
	if len(b.labels) != len(originalLabels) || cap(b.labels) != cap(originalLabels) || unsafe.SliceData(b.labels) != originalPointer {
		t.Fatalf("label header after rollback = len %d cap %d ptr %p, want len %d cap %d ptr %p", len(b.labels), cap(b.labels), unsafe.SliceData(b.labels), len(originalLabels), cap(originalLabels), originalPointer)
	}
	if !reflect.DeepEqual(b.labels, originalLabels) {
		t.Fatalf("labels after rollback = %#v, want %#v", b.labels, originalLabels)
	}
	if b.estimatedBytes != originalEstimate || len(b.samples) != originalSamples || len(b.families) != originalFamilies || len(b.series) != originalSeries || len(b.collisionSeries) != originalCollisions {
		t.Fatalf("duplicate rollback changed state: estimate=%d samples=%d families=%d series=%d collisions=%d", b.estimatedBytes, len(b.samples), len(b.families), len(b.series), len(b.collisionSeries))
	}
}

func TestSnapshotBuilderDuplicatePublicRollbackRestoresLabelBacking(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	labels := []SnapshotLabel{{Name: "route", Value: "/v1"}}
	if err := b.AppendScalar("requests", Counter, 1, labels); err != nil {
		t.Fatal(err)
	}
	b.labels = b.labels[:len(b.labels):len(b.labels)]
	originalLabels := b.labels
	originalPointer := unsafe.SliceData(b.labels)
	originalEstimate := b.estimatedBytes

	if err := b.AppendScalar("requests", Counter, 2, labels); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("duplicate error = %v, want ErrDuplicateSeries", err)
	}
	if len(b.labels) != len(originalLabels) || cap(b.labels) != cap(originalLabels) || unsafe.SliceData(b.labels) != originalPointer {
		t.Fatalf("label header after rollback = len %d cap %d ptr %p, want len %d cap %d ptr %p", len(b.labels), cap(b.labels), unsafe.SliceData(b.labels), len(originalLabels), cap(originalLabels), originalPointer)
	}
	if !reflect.DeepEqual(b.labels, originalLabels) || b.estimatedBytes != originalEstimate || len(b.samples) != 1 || len(b.families) != 1 || len(b.series) != 1 {
		t.Fatalf("duplicate rollback changed builder: labels=%#v estimate=%d samples=%d families=%d series=%d", b.labels, b.estimatedBytes, len(b.samples), len(b.families), len(b.series))
	}
}

func TestSnapshotBuilderLogicalEstimateBoundaries(t *testing.T) {
	conservativeBase := snapshotBaseEstimate
	const constructionBudget = int64(1 << 20)
	config := snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 123),
		namespace:  "app",
		subsystem:  "test",
	}

	config.maxBytes = conservativeBase - 1
	if b, err := newSnapshotBuilder(config); b != nil || !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("below-base builder=%v error=%v, want nil ErrSnapshotLimit", b, err)
	}

	config.maxBytes = constructionBudget
	b, err := newSnapshotBuilder(config)
	if err != nil {
		t.Fatalf("builder for exact-base logical estimate rejected: %v", err)
	}
	if b.estimatedBytes != conservativeBase {
		t.Fatalf("empty builder estimate = %d, want exact logical base %d", b.estimatedBytes, conservativeBase)
	}
	empty, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if empty.EstimatedBytes != conservativeBase || len(empty.Families) != 0 || len(empty.Samples) != 0 || len(empty.Labels) != 0 {
		t.Fatalf("empty snapshot=%#v, want %d estimated bytes and no appended state", empty, conservativeBase)
	}

	firstCharge := snapshotFamilyEstimate + int64(len("app_test_value")) + snapshotSampleEstimate
	config.maxBytes = conservativeBase + firstCharge - 1
	b, err = newSnapshotBuilder(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("value", Gauge, 1, nil); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("below-first-boundary error=%v, want ErrSnapshotLimit", err)
	}
	if b.estimatedBytes != conservativeBase || len(b.families) != 0 || len(b.samples) != 0 || len(b.labels) != 0 || len(b.series) != 0 {
		t.Fatalf("rejected append changed builder: estimate=%d families=%#v samples=%#v labels=%#v series=%#v", b.estimatedBytes, b.families, b.samples, b.labels, b.series)
	}

	config.maxBytes = constructionBudget
	b, err = newSnapshotBuilder(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("value", Gauge, 1, nil); err != nil {
		t.Fatalf("exact-first-boundary append rejected: %v", err)
	}
	first, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	wantEstimate := conservativeBase + firstCharge
	if first.EstimatedBytes != wantEstimate || len(first.Families) != 1 || len(first.Samples) != 1 {
		t.Fatalf("first snapshot=%#v, want one sample at logical estimate %d", first, wantEstimate)
	}
}

func TestSnapshotBuilderRejectsHugeMetricNameBeforeQualifiedNameAllocation(t *testing.T) {
	const budget = int64(1 << 20)
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = budget
	})
	metricName := "metric_" + strings.Repeat("x", 8<<20)

	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := b.AppendScalar(metricName, Gauge, 1, nil)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("append error = %v, want ErrSnapshotLimit", err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<10 {
		t.Fatalf("huge-name rejection allocated %d bytes, want at most %d before qualified-name copy", allocated, uint64(64<<10))
	}
	runtime.KeepAlive(metricName)
}

func TestSnapshotBuilderEnforcesUint16FullLabelCount(t *testing.T) {
	labelPairs := make([]string, 0, 2*math.MaxUint16)
	for i := 0; i < math.MaxUint16; i++ {
		labelPairs = append(labelPairs, "label_"+strconv.Itoa(i), "x")
	}

	exact := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
	if err := exact.appendScalarPairs("value", Gauge, 1, labelPairs); err != nil {
		t.Fatalf("exact uint16 label count rejected: %v", err)
	}
	if got := len(exact.labels); got != math.MaxUint16 {
		t.Fatalf("stored labels = %d, want %d", got, math.MaxUint16)
	}

	over := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = []SnapshotLabel{{Name: "common", Value: "x"}}
	})
	if err := over.appendScalarPairs("value", Gauge, 1, labelPairs); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("one-over uint16 error = %v, want ErrSnapshotLimit", err)
	}
	if len(over.labels) != 0 || len(over.samples) != 0 || len(over.families) != 0 {
		t.Fatalf("one-over append changed builder: labels=%d samples=%d families=%d", len(over.labels), len(over.samples), len(over.families))
	}
}

func TestSnapshotBuilderCopiesInputsAndRejectsUseAfterFinish(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	labels := []SnapshotLabel{{Name: "route", Value: "/v1"}}
	count, sum, cumulative, bound := uint64(2), 3.5, uint64(1), 1.0
	histogram := &dto.Histogram{
		SampleCount: &count,
		SampleSum:   &sum,
		Bucket: []*dto.Bucket{{
			CumulativeCount: &cumulative,
			UpperBound:      &bound,
		}},
	}
	if err := b.AppendHistogram("latency", histogram, labels); err != nil {
		t.Fatal(err)
	}
	labels[0].Value = "mutated"
	*histogram.SampleCount = 99
	*histogram.Bucket[0].UpperBound = 99

	pairs := []string{"room", "lab"}
	if err := b.appendScalarPairs("temperature", Gauge, 21.5, pairs); err != nil {
		t.Fatal(err)
	}
	pairs[1] = "mutated"

	s, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Samples[0].Histogram.GetSampleCount(); got != 2 {
		t.Fatalf("histogram count = %d, want copied value 2", got)
	}
	if got := s.Samples[0].Histogram.Bucket[0].GetUpperBound(); got != 1 {
		t.Fatalf("histogram bound = %v, want copied value 1", got)
	}
	if got := sampleLabels(s, s.Samples[0])[0].Value; got != "/v1" {
		t.Fatalf("histogram label = %q, want /v1", got)
	}
	if got := sampleLabels(s, s.Samples[1])[0].Value; got != "lab" {
		t.Fatalf("pair label = %q, want lab", got)
	}
	if _, err := b.Finish(); !errors.Is(err, ErrSnapshotFinished) {
		t.Fatalf("second Finish error = %v, want ErrSnapshotFinished", err)
	}
	if err := b.AppendScalar("late", Gauge, 1, nil); !errors.Is(err, ErrSnapshotFinished) {
		t.Fatalf("append after Finish error = %v, want ErrSnapshotFinished", err)
	}
}

func TestSnapshotBuilderCopiesValidatedStringHeadersWithoutCloning(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
	public := []SnapshotLabel{{Name: strings.Repeat("public_name", 4), Value: strings.Repeat("public_value", 4)}}
	pairs := []string{strings.Repeat("pair_name", 4), strings.Repeat("pair_value", 4)}
	if err := b.AppendScalar("public_value", Gauge, 1, public); err != nil {
		t.Fatal(err)
	}
	if err := b.appendScalarPairs("pair_value", Gauge, 2, pairs); err != nil {
		t.Fatal(err)
	}

	storedPublic := b.sampleLabels(b.samples[0])[0]
	storedPair := b.sampleLabels(b.samples[1])[0]
	if unsafe.StringData(storedPublic.Name) != unsafe.StringData(public[0].Name) ||
		unsafe.StringData(storedPublic.Value) != unsafe.StringData(public[0].Value) {
		t.Fatal("public label strings were cloned instead of header-copied")
	}
	if unsafe.StringData(storedPair.Name) != unsafe.StringData(pairs[0]) ||
		unsafe.StringData(storedPair.Value) != unsafe.StringData(pairs[1]) {
		t.Fatal("pair label strings were cloned instead of header-copied")
	}

	public[0] = SnapshotLabel{Name: "mutated", Value: "mutated"}
	pairs[0], pairs[1] = "mutated", "mutated"
	if storedPublic.Name == "mutated" || storedPublic.Value == "mutated" || storedPair.Name == "mutated" || storedPair.Value == "mutated" {
		t.Fatal("snapshot retained a caller slice or struct instead of copied string headers")
	}
}

func TestSnapshotBuilderCompactsLargeLabelBackingsIntoOwnedArena(t *testing.T) {
	result, commonBacking, sampleBacking := buildSnapshotFromLargeLabelBackings(t)
	for i := 0; i < 3; i++ {
		runtime.GC()
	}
	if commonBacking.Value() != nil || sampleBacking.Value() != nil {
		t.Fatal("published snapshot retained a large source backing through a short label substring")
	}

	arena := reflect.ValueOf(result).Elem().FieldByName("labelArena")
	if !arena.IsValid() || arena.Kind() != reflect.String {
		t.Fatal("snapshot does not explicitly own an immutable compact label arena")
	}
	if got, want := arena.Len(), len("common")+1+len("route")+1; got != want {
		t.Fatalf("compact arena bytes = %d, want %d", got, want)
	}
	if result.CommonLabels[0].Value != "c" || sampleLabels(result, result.Samples[0])[0].Value != "s" {
		t.Fatalf("snapshot labels changed after source collection: common=%#v sample=%#v", result.CommonLabels, sampleLabels(result, result.Samples[0]))
	}
	runtime.KeepAlive(result)
}

func buildSnapshotFromLargeLabelBackings(t *testing.T) (*snapshot, weak.Pointer[byte], weak.Pointer[byte]) {
	t.Helper()
	commonSource := make([]byte, 8<<20)
	sampleSource := make([]byte, 8<<20)
	commonSource[0] = 'c'
	sampleSource[0] = 's'
	commonBacking := weak.Make(unsafe.SliceData(commonSource))
	sampleBacking := weak.Make(unsafe.SliceData(sampleSource))
	commonValue := unsafe.String(unsafe.SliceData(commonSource), 1)
	sampleValue := unsafe.String(unsafe.SliceData(sampleSource), 1)

	b, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Unix(1_700_000_000, 0),
		namespace:    "app",
		subsystem:    "test",
		commonLabels: []SnapshotLabel{{Name: "common", Value: commonValue}},
		maxBytes:     1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "route", Value: sampleValue}}); err != nil {
		t.Fatal(err)
	}
	result, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return result, commonBacking, sampleBacking
}

func TestLegacySnapshotLabelAdaptersCopyHeadersWithoutCloning(t *testing.T) {
	name := strings.Repeat("legacy_name", 4)
	value := strings.Repeat("legacy_value", 4)
	values := map[string]string{name: value, "le": "1"}

	plain := snapshotLabelsFromMap(map[string]string{name: value})
	if len(plain) != 1 || unsafe.StringData(plain[0].Name) != unsafe.StringData(name) ||
		unsafe.StringData(plain[0].Value) != unsafe.StringData(value) {
		t.Fatalf("plain legacy labels cloned strings: %#v", plain)
	}
	histogram, le, hasLE := legacyHistogramLabels(values)
	if len(histogram) != 1 || le != "1" || !hasLE ||
		unsafe.StringData(histogram[0].Name) != unsafe.StringData(name) ||
		unsafe.StringData(histogram[0].Value) != unsafe.StringData(value) {
		t.Fatalf("histogram legacy labels cloned strings: labels=%#v le=%q hasLE=%v", histogram, le, hasLE)
	}

	delete(values, name)
	if histogram[0].Name != name || histogram[0].Value != value {
		t.Fatal("legacy label adapter retained the caller map instead of copied string headers")
	}
}

func TestSortSnapshotLabelsDoesNotAllocate(t *testing.T) {
	labels := []snapshotLabel{
		{Name: "status", Value: "500"},
		{Name: "method", Value: "POST"},
		{Name: "route", Value: "/v1"},
	}
	allocs, measured := measuredAllocsPerRun(100, func() {
		labels[0], labels[2] = labels[2], labels[0]
		sortSnapshotLabels(labels)
	})
	if measured && allocs != 0 {
		t.Fatalf("sorting one sample's labels allocated %.0f objects, want 0", allocs)
	}
}

func TestSnapshotBuilderFinishTransfersSampleAndLabelBacking(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
	if err := b.appendScalarPairs("z_value", Gauge, 2, []string{"route", "/z", "method", "GET"}); err != nil {
		t.Fatal(err)
	}
	if err := b.appendScalarPairs("a_value", Gauge, 1, []string{"route", "/a", "method", "POST"}); err != nil {
		t.Fatal(err)
	}
	sampleBacking := unsafe.Pointer(unsafe.SliceData(b.samples))
	labelBacking := unsafe.Pointer(unsafe.SliceData(b.labels))

	result, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if unsafe.Pointer(unsafe.SliceData(result.Samples)) != sampleBacking {
		t.Fatal("Finish copied the complete sample backing instead of transferring ownership")
	}
	if unsafe.Pointer(unsafe.SliceData(result.Labels)) != labelBacking {
		t.Fatal("Finish copied the complete label backing instead of transferring ownership")
	}
	if b.samples != nil || b.labels != nil || b.families != nil || b.familyIDs != nil || b.canonicalFamilyIDs != nil || b.series != nil ||
		b.collisionSeries != nil || b.commonNames != nil || b.hashSeries != nil {
		t.Fatal("finished builder retained snapshot or indexing state")
	}
	if got := []string{result.Families[0].Name, result.Families[1].Name}; !reflect.DeepEqual(got, []string{"app_test_a_value", "app_test_z_value"}) {
		t.Fatalf("canonical families after ownership transfer = %v", got)
	}
	for _, family := range result.Families {
		if family.SampleCount != 1 || family.SampleStart >= uint32(len(result.Samples)) {
			t.Fatalf("invalid canonical family range after ownership transfer: %#v", family)
		}
	}
}

func TestSnapshotBuilderPrivateCapacityHintRejectsBeforeAllocation(t *testing.T) {
	tests := []struct {
		name              string
		mutate            func(*snapshotBuildConfig)
		operationMaxBytes int64
		hint              snapshotCapacityHint
	}{
		{
			name: "negative",
			hint: snapshotCapacityHint{sampleCount: -1},
		},
		{
			name: "negative family count",
			hint: snapshotCapacityHint{sampleCount: 1, familyCount: -1},
		},
		{
			name: "families exceed samples",
			hint: snapshotCapacityHint{sampleCount: 1, familyCount: 2},
		},
		{
			name: "sample arithmetic overflow",
			hint: snapshotCapacityHint{sampleCount: math.MaxInt},
		},
		{
			name: "label arithmetic overflow",
			hint: snapshotCapacityHint{sampleCount: 1, labelCount: math.MaxInt, maxSampleLabels: 1},
		},
		{
			name: "structural byte minimum",
			mutate: func(config *snapshotBuildConfig) {
				config.commonLabels = nil
			},
			operationMaxBytes: snapshotBaseEstimate + snapshotSampleEstimate - 1,
			hint:              snapshotCapacityHint{sampleCount: 1},
		},
		{
			name: "configured label count",
			mutate: func(config *snapshotBuildConfig) {
				config.commonLabels = []SnapshotLabel{{Name: "common", Value: "x"}}
				config.maxLabels = 2
			},
			hint: snapshotCapacityHint{sampleCount: 1, labelCount: 2, maxSampleLabels: 2},
		},
		{
			name: "uint16 label count",
			mutate: func(config *snapshotBuildConfig) {
				config.commonLabels = []SnapshotLabel{{Name: "common", Value: "x"}}
			},
			hint: snapshotCapacityHint{sampleCount: 1, labelCount: math.MaxUint16, maxSampleLabels: math.MaxUint16},
		},
		{
			name: "configured label bytes",
			mutate: func(config *snapshotBuildConfig) {
				config.commonLabels = []SnapshotLabel{{Name: "c", Value: "v"}}
				config.maxLabelBytes = 4
			},
			hint: snapshotCapacityHint{
				sampleCount:         1,
				labelCount:          1,
				labelDataBytes:      3,
				maxSampleLabels:     1,
				maxSampleLabelBytes: 3,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
				config.commonLabels = nil
				if tt.mutate != nil {
					tt.mutate(config)
				}
			})
			if tt.operationMaxBytes > 0 {
				b.maxBytes = tt.operationMaxBytes
			}
			originalSampleCap := cap(b.samples)
			originalLabelCap := cap(b.labels)
			originalSeries := b.series
			var err error
			allocs, measured := measuredAllocsPerRun(5, func() {
				err = b.reserveSnapshotCapacity(tt.hint)
			})
			if !errors.Is(err, ErrSnapshotLimit) {
				t.Fatalf("reserve error = %v, want ErrSnapshotLimit", err)
			}
			if cap(b.samples) != originalSampleCap || cap(b.labels) != originalLabelCap ||
				len(b.series) != len(originalSeries) {
				t.Fatalf("rejected hint allocated capacity: samples=%d labels=%d series=%d", cap(b.samples), cap(b.labels), len(b.series))
			}
			if measured && allocs > 2 {
				t.Fatalf("rejected hint allocated %.0f objects, want no input-sized allocation", allocs)
			}
		})
	}
}

func TestSnapshotCapacityPlansRejectRuntimeUnallocatableBackings(t *testing.T) {
	runtimeLimit := runtimeAllocationLimitBytes()
	unallocatableCapacity := func(elementBytes int64) int {
		t.Helper()
		count := runtimeLimit/uint64(elementBytes) + 1
		if count > uint64(math.MaxInt) {
			return math.MaxInt
		}
		return int(count)
	}

	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = math.MaxInt64
	})
	for _, tt := range []struct {
		name string
		plan snapshotCapacityPlan
	}{
		{name: "sample slice", plan: snapshotCapacityPlan{sampleCapacity: unallocatableCapacity(int64(unsafe.Sizeof(builderSample{})))}},
		{name: "label slice", plan: snapshotCapacityPlan{labelCapacity: unallocatableCapacity(int64(unsafe.Sizeof(snapshotLabel{})))}},
		{name: "family slice", plan: snapshotCapacityPlan{familyCapacity: unallocatableCapacity(int64(unsafe.Sizeof(builderFamily{})))}},
		{name: "series map", plan: snapshotCapacityPlan{seriesCapacity: unallocatableCapacity(snapshotSeriesIndexCapacityEstimate)}},
		{name: "family index map", plan: snapshotCapacityPlan{familyIndexCapacity: unallocatableCapacity(snapshotFamilyIndexCapacityEstimate)}},
		{name: "canonical family index map", plan: snapshotCapacityPlan{canonicalFamilyIndexCapacity: unallocatableCapacity(snapshotCanonicalFamilyIndexCapacityEstimate)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := b.newCapacityBackingBytes(tt.plan); !errors.Is(err, ErrSnapshotLimit) {
				t.Fatalf("planned backing error = %v, want ErrSnapshotLimit", err)
			}
		})
	}

	for _, tt := range []struct {
		name string
		plan collisionCapacityPlan
	}{
		{
			name: "collision index map",
			plan: collisionCapacityPlan{required: true, indexCapacity: unallocatableCapacity(snapshotSeriesIndexCapacityEstimate)},
		},
		{
			name: "collision bucket slice",
			plan: collisionCapacityPlan{required: true, bucketCapacity: unallocatableCapacity(snapshotCollisionRefCapacityEstimate)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := b.newCollisionBackingBytes(tt.plan); !errors.Is(err, ErrSnapshotLimit) {
				t.Fatalf("planned collision backing error = %v, want ErrSnapshotLimit", err)
			}
		})
	}
}

func TestRuntimeAllocationLimitBytesForTarget(t *testing.T) {
	tests := []struct {
		name    string
		goos    string
		goarch  string
		intSize int
		want    uint64
	}{
		{name: "js wasm", goos: "js", goarch: "wasm", intSize: 64, want: uint64(1) << 32},
		{name: "wasip1 wasm", goos: "wasip1", goarch: "wasm", intSize: 64, want: uint64(1) << 32},
		{name: "ios arm64", goos: "ios", goarch: "arm64", intSize: 64, want: uint64(1) << 40},
		{name: "linux 386", goos: "linux", goarch: "386", intSize: 32, want: uint64(math.MaxUint32)},
		{name: "linux arm", goos: "linux", goarch: "arm", intSize: 32, want: uint64(math.MaxUint32)},
		{name: "linux mips", goos: "linux", goarch: "mips", intSize: 32, want: (uint64(1) << 31) - 1},
		{name: "linux mipsle", goos: "linux", goarch: "mipsle", intSize: 32, want: (uint64(1) << 31) - 1},
		{name: "linux amd64", goos: "linux", goarch: "amd64", intSize: 64, want: uint64(1) << 48},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runtimeAllocationLimitBytesFor(tt.goos, tt.goarch, tt.intSize); got != tt.want {
				t.Fatalf("runtime allocation limit for %s/%s int%d = %d, want %d", tt.goos, tt.goarch, tt.intSize, got, tt.want)
			}
		})
	}
}

func TestPlannedAllocationBytesTreatsRuntimeLimitAsExclusive(t *testing.T) {
	const limit = uint64(64)
	if bytes, ok := plannedAllocationBytesWithinLimit(7, 8, limit); !ok || bytes != 56 {
		t.Fatalf("below-limit allocation = %d/%v, want 56/true", bytes, ok)
	}
	for _, count := range []int{8, 9} {
		if bytes, ok := plannedAllocationBytesWithinLimit(count, 8, limit); ok {
			t.Fatalf("count %d allocation = %d/true, want rejected at or above limit", count, bytes)
		}
	}
}

func TestSnapshotBuilderPrivateCapacityHintReservesWithoutBypassingValidation(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = 1 << 20
	})
	hint := snapshotCapacityHint{
		sampleCount:         100,
		familyCount:         100,
		labelCount:          300,
		labelDataBytes:      1_000,
		maxSampleLabels:     3,
		maxSampleLabelBytes: 32,
	}
	if err := b.reserveSnapshotCapacity(hint); err != nil {
		t.Fatal(err)
	}
	if cap(b.samples) < hint.sampleCount || cap(b.families) < hint.familyCount ||
		b.familyIndexCapacity < hint.familyCount || b.canonicalFamilyIndexCapacity < hint.familyCount ||
		cap(b.labels) < hint.labelCount {
		t.Fatalf("reserved capacities = samples %d families %d family indexes %d/%d labels %d, want at least %#v",
			cap(b.samples), cap(b.families), b.familyIndexCapacity, b.canonicalFamilyIndexCapacity, cap(b.labels), hint)
	}
	if err := b.AppendScalar("bad-name", Gauge, 1, nil); !errors.Is(err, ErrInvalidMetricName) {
		t.Fatalf("reserved invalid-name error = %v", err)
	}
	if err := b.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "bad-name", Value: "x"}}); !errors.Is(err, ErrInvalidLabels) {
		t.Fatalf("reserved invalid-label error = %v", err)
	}
	labels := []SnapshotLabel{{Name: "route", Value: "/v1"}}
	if err := b.AppendScalar("value", Gauge, 1, labels); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendScalar("value", Gauge, 2, labels); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("reserved duplicate error = %v", err)
	}
}

func TestSnapshotBuilderRejectsCapacityGrowthBeforeConstructionPeak(t *testing.T) {
	t.Run("private reserve", func(t *testing.T) {
		b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
			config.commonLabels = nil
			config.maxBytes = 1 << 20
		})
		originalSampleCap := cap(b.samples)
		originalSeriesCapacity := b.seriesCapacity
		err := b.reserveSnapshotCapacity(snapshotCapacityHint{sampleCount: 4_000})
		if !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("reserve error = %v, want ErrSnapshotLimit before construction peak", err)
		}
		if cap(b.samples) != originalSampleCap || b.seriesCapacity != originalSeriesCapacity {
			t.Fatalf("rejected reserve changed capacity: samples=%d series=%d", cap(b.samples), b.seriesCapacity)
		}
	})

	t.Run("public fallback", func(t *testing.T) {
		b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
		if err := b.AppendScalar("first", Gauge, 1, nil); err != nil {
			t.Fatal(err)
		}
		originalSampleCap := cap(b.samples)
		originalSeriesCapacity := b.seriesCapacity
		b.maxBytes = b.estimatedBytes + snapshotSampleEstimate + snapshotFamilyEstimate + int64(len("app_test_second"))
		err := b.AppendScalar("second", Gauge, 2, nil)
		if !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("fallback error = %v, want ErrSnapshotLimit before slice/map growth", err)
		}
		if cap(b.samples) != originalSampleCap || b.seriesCapacity != originalSeriesCapacity {
			t.Fatalf("rejected fallback changed capacity: samples=%d series=%d", cap(b.samples), b.seriesCapacity)
		}
	})
}

func TestSnapshotBuilderAcceptedCapacityPeakStaysWithinBudget(t *testing.T) {
	const budget = int64(2 << 20)
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = budget
	})
	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := b.reserveSnapshotCapacity(snapshotCapacityHint{sampleCount: 4_000}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if allocated := int64(after.TotalAlloc - before.TotalAlloc); allocated > budget {
		t.Fatalf("accepted reserve allocated %d bytes under %d-byte construction budget", allocated, budget)
	}
}

func TestSnapshotBuilderFinishChargesTupleAndCompactArenasBeforeAllocation(t *testing.T) {
	b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) { config.commonLabels = nil })
	value := strings.Repeat("x", 128<<10)
	if err := b.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "payload", Value: value}}); err != nil {
		t.Fatal(err)
	}
	currentOwned, err := b.currentOwnedBackingBytes()
	if err != nil {
		t.Fatal(err)
	}
	compactArenaBytes := int64(len("payload")+len(value)) + snapshotArenaAllocationPadding
	resultFamilyBytes := int64(len(b.families)) * int64(unsafe.Sizeof(snapshotFamily{}))
	maxWithoutTupleArena := b.estimatedBytes + currentOwned + compactArenaBytes + resultFamilyBytes
	b.maxBytes = maxWithoutTupleArena

	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	result, err := b.Finish()
	runtime.ReadMemStats(&after)
	if result != nil || !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("Finish result=%v error=%v, want nil ErrSnapshotLimit for tuple arena peak", result, err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<10 {
		t.Fatalf("rejected Finish allocated %d bytes, want at most %d before either arena", allocated, uint64(64<<10))
	}
	runtime.KeepAlive(value)
}

func TestSnapshotBuilderRejectsMalformedStructuredHistogram(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	if err := b.AppendHistogram("latency", nil, nil); !errors.Is(err, ErrMalformedHistogram) {
		t.Fatalf("nil histogram error = %v", err)
	}
	count, sum, cumulative, bound := uint64(1), 1.0, uint64(2), 1.0
	h := &dto.Histogram{SampleCount: &count, SampleSum: &sum, Bucket: []*dto.Bucket{{CumulativeCount: &cumulative, UpperBound: &bound}}}
	if err := b.AppendHistogram("latency", h, nil); !errors.Is(err, ErrMalformedHistogram) {
		t.Fatalf("bucket above count error = %v", err)
	}
}

func TestSnapshotBuilderRejectsHugeHistogramBeforeCopying(t *testing.T) {
	rejectionAllocs := func(histogram *dto.Histogram) float64 {
		b := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
			config.commonLabels = nil
		})
		b.maxBytes = snapshotBaseEstimate
		var err error
		allocs, measured := measuredAllocsPerRun(3, func() {
			err = b.AppendHistogram("latency", histogram, nil)
		})
		if !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("error = %v, want ErrSnapshotLimit", err)
		}
		if b.estimatedBytes != snapshotBaseEstimate || len(b.families) != 0 || len(b.samples) != 0 || len(b.labels) != 0 || len(b.series) != 0 {
			t.Fatalf("rejected histogram changed builder: estimate=%d families=%d samples=%d labels=%d series=%d", b.estimatedBytes, len(b.families), len(b.samples), len(b.labels), len(b.series))
		}
		if !measured {
			return -1
		}
		return allocs
	}

	smallAllocs := rejectionAllocs(testClassicHistogram(1, false))
	hugeAllocs := rejectionAllocs(testClassicHistogram(4096, false))
	if smallAllocs >= 0 && (hugeAllocs > smallAllocs+8 || hugeAllocs > 16) {
		t.Fatalf("tiny-budget rejection allocations grew with buckets: small=%.0f huge=%.0f", smallAllocs, hugeAllocs)
	}
	t.Logf("tiny-budget rejection allocations: 1 bucket=%.0f, 4096 buckets=%.0f", smallAllocs, hugeAllocs)
}

func TestSnapshotBuilderRejectsHugeHistogramAtomicallyBeforeCopying(t *testing.T) {
	hugeHistogram := testClassicHistogram(2048, false)
	tests := []struct {
		name   string
		setup  func(*snapshotBuilder)
		metric string
		labels []SnapshotLabel
		want   error
	}{
		{name: "invalid name", metric: "bad-name", want: ErrInvalidMetricName},
		{
			name: "duplicate",
			setup: func(b *snapshotBuilder) {
				if err := b.AppendHistogram("latency", testClassicHistogram(1, false), nil); err != nil {
					t.Fatal(err)
				}
			},
			metric: "latency",
			want:   ErrDuplicateSeries,
		},
		{name: "common label conflict", metric: "latency", labels: []SnapshotLabel{{Name: "zone", Value: "east"}}, want: ErrLabelConflict},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestSnapshotBuilder(t)
			if tt.setup != nil {
				tt.setup(b)
			}
			originalEstimate := b.estimatedBytes
			originalFamilies := len(b.families)
			originalSamples := len(b.samples)
			originalLabels := b.labels
			originalLabelPointer := unsafe.SliceData(b.labels)
			originalSeries := len(b.series)
			originalCollisions := len(b.collisionSeries)

			var err error
			allocs, measured := measuredAllocsPerRun(3, func() {
				err = b.AppendHistogram(tt.metric, hugeHistogram, tt.labels)
			})
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if measured && allocs > 16 {
				t.Fatalf("rejected huge histogram allocated %.0f objects, want at most 16 without a DTO copy", allocs)
			}
			t.Logf("2048-bucket rejection allocations: %.0f", allocs)
			if b.estimatedBytes != originalEstimate || len(b.families) != originalFamilies || len(b.samples) != originalSamples ||
				len(b.labels) != len(originalLabels) || cap(b.labels) != cap(originalLabels) || unsafe.SliceData(b.labels) != originalLabelPointer ||
				len(b.series) != originalSeries || len(b.collisionSeries) != originalCollisions {
				t.Fatalf("rejection changed builder: estimate=%d families=%d samples=%d labels=%d/%d series=%d collisions=%d", b.estimatedBytes, len(b.families), len(b.samples), len(b.labels), cap(b.labels), len(b.series), len(b.collisionSeries))
			}
		})
	}
}

func TestSnapshotHistogramLogicalEstimateBoundariesAndOverflow(t *testing.T) {
	histogram := testClassicHistogram(2, true)
	normalizedBuckets, dtoBytes, err := validateAndEstimateSnapshotHistogram(histogram)
	if err != nil {
		t.Fatal(err)
	}
	if normalizedBuckets != 2 {
		t.Fatalf("normalized buckets = %d, want 2 without terminal +Inf", normalizedBuckets)
	}
	minimumDTOBytes := int64(unsafe.Sizeof(dto.Histogram{})) + 2*8 +
		int64(normalizedBuckets)*(int64(unsafe.Sizeof((*dto.Bucket)(nil)))+int64(unsafe.Sizeof(dto.Bucket{}))+2*8)
	if dtoBytes < minimumDTOBytes {
		t.Fatalf("histogram estimate = %d, below supported object minimum %d", dtoBytes, minimumDTOBytes)
	}
	if _, ok := estimateSnapshotHistogramBytes(math.MaxInt64); ok {
		t.Fatal("max-int64 bucket estimate succeeded, want checked overflow")
	}

	qualifiedName := "app_test_latency"
	charge := snapshotFamilyEstimate + int64(len(qualifiedName)) + snapshotSampleEstimate + dtoBytes
	below := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = snapshotBaseEstimate + charge - 1
	})
	if err := below.AppendHistogram("latency", histogram, nil); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("one-below error = %v, want ErrSnapshotLimit", err)
	}
	if below.estimatedBytes != snapshotBaseEstimate || len(below.families) != 0 || len(below.samples) != 0 || len(below.labels) != 0 || len(below.series) != 0 {
		t.Fatalf("one-below append changed builder: estimate=%d families=%d samples=%d labels=%d series=%d", below.estimatedBytes, len(below.families), len(below.samples), len(below.labels), len(below.series))
	}

	exact := newTestSnapshotBuilder(t, func(config *snapshotBuildConfig) {
		config.commonLabels = nil
		config.maxBytes = 1 << 20
	})
	if err := exact.AppendHistogram("latency", histogram, nil); err != nil {
		t.Fatalf("exact-boundary histogram rejected: %v", err)
	}
	snapshot, err := exact.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.EstimatedBytes != snapshotBaseEstimate+charge {
		t.Fatalf("estimate = %d, want exact boundary %d", snapshot.EstimatedBytes, snapshotBaseEstimate+charge)
	}
}

func TestSnapshotBuilderAcceptsTerminalInfinityHistogramBucket(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	count, sum := uint64(1), 2.0
	finiteCount, finiteBound := uint64(0), 1.0
	infCount, infBound := uint64(1), math.Inf(1)
	h := &dto.Histogram{
		SampleCount: &count,
		SampleSum:   &sum,
		Bucket: []*dto.Bucket{
			{CumulativeCount: &finiteCount, UpperBound: &finiteBound},
			{CumulativeCount: &infCount, UpperBound: &infBound},
		},
	}
	if err := b.AppendHistogram("latency", h, nil); err != nil {
		t.Fatalf("valid terminal +Inf bucket rejected: %v", err)
	}
	if len(h.Bucket) != 2 {
		t.Fatalf("AppendHistogram mutated input buckets: %#v", h.Bucket)
	}
	s, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	stored := s.Samples[0].Histogram
	if got := stored.GetSampleCount(); got != count {
		t.Fatalf("stored sample count = %d, want %d", got, count)
	}
	if got := stored.Bucket; len(got) != 1 || got[0].GetUpperBound() != finiteBound || math.IsInf(got[0].GetUpperBound(), 0) {
		t.Fatalf("stored buckets = %#v, want only the finite bucket", got)
	}
}

func TestSnapshotBuilderRejectsUnsupportedHistogramFields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*dto.Histogram)
	}{
		{name: "float sample count", mutate: func(h *dto.Histogram) { value := 1.0; h.SampleCountFloat = &value }},
		{name: "created timestamp", mutate: func(h *dto.Histogram) { h.CreatedTimestamp = timestamppb.New(time.Unix(1, 0)) }},
		{name: "schema", mutate: func(h *dto.Histogram) { value := int32(1); h.Schema = &value }},
		{name: "zero threshold", mutate: func(h *dto.Histogram) { value := 0.001; h.ZeroThreshold = &value }},
		{name: "zero count", mutate: func(h *dto.Histogram) { value := uint64(1); h.ZeroCount = &value }},
		{name: "float zero count", mutate: func(h *dto.Histogram) { value := 1.0; h.ZeroCountFloat = &value }},
		{name: "negative span", mutate: func(h *dto.Histogram) { h.NegativeSpan = []*dto.BucketSpan{{}} }},
		{name: "negative delta", mutate: func(h *dto.Histogram) { h.NegativeDelta = []int64{1} }},
		{name: "negative count", mutate: func(h *dto.Histogram) { h.NegativeCount = []float64{1} }},
		{name: "positive span", mutate: func(h *dto.Histogram) { h.PositiveSpan = []*dto.BucketSpan{{}} }},
		{name: "positive delta", mutate: func(h *dto.Histogram) { h.PositiveDelta = []int64{1} }},
		{name: "positive count", mutate: func(h *dto.Histogram) { h.PositiveCount = []float64{1} }},
		{name: "native exemplar", mutate: func(h *dto.Histogram) { h.Exemplars = []*dto.Exemplar{{}} }},
		{name: "bucket float count", mutate: func(h *dto.Histogram) { value := 1.0; h.Bucket[0].CumulativeCountFloat = &value }},
		{name: "bucket exemplar", mutate: func(h *dto.Histogram) { h.Bucket[0].Exemplar = &dto.Exemplar{} }},
		{name: "unknown histogram field", mutate: func(h *dto.Histogram) { h.ProtoReflect().SetUnknown([]byte{0x80, 0x06, 0x01}) }},
		{name: "unknown bucket field", mutate: func(h *dto.Histogram) { h.Bucket[0].ProtoReflect().SetUnknown([]byte{0x80, 0x06, 0x01}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count, sum, cumulative, bound := uint64(1), 1.0, uint64(1), 1.0
			histogram := &dto.Histogram{
				SampleCount: &count,
				SampleSum:   &sum,
				Bucket:      []*dto.Bucket{{CumulativeCount: &cumulative, UpperBound: &bound}},
			}
			tt.mutate(histogram)
			b := newTestSnapshotBuilder(t)
			if err := b.AppendHistogram("latency", histogram, nil); !errors.Is(err, ErrMalformedHistogram) {
				t.Fatalf("error = %v, want ErrMalformedHistogram", err)
			}
		})
	}
}

func TestBuildSnapshotUsesFastPathLegacyFallbackAndReleasesManagerLock(t *testing.T) {
	var manager *managerImpl
	var fastCalls atomic.Int32
	fast := snapshotStaticCollector{
		name: "fast",
		collectTo: func(app SnapshotAppender) error {
			fastCalls.Add(1)
			manager.RegisterCollector(snapshotLegacyCollector{name: "registered-during-collect"})
			return app.AppendScalar("fast_value", Gauge, 1, nil)
		},
	}
	legacyCalls := atomic.Int32{}
	legacy := snapshotStaticCollector{
		name: "legacy-wrapper",
		collect: func() []Metric {
			legacyCalls.Add(1)
			return []Metric{{Name: "never", MetricType: Gauge}}
		},
		collectTo: func(SnapshotAppender) error { return nil },
	}
	manager = newSnapshotOnlyManager(t, fast, snapshotLegacyCollector{name: "legacy", metrics: []Metric{{Name: "legacy_value", Value: 2, MetricType: Counter}}}, legacy)

	s, err := manager.buildSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fastCalls.Load() != 1 || legacyCalls.Load() != 0 {
		t.Fatalf("fast calls=%d legacy Collect calls=%d", fastCalls.Load(), legacyCalls.Load())
	}
	if families := businessSnapshotFamilies(s); len(families) != 2 {
		t.Fatalf("business families = %#v, want fast and legacy", families)
	}
	manager.mutex.RLock()
	collectorCount := len(manager.collectors)
	manager.mutex.RUnlock()
	if collectorCount != 4 {
		t.Fatalf("collectors after callback registration = %d, want 4", collectorCount)
	}
}

func TestBuildSnapshotUsesSingleCaptureTimeAndCopiesLegacyMap(t *testing.T) {
	labels := map[string]string{"route": "/v1"}
	m := newSnapshotOnlyManager(t, snapshotLegacyCollector{name: "legacy", metrics: []Metric{
		{Name: "requests_total", Value: 3, Labels: labels, MetricType: Counter},
		{Name: "temperature", Value: 21.5, Labels: map[string]string{"room": "lab"}, MetricType: Gauge},
	}})
	before := time.Now()
	s, err := m.buildSnapshot(context.Background())
	after := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	labels["route"] = "mutated"
	if s.CapturedAt.Before(before) || s.CapturedAt.After(after) {
		t.Fatalf("CapturedAt %v outside build interval [%v,%v]", s.CapturedAt, before, after)
	}
	businessFamilies := businessSnapshotFamilies(s)
	if len(businessFamilies) != 2 || businessSnapshotSampleCount(s) != 2 {
		t.Fatalf("snapshot families=%#v samples=%#v", s.Families, s.Samples)
	}
	for _, family := range businessFamilies {
		if family.Name == "app_test_requests_total" {
			if got := sampleLabels(s, snapshotFamilySamples(s, family)[0])[0].Value; got != "/v1" {
				t.Fatalf("legacy map mutated snapshot: %q", got)
			}
		}
	}
}

func TestBuildSnapshotPushOnlyAllowsLargeLegacyLabelSet(t *testing.T) {
	const labelCount = 10_000
	labels := make(map[string]string, labelCount)
	for i := 0; i < labelCount; i++ {
		labels["label_"+strconv.Itoa(i)] = "x"
	}
	m := newSnapshotOnlyManager(t, snapshotLegacyCollector{name: "legacy", metrics: []Metric{{Name: "value", Value: 1, Labels: labels, MetricType: Gauge}}})
	if m.exporterConfig != nil {
		t.Fatalf("push-only manager unexpectedly has exporter config: %#v", m.exporterConfig)
	}
	s, err := m.buildSnapshot(context.Background())
	if err != nil {
		t.Fatalf("large push-only label set rejected: %v", err)
	}
	families := businessSnapshotFamilies(s)
	if len(families) != 1 {
		t.Fatalf("business families=%#v, want value", families)
	}
	samples := snapshotFamilySamples(s, families[0])
	if len(samples) != 1 || int(samples[0].LabelCount) != labelCount {
		t.Fatalf("snapshot samples=%#v, want one sample with %d labels", s.Samples, labelCount)
	}
}

func TestBuildSnapshotAdaptsCompleteLegacyHistogramLabelSets(t *testing.T) {
	metrics := []Metric{
		{Name: "latency_sum", Value: 3.5, Labels: map[string]string{"route": "/a"}, MetricType: Histogram},
		{Name: "latency_count", Value: 2, Labels: map[string]string{"route": "/a"}, MetricType: Histogram},
		{Name: "latency_bucket", Value: 1, Labels: map[string]string{"route": "/a", "le": "1"}, MetricType: Histogram},
		{Name: "latency_bucket", Value: 1, Labels: map[string]string{"route": "/a", "le": "2"}, MetricType: Histogram},
		{Name: "latency_bucket", Value: 2, Labels: map[string]string{"route": "/a", "le": "+Inf"}, MetricType: Histogram},
		{Name: "latency_sum", Value: 9, Labels: map[string]string{"route": "/b"}, MetricType: Histogram},
		{Name: "latency_count", Value: 3, Labels: map[string]string{"route": "/b"}, MetricType: Histogram},
		{Name: "latency_bucket", Value: 2, Labels: map[string]string{"route": "/b", "le": "5"}, MetricType: Histogram},
		{Name: "latency_bucket", Value: 3, Labels: map[string]string{"route": "/b", "le": "+Inf"}, MetricType: Histogram},
		{Name: "size_sum", Value: 10, Labels: map[string]string{"kind": "body"}, MetricType: Histogram},
		{Name: "size_count", Value: 1, Labels: map[string]string{"kind": "body"}, MetricType: Histogram},
		{Name: "size_bucket", Value: 1, Labels: map[string]string{"kind": "body", "le": "10"}, MetricType: Histogram},
		{Name: "size_bucket", Value: 1, Labels: map[string]string{"kind": "body", "le": "+Inf"}, MetricType: Histogram},
	}
	m := newSnapshotOnlyManager(t, snapshotLegacyCollector{name: "legacy", metrics: metrics})
	s, err := m.buildSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	families := businessSnapshotFamilies(s)
	if len(families) != 2 || families[0].Name != "app_test_latency" || families[1].Name != "app_test_size" || businessSnapshotSampleCount(s) != 3 {
		t.Fatalf("snapshot families=%#v samples=%#v", s.Families, s.Samples)
	}
	latencySamples := snapshotFamilySamples(s, families[0])
	if got := []uint64{latencySamples[0].Histogram.GetSampleCount(), latencySamples[1].Histogram.GetSampleCount()}; !reflect.DeepEqual(got, []uint64{2, 3}) {
		t.Fatalf("histogram counts = %v, want [2 3]", got)
	}
	if got := latencySamples[0].Histogram.Bucket; len(got) != 2 || got[0].GetUpperBound() != 1 || got[1].GetUpperBound() != 2 {
		t.Fatalf("finite buckets = %#v", got)
	}
}

func TestLegacyHistogramRejectsMalformedGroups(t *testing.T) {
	valid := func() []Metric {
		return []Metric{
			{Name: "latency_sum", Value: 3, MetricType: Histogram},
			{Name: "latency_count", Value: 2, MetricType: Histogram},
			{Name: "latency_bucket", Value: 1, Labels: map[string]string{"le": "1"}, MetricType: Histogram},
			{Name: "latency_bucket", Value: 2, Labels: map[string]string{"le": "+Inf"}, MetricType: Histogram},
		}
	}
	tests := []struct {
		name   string
		mutate func([]Metric) []Metric
	}{
		{name: "missing infinity", mutate: func(m []Metric) []Metric { return m[:3] }},
		{name: "no finite buckets", mutate: func(m []Metric) []Metric { return []Metric{m[0], m[1], m[3]} }},
		{name: "infinity differs from count", mutate: func(m []Metric) []Metric { m[3].Value = 1; return m }},
		{name: "duplicate sum", mutate: func(m []Metric) []Metric { return append(m, m[0]) }},
		{name: "duplicate count", mutate: func(m []Metric) []Metric { return append(m, m[1]) }},
		{name: "duplicate bound", mutate: func(m []Metric) []Metric { return append(m, m[2]) }},
		{name: "negative count", mutate: func(m []Metric) []Metric { m[1].Value = -1; return m }},
		{name: "noninteger count", mutate: func(m []Metric) []Metric { m[1].Value = 1.5; return m }},
		{name: "count over uint64", mutate: func(m []Metric) []Metric { m[1].Value = math.Ldexp(1, 64); return m }},
		{name: "negative bucket", mutate: func(m []Metric) []Metric { m[2].Value = -1; return m }},
		{name: "noninteger bucket", mutate: func(m []Metric) []Metric { m[2].Value = 0.5; return m }},
		{name: "decreasing bucket", mutate: func(m []Metric) []Metric {
			m = append(m[:3], Metric{Name: "latency_bucket", Value: 0, Labels: map[string]string{"le": "2"}, MetricType: Histogram}, m[3])
			return m
		}},
		{name: "bad suffix", mutate: func(m []Metric) []Metric { m[0].Name = "latency_total"; return m }},
		{name: "invalid le", mutate: func(m []Metric) []Metric { m[2].Labels["le"] = "not-a-number"; return m }},
		{name: "negative infinity le", mutate: func(m []Metric) []Metric { m[2].Labels["le"] = "-Inf"; return m }},
		{name: "nan le", mutate: func(m []Metric) []Metric { m[2].Labels["le"] = "NaN"; return m }},
		{name: "missing sum", mutate: func(m []Metric) []Metric { return m[1:] }},
		{name: "missing count", mutate: func(m []Metric) []Metric { return append(m[:1], m[2:]...) }},
		{name: "le on sum", mutate: func(m []Metric) []Metric { m[0].Labels = map[string]string{"le": "1"}; return m }},
		{name: "missing le on bucket", mutate: func(m []Metric) []Metric { m[2].Labels = nil; return m }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newSnapshotOnlyManager(t, snapshotLegacyCollector{name: "legacy", metrics: tt.mutate(valid())})
			if _, err := m.buildSnapshot(context.Background()); !errors.Is(err, ErrMalformedHistogram) {
				t.Fatalf("error = %v, want ErrMalformedHistogram", err)
			}
		})
	}
}

func TestBuildSnapshotRejectsDuplicateCollectorsAndSummary(t *testing.T) {
	metric := Metric{Name: "value", Value: 1, MetricType: Gauge}
	m := newSnapshotOnlyManager(t,
		snapshotLegacyCollector{name: "one", metrics: []Metric{metric}},
		snapshotLegacyCollector{name: "two", metrics: []Metric{metric}},
	)
	if s, err := m.buildSnapshot(context.Background()); s != nil || !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("snapshot=%v error=%v, want nil ErrDuplicateSeries", s, err)
	}

	summary := newSnapshotOnlyManager(t, snapshotLegacyCollector{name: "summary", metrics: []Metric{{Name: "summary", MetricType: Summary}}})
	if _, err := summary.buildSnapshot(context.Background()); !errors.Is(err, ErrUnsupportedSummary) {
		t.Fatalf("summary error = %v", err)
	}
}

func TestBusinessCollectorsCannotInjectInternalMetricFamilies(t *testing.T) {
	for _, path := range []string{"fast", "pair", "legacy"} {
		for _, result := range []string{"success", "business-value"} {
			t.Run(path+"/"+result, func(t *testing.T) {
				var collector Collector
				switch path {
				case "fast":
					collector = snapshotStaticCollector{name: path, collectTo: func(app SnapshotAppender) error {
						return app.AppendScalar(internalMetricSnapshotBuilds, Counter, 1, []SnapshotLabel{{Name: "result", Value: result}})
					}}
				case "pair":
					collector = snapshotPairStaticCollector{
						name:       path,
						metricName: internalMetricSnapshotBuilds,
						value:      1,
						labelPairs: []string{"result", result},
					}
				case "legacy":
					collector = snapshotLegacyCollector{name: path, metrics: []Metric{{
						Name:       internalMetricSnapshotBuilds,
						Value:      1,
						Labels:     map[string]string{"result": result},
						MetricType: Counter,
					}}}
				}
				manager := newExporterSnapshotOnlyManager(t, collector)
				if built, err := manager.buildSnapshot(context.Background()); built != nil || !errors.Is(err, ErrReservedMetricName) {
					t.Fatalf("snapshot/error = %#v/%v, want nil ErrReservedMetricName", built, err)
				}
			})
		}
	}
}

func TestBusinessCollectorsAllowAdjacentInternalMetricNames(t *testing.T) {
	name := internalMetricSnapshotBuilds + "_business"
	collectors := []Collector{
		snapshotStaticCollector{name: "fast", collectTo: func(app SnapshotAppender) error {
			return app.AppendScalar(name, Counter, 1, []SnapshotLabel{{Name: "result", Value: "success"}})
		}},
		snapshotLegacyCollector{name: "legacy", metrics: []Metric{{
			Name:       name + "_legacy",
			Value:      1,
			Labels:     map[string]string{"reason": "business"},
			MetricType: Counter,
		}}},
	}
	pairs := NewLabeledCounterCollector("pair", nil)
	if err := pairs.tryInc(name+"_pair", "kind", "business"); err != nil {
		t.Fatal(err)
	}
	collectors = append(collectors, pairs)

	manager := newSnapshotOnlyManager(t, collectors...)
	built, err := manager.buildSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := businessSnapshotSampleCount(built); got != 3 {
		t.Fatalf("adjacent business series = %d, want 3", got)
	}
}

func TestBuildSnapshotReturnsContextCancellationBeforeAndDuringBuild(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := newSnapshotOnlyManager(t, snapshotLegacyCollector{name: "unused", metrics: []Metric{{Name: "value", MetricType: Gauge}}})
	if _, err := m.buildSnapshot(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancel error = %v", err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	cancelling := snapshotStaticCollector{
		name: "cancelling",
		collectTo: func(app SnapshotAppender) error {
			if err := app.AppendScalar("value", Gauge, 1, nil); err != nil {
				return err
			}
			cancel()
			return nil
		},
	}
	m = newSnapshotOnlyManager(t, cancelling, snapshotLegacyCollector{name: "must-not-run", metrics: []Metric{{Name: "other", MetricType: Gauge}}})
	if s, err := m.buildSnapshot(ctx); s != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("during-cancel snapshot=%v error=%v", s, err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	legacyMetrics := make([]Metric, 10_000)
	for i := range legacyMetrics {
		legacyMetrics[i] = Metric{Name: "value", MetricType: Gauge, Labels: map[string]string{"index": strconv.Itoa(i)}}
	}
	m = newSnapshotOnlyManager(t, cancellingLegacyCollector{metrics: legacyMetrics, cancel: cancel})
	if s, err := m.buildSnapshot(ctx); s != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("legacy-loop cancellation snapshot=%v error=%v", s, err)
	}
}

func TestBuildSnapshotUsesExactExporterByteLimitIncludingInternalMetrics(t *testing.T) {
	const highBudget = int64(64 << 20)
	newManager := func(maxBytes int64, business bool) *managerImpl {
		manager, err := NewManager(Config{
			Namespace:   "app",
			Subsystem:   "test",
			ServiceName: "svc",
			InstanceIP:  "127.0.0.1",
			PrometheusExporter: &PrometheusExporterConfig{
				ListenAddress:    "127.0.0.1:0",
				MaxSnapshotBytes: maxBytes,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		impl := manager.(*managerImpl)
		t.Cleanup(impl.Stop)
		if business {
			impl.RegisterCollector(snapshotStaticCollector{name: "business", collectTo: func(app SnapshotAppender) error {
				return app.AppendScalar("business_value", Gauge, 1, []SnapshotLabel{{Name: "result", Value: "business"}})
			}})
		}
		return impl
	}

	internalOnly, err := newManager(highBudget, false).buildSnapshotUnrecorded(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	internalPlan, err := planExposition(internalOnly, highBudget)
	if err != nil {
		t.Fatal(err)
	}
	withBusiness, err := newManager(highBudget, true).buildSnapshotUnrecorded(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fullPlan, err := planExposition(withBusiness, highBudget)
	if err != nil {
		t.Fatal(err)
	}
	if withBusiness.EstimatedBytes <= internalOnly.EstimatedBytes || fullPlan.requiredBytes <= internalPlan.requiredBytes {
		t.Fatalf("internal/full estimates = %d/%d, required = %d/%d",
			internalOnly.EstimatedBytes, withBusiness.EstimatedBytes, internalPlan.requiredBytes, fullPlan.requiredBytes)
	}

	exact := newManager(fullPlan.requiredBytes, true)
	exactSnapshot, err := exact.snapshotCache.Get(context.Background(), cachePull)
	if err != nil {
		t.Fatalf("exact budget %d rejected: %v", fullPlan.requiredBytes, err)
	}
	if exactSnapshot.EstimatedBytes != withBusiness.EstimatedBytes {
		t.Fatalf("exact/high canonical estimates = %d/%d", exactSnapshot.EstimatedBytes, withBusiness.EstimatedBytes)
	}
	over := newManager(fullPlan.requiredBytes-1, true)
	if _, err := over.snapshotCache.Get(context.Background(), cachePull); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("budget %d error = %v, want ErrSnapshotLimit", fullPlan.requiredBytes-1, err)
	}
}

func TestBuildSnapshotUsesExporterLabelLimits(t *testing.T) {
	tests := []struct {
		name          string
		collector     Collector
		maxLabels     int
		maxLabelBytes int
		want          error
	}{
		{
			name: "custom collector exact boundary",
			collector: snapshotStaticCollector{name: "fast", collectTo: func(app SnapshotAppender) error {
				return app.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "route", Value: "/v1"}})
			}},
			maxLabels:     4,
			maxLabelBytes: 55,
		},
		{
			name: "custom collector count one over",
			collector: snapshotStaticCollector{name: "fast", collectTo: func(app SnapshotAppender) error {
				return app.AppendScalar("value", Gauge, 1, []SnapshotLabel{{Name: "route", Value: "/v1"}, {Name: "method", Value: "GET"}})
			}},
			maxLabels:     4,
			maxLabelBytes: 1 << 10,
			want:          ErrSnapshotLimit,
		},
		{
			name:          "legacy map bytes one over",
			collector:     snapshotLegacyCollector{name: "legacy", metrics: []Metric{{Name: "value", MetricType: Gauge, Labels: map[string]string{"route": "/v12"}}}},
			maxLabels:     32,
			maxLabelBytes: 55,
			want:          ErrSnapshotLimit,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, err := NewManager(Config{
				Namespace:   "app",
				Subsystem:   "test",
				ServiceName: "svc",
				InstanceIP:  "127.0.0.1",
				PrometheusExporter: &PrometheusExporterConfig{
					ListenAddress:          "127.0.0.1:0",
					MaxLabelsPerSeries:     tt.maxLabels,
					MaxLabelBytesPerSeries: tt.maxLabelBytes,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			manager.RegisterCollector(tt.collector)
			snapshot, err := manager.(*managerImpl).buildSnapshot(context.Background())
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if tt.want == nil && (snapshot == nil || businessSnapshotSampleCount(snapshot) != 1) {
				t.Fatalf("snapshot = %#v, want one sample", snapshot)
			}
		})
	}
}

func TestSnapshotAppenderPublicContract(t *testing.T) {
	var _ SnapshotAppender = (*snapshotBuilder)(nil)
	var _ snapshotPairAppender = (*snapshotBuilder)(nil)
	var _ SnapshotCollector = snapshotStaticCollector{}
}
