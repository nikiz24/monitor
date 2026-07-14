package monitor

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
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

func sampleLabels(s *snapshot, sample snapshotSample) []snapshotLabel {
	start := int(sample.LabelStart)
	return s.Labels[start : start+int(sample.LabelCount)]
}

func TestSnapshotBuilderSortsCanonicalLayout(t *testing.T) {
	common := []SnapshotLabel{{Name: "zone", Value: "west"}, {Name: "instance", Value: "127.0.0.1"}}
	b, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Unix(1234, 567),
		namespace:    "ns",
		subsystem:    "sub",
		commonLabels: common,
	})
	if err != nil {
		t.Fatal(err)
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

func TestSnapshotBuilderLimitIsAtomic(t *testing.T) {
	b := newTestSnapshotBuilder(t)
	if err := b.AppendScalar("kept", Gauge, 1, nil); err != nil {
		t.Fatal(err)
	}
	b.maxBytes = b.estimatedBytes + 1
	if err := b.AppendScalar("rejected", Gauge, 2, []SnapshotLabel{{Name: "large", Value: "a large value"}}); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("limit error = %v, want ErrSnapshotLimit", err)
	}
	s, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Families) != 1 || len(s.Samples) != 1 || s.Families[0].Name != "app_test_kept" {
		t.Fatalf("partial rejected series remained: families=%#v samples=%#v", s.Families, s.Samples)
	}
}

func TestSnapshotBuilderBaseEstimateBoundaries(t *testing.T) {
	const conservativeBase = int64(256)
	config := snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 123),
		namespace:  "app",
		subsystem:  "test",
	}

	config.maxBytes = conservativeBase - 1
	if b, err := newSnapshotBuilder(config); b != nil || !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("below-base builder=%v error=%v, want nil ErrSnapshotLimit", b, err)
	}

	config.maxBytes = conservativeBase
	b, err := newSnapshotBuilder(config)
	if err != nil {
		t.Fatalf("exact-base builder rejected: %v", err)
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

	config.maxBytes = conservativeBase + firstCharge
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
	if first.EstimatedBytes != config.maxBytes || len(first.Families) != 1 || len(first.Samples) != 1 {
		t.Fatalf("first snapshot=%#v, want one sample at %d estimated bytes", first, config.maxBytes)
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
	if len(s.Families) != 2 {
		t.Fatalf("families = %#v, want fast and legacy", s.Families)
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
	if len(s.Families) != 2 || len(s.Samples) != 2 {
		t.Fatalf("snapshot families=%#v samples=%#v", s.Families, s.Samples)
	}
	for i, family := range s.Families {
		if family.Name == "app_test_requests_total" {
			if got := sampleLabels(s, s.Samples[i])[0].Value; got != "/v1" {
				t.Fatalf("legacy map mutated snapshot: %q", got)
			}
		}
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
	if len(s.Families) != 2 || s.Families[0].Name != "app_test_latency" || s.Families[1].Name != "app_test_size" || len(s.Samples) != 3 {
		t.Fatalf("snapshot families=%#v samples=%#v", s.Families, s.Samples)
	}
	if got := []uint64{s.Samples[0].Histogram.GetSampleCount(), s.Samples[1].Histogram.GetSampleCount()}; !reflect.DeepEqual(got, []uint64{2, 3}) {
		t.Fatalf("histogram counts = %v, want [2 3]", got)
	}
	if got := s.Samples[0].Histogram.Bucket; len(got) != 2 || got[0].GetUpperBound() != 1 || got[1].GetUpperBound() != 2 {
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

func TestBuildSnapshotUsesExporterByteLimit(t *testing.T) {
	manager, err := NewManager(Config{
		Namespace:   "app",
		Subsystem:   "test",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress:    "127.0.0.1:0",
			MaxSnapshotBytes: 1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s, err := manager.(*managerImpl).buildSnapshot(context.Background()); s != nil || !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("snapshot=%v error=%v, want nil ErrSnapshotLimit", s, err)
	}
}

func TestSnapshotAppenderPublicContract(t *testing.T) {
	var _ SnapshotAppender = (*snapshotBuilder)(nil)
	var _ snapshotPairAppender = (*snapshotBuilder)(nil)
	var _ SnapshotCollector = snapshotStaticCollector{}
}
