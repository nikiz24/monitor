package monitor

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
	"unsafe"
	"weak"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func TestEncodeExpositionScalarRoundTrip(t *testing.T) {
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 123),
		namespace:  "app",
		subsystem:  "prod",
		commonLabels: []snapshotLabel{
			{Name: "_instance_", Value: "10.0.0.1"},
			{Name: "instance", Value: "instance\\with\nline"},
			{Name: "_target_", Value: "服务"},
			{Name: "custom", Value: ""},
		},
		maxBytes: 16 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := builder.AppendScalar("requests_total", Counter, 3, []snapshotLabel{
		{Name: "quote", Value: `say "hello"`},
		{Name: "route", Value: "/v1\nnext\\part"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := builder.AppendScalar("temperature", Gauge, -1.5, []snapshotLabel{
		{Name: "room", Value: "lab"},
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planExposition(snapshot, 16<<20)
	if err != nil {
		t.Fatal(err)
	}

	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	if int64(cap(snapshot.textPayload)) != plan.textCapacity || cap(snapshot.gzipPayload) != len(snapshot.gzipPayload) || int64(cap(snapshot.gzipPayload)) > plan.gzipCapacity {
		t.Fatalf("retained capacities = %d/%d, planned text/gzip maxima %d/%d", cap(snapshot.textPayload), cap(snapshot.gzipPayload), plan.textCapacity, plan.gzipCapacity)
	}
	retained := snapshot.EstimatedBytes + int64(cap(snapshot.textPayload)) + int64(cap(snapshot.gzipPayload))
	if retained > plan.requiredBytes {
		t.Fatalf("retained bytes = %d, required budget = %d", retained, plan.requiredBytes)
	}
	t.Logf("canonical=%d text_len/cap=%d/%d gzip_len/cap=%d/%d dto_working=%d required=%d retained=%d",
		snapshot.EstimatedBytes, len(snapshot.textPayload), cap(snapshot.textPayload), len(snapshot.gzipPayload), cap(snapshot.gzipPayload), plan.dtoWorkingBytes, plan.requiredBytes, retained)
	families := parseExposition(t, snapshot.textPayload)
	assertScalarFamily(t, families["app_prod_requests_total"], dto.MetricType_COUNTER, 3, map[string]string{
		"_instance_": "10.0.0.1",
		"instance":   "instance\\with\nline",
		"_target_":   "服务",
		"custom":     "",
		"quote":      `say "hello"`,
		"route":      "/v1\nnext\\part",
	})
	assertScalarFamily(t, families["app_prod_temperature"], dto.MetricType_GAUGE, -1.5, map[string]string{
		"_instance_": "10.0.0.1",
		"instance":   "instance\\with\nline",
		"_target_":   "服务",
		"custom":     "",
		"room":       "lab",
	})
	if strings.Contains(string(snapshot.textPayload), "__name__=") {
		t.Fatal("__name__ emitted as an ordinary label")
	}

	zr, err := gzip.NewReader(bytes.NewReader(snapshot.gzipPayload))
	if err != nil {
		t.Fatal(err)
	}
	uncompressed, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if err := zr.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(uncompressed, snapshot.textPayload) {
		t.Fatal("gzip payload does not decompress byte-for-byte to text")
	}
}

func TestEncodeExpositionRetainsExactGzipCapacity(t *testing.T) {
	snapshot := directScalarExpositionSnapshot()
	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.gzipPayload) == 0 || cap(snapshot.gzipPayload) != len(snapshot.gzipPayload) {
		t.Fatalf("gzip len/cap = %d/%d, want a non-empty exact-cap retained payload", len(snapshot.gzipPayload), cap(snapshot.gzipPayload))
	}
}

func TestEncodeOfficialHistogramRoundTrip(t *testing.T) {
	collector := NewHistogramCollector("histograms", nil)
	collector.RegisterHistogram("latency", []float64{1, 2})
	collector.Observe("latency", 0.5)
	collector.Observe("latency", 3)
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Unix(1_700_000_000, 0),
		namespace:    "app",
		subsystem:    "prod",
		commonLabels: []snapshotLabel{{Name: "zone", Value: "west"}},
		maxBytes:     16 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := collector.CollectTo(builder); err != nil {
		t.Fatal(err)
	}
	snapshot, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	canonical := snapshot.Samples[0].Histogram
	if len(canonical.Bucket) != 2 || math.IsInf(canonical.Bucket[len(canonical.Bucket)-1].GetUpperBound(), 1) {
		t.Fatalf("canonical buckets = %#v, want finite buckets only", canonical.Bucket)
	}

	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	family := parseExposition(t, snapshot.textPayload)["app_prod_latency"]
	if family == nil || family.GetType() != dto.MetricType_HISTOGRAM || len(family.Metric) != 1 {
		t.Fatalf("parsed histogram family = %#v", family)
	}
	metric := family.Metric[0]
	histogram := metric.GetHistogram()
	if histogram.GetSampleCount() != 2 || histogram.GetSampleSum() != 3.5 {
		t.Fatalf("histogram count/sum = %d/%v, want 2/3.5", histogram.GetSampleCount(), histogram.GetSampleSum())
	}
	gotBuckets := make(map[float64]uint64, len(histogram.Bucket))
	for _, bucket := range histogram.Bucket {
		gotBuckets[bucket.GetUpperBound()] = bucket.GetCumulativeCount()
	}
	wantBuckets := map[float64]uint64{1: 1, 2: 1, math.Inf(1): 2}
	if !reflect.DeepEqual(gotBuckets, wantBuckets) {
		t.Fatalf("histogram buckets = %#v, want %#v", gotBuckets, wantBuckets)
	}
	if got := labelMap(metric); !reflect.DeepEqual(got, map[string]string{"zone": "west"}) {
		t.Fatalf("histogram labels = %#v", got)
	}
	if metric.TimestampMs != nil {
		t.Fatalf("unexpected timestamp %d", metric.GetTimestampMs())
	}
	if !strings.Contains(string(snapshot.textPayload), `le="+Inf"`) {
		t.Fatalf("text does not contain encoder-generated +Inf bucket:\n%s", snapshot.textPayload)
	}
}

func TestEncodeExpositionExpandsSourceLabelsForScalarAndHistogram(t *testing.T) {
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Unix(1_700_000_000, 0),
		namespace:    "app",
		subsystem:    "prod",
		commonLabels: []snapshotLabel{{Name: "zone", Value: "west"}},
		maxBytes:     16 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceID, err := builder.internSourceLabelSet([]SnapshotLabel{
		{Name: "source", Value: "worker-1"},
		{Name: "_instance_", Value: "source-instance"},
	})
	if err != nil {
		t.Fatal(err)
	}
	appender := sourceSnapshotAppender{builder: builder, sourceLabelSetID: sourceID}
	labels := []SnapshotLabel{{Name: "route", Value: "/v1"}}
	if err := appender.AppendScalar("requests", Gauge, 3, labels); err != nil {
		t.Fatal(err)
	}
	if err := appender.AppendHistogram("latency", testClassicHistogram(2, false), labels); err != nil {
		t.Fatal(err)
	}
	built, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if err := encodeExposition(built, 16<<20); err != nil {
		t.Fatal(err)
	}

	families := parseExposition(t, built.textPayload)
	wantLabels := map[string]string{
		"_instance_": "source-instance",
		"route":      "/v1",
		"source":     "worker-1",
		"zone":       "west",
	}
	assertScalarFamily(t, families["app_prod_requests"], dto.MetricType_GAUGE, 3, wantLabels)
	histogramFamily := families["app_prod_latency"]
	if histogramFamily == nil || len(histogramFamily.Metric) != 1 {
		t.Fatalf("histogram family = %#v, want one metric", histogramFamily)
	}
	if got := labelMap(histogramFamily.Metric[0]); !reflect.DeepEqual(got, wantLabels) {
		t.Fatalf("histogram labels = %#v, want %#v", got, wantLabels)
	}
}

func TestFamilyDTOWorkspaceSharesSourceLabelPairsAcrossSamples(t *testing.T) {
	builder, err := newSnapshotBuilder(snapshotBuildConfig{namespace: "app", subsystem: "prod", maxBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	sourceID, err := builder.internSourceLabelSet([]SnapshotLabel{{Name: "source", Value: "worker-1"}})
	if err != nil {
		t.Fatal(err)
	}
	appender := sourceSnapshotAppender{builder: builder, sourceLabelSetID: sourceID}
	for index, route := range []string{"/a", "/b"} {
		if err := appender.AppendScalar("requests", Gauge, float64(index), []SnapshotLabel{{Name: "route", Value: route}}); err != nil {
			t.Fatal(err)
		}
	}
	built, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	_, plan, err := validateAndEstimateExposition(built)
	if err != nil {
		t.Fatal(err)
	}
	workspace := newFamilyDTOWorkspace(plan)
	family, err := snapshotFamilyDTO(&workspace, built, 0)
	if err != nil {
		t.Fatal(err)
	}
	first := metricLabelPairByName(family.Metric[0], "source")
	second := metricLabelPairByName(family.Metric[1], "source")
	if first == nil || second == nil || first != second {
		t.Fatalf("source LabelPair pointers = %p and %p, want one shared struct", first, second)
	}
}

func metricLabelPairByName(metric *dto.Metric, name string) *dto.LabelPair {
	for _, pair := range metric.Label {
		if pair.GetName() == name {
			return pair
		}
	}
	return nil
}

func TestEncodeExpositionRejectsMalformedSourceLabelBacking(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*snapshot)
		want   error
	}{
		{
			name: "sample ID",
			mutate: func(value *snapshot) {
				value.Samples[0].SourceLabelSetID = 2
			},
		},
		{
			name: "set range",
			mutate: func(value *snapshot) {
				value.SourceLabelSets[0].LabelStart = math.MaxUint32
			},
		},
		{
			name: "business conflict",
			mutate: func(value *snapshot) {
				value.SourceLabels[0].Name = "route"
			},
			want: ErrLabelConflict,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := directScalarExpositionSnapshot()
			value.SourceLabelSets = []snapshotLabelSet{{LabelCount: 1}}
			value.SourceLabels = []snapshotLabel{{Name: "source", Value: "worker-1"}}
			value.Samples[0].SourceLabelSetID = 1
			test.mutate(value)
			err := encodeExposition(value, 16<<20)
			if err == nil {
				t.Fatal("malformed source backing encoded successfully")
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if !strings.Contains(err.Error(), "source") && test.want == nil {
				t.Fatalf("error = %q, want source context", err)
			}
		})
	}
}

func TestEncodeExpositionPreservesSpecialFloatValues(t *testing.T) {
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1_700_000_000, 0),
		namespace:  "app",
		subsystem:  "prod",
		maxBytes:   16 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []struct {
		name  string
		value float64
	}{
		{name: "nan", value: math.NaN()},
		{name: "positive", value: math.Inf(1)},
		{name: "negative", value: math.Inf(-1)},
	} {
		if err := builder.AppendScalar(value.name, Gauge, value.value, nil); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	families := parseExposition(t, snapshot.textPayload)
	if !math.IsNaN(families["app_prod_nan"].Metric[0].GetGauge().GetValue()) ||
		!math.IsInf(families["app_prod_positive"].Metric[0].GetGauge().GetValue(), 1) ||
		!math.IsInf(families["app_prod_negative"].Metric[0].GetGauge().GetValue(), -1) {
		t.Fatalf("special values changed after round trip:\n%s", snapshot.textPayload)
	}
}

func TestEncodeExpositionIsDeterministic(t *testing.T) {
	forward := buildEquivalentExpositionSnapshot(t, false)
	reverse := buildEquivalentExpositionSnapshot(t, true)
	if err := encodeExposition(forward, 16<<20); err != nil {
		t.Fatal(err)
	}
	if err := encodeExposition(reverse, 16<<20); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(forward.textPayload, reverse.textPayload) {
		t.Fatalf("text differs by insertion order:\nforward:\n%s\nreverse:\n%s", forward.textPayload, reverse.textPayload)
	}
	if !bytes.Equal(forward.gzipPayload, reverse.gzipPayload) {
		t.Fatal("gzip differs by insertion order")
	}
	if bytes.Contains(forward.textPayload, []byte(" 1700000000")) {
		t.Fatalf("text contains an explicit timestamp:\n%s", forward.textPayload)
	}
	wantOrder := []string{
		"# TYPE app_prod_alpha gauge\n",
		"app_prod_alpha{a=\"1\",m=\"middle\",y=\"shared\"} 1\n",
		"app_prod_alpha{a=\"1\",m=\"middle\",y=\"shared\",z=\"last-2\"} 2\n",
		"# TYPE app_prod_zeta counter\n",
	}
	offset := 0
	for _, fragment := range wantOrder {
		index := bytes.Index(forward.textPayload[offset:], []byte(fragment))
		if index < 0 {
			t.Fatalf("missing ordered fragment %q in:\n%s", fragment, forward.textPayload)
		}
		offset += index + len(fragment)
	}
}

func TestEncodeExpositionValidatesCanonicalExactlyOnce(t *testing.T) {
	value := directScalarExpositionSnapshot()
	validationCalls := 0
	ops := defaultExpositionOps
	ops.validateCanonical = func(value *snapshot) error {
		validationCalls++
		return validateCanonicalSnapshot(value)
	}
	if err := encodeExpositionWithOps(value, 16<<20, ops); err != nil {
		t.Fatal(err)
	}
	if validationCalls != 1 {
		t.Fatalf("canonical validator calls = %d, want 1", validationCalls)
	}
}

func buildEquivalentExpositionSnapshot(t *testing.T, reverse bool) *snapshot {
	t.Helper()
	common := []snapshotLabel{{Name: "a", Value: "1"}, {Name: "y", Value: "shared"}}
	if reverse {
		common[0], common[1] = common[1], common[0]
	}
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Unix(1_700_000_000, 0),
		namespace:    "app",
		subsystem:    "prod",
		commonLabels: common,
		maxBytes:     16 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	samples := []struct {
		name       string
		metricType MetricType
		value      float64
		labels     []snapshotLabel
	}{
		{name: "alpha", metricType: Gauge, value: 1, labels: []snapshotLabel{{Name: "m", Value: "middle"}}},
		{name: "alpha", metricType: Gauge, value: 2, labels: []snapshotLabel{{Name: "z", Value: "last-2"}, {Name: "m", Value: "middle"}}},
		{name: "zeta", metricType: Counter, value: 3, labels: []snapshotLabel{{Name: "m", Value: "middle"}}},
	}
	if reverse {
		for left, right := 0, len(samples)-1; left < right; left, right = left+1, right-1 {
			samples[left], samples[right] = samples[right], samples[left]
		}
	}
	for _, sample := range samples {
		if err := builder.AppendScalar(sample.name, sample.metricType, sample.value, sample.labels); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestEncodeExpositionRejectsMalformedCanonicalSnapshot(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*snapshot)
		want    error
		message string
	}{
		{
			name: "summary",
			mutate: func(snapshot *snapshot) {
				snapshot.Families[0].MetricType = Summary
			},
			want: ErrUnsupportedSummary,
		},
		{
			name: "unknown type",
			mutate: func(snapshot *snapshot) {
				snapshot.Families[0].MetricType = MetricType(99)
			},
			message: "unsupported metric type 99",
		},
		{
			name: "zero sample family",
			mutate: func(snapshot *snapshot) {
				snapshot.Families[0].SampleCount = 0
			},
			message: "sample range",
		},
		{
			name: "sample range past end",
			mutate: func(snapshot *snapshot) {
				snapshot.Families[0].SampleCount = math.MaxUint32
			},
			message: "sample range",
		},
		{
			name: "sample gap",
			mutate: func(snapshot *snapshot) {
				snapshot.Families[0].SampleStart = 1
			},
			message: "sample range",
		},
		{
			name: "label offset past end",
			mutate: func(snapshot *snapshot) {
				snapshot.Samples[0].LabelStart = math.MaxUint32
			},
			message: "label range",
		},
		{
			name: "nil histogram",
			mutate: func(snapshot *snapshot) {
				snapshot.Families[0].MetricType = Histogram
				snapshot.Samples[0].Histogram = nil
			},
			want: ErrMalformedHistogram,
		},
		{
			name: "scalar histogram data",
			mutate: func(snapshot *snapshot) {
				count := uint64(0)
				sum := float64(0)
				snapshot.Samples[0].Histogram = &dto.Histogram{SampleCount: &count, SampleSum: &sum}
			},
			message: "has histogram data",
		},
		{
			name: "duplicate common labels",
			mutate: func(snapshot *snapshot) {
				snapshot.CommonLabels = []snapshotLabel{{Name: "zone", Value: "a"}, {Name: "zone", Value: "b"}}
			},
			want: ErrLabelConflict,
		},
		{
			name: "common sample conflict",
			mutate: func(snapshot *snapshot) {
				snapshot.CommonLabels = []snapshotLabel{{Name: "route", Value: "common"}}
			},
			want: ErrLabelConflict,
		},
		{
			name: "reserved name label",
			mutate: func(snapshot *snapshot) {
				snapshot.Labels[0].Name = "__name__"
			},
			want: ErrLabelConflict,
		},
		{
			name: "duplicate sample labels",
			mutate: func(snapshot *snapshot) {
				snapshot.Labels = []snapshotLabel{{Name: "route", Value: "a"}, {Name: "route", Value: "b"}}
				snapshot.Samples[0].LabelCount = 2
			},
			want: ErrLabelConflict,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot := directScalarExpositionSnapshot()
			test.mutate(snapshot)
			snapshot.textPayload = []byte("old text")
			snapshot.gzipPayload = []byte("old gzip")
			err := encodeExposition(snapshot, 16<<20)
			if err == nil {
				t.Fatal("malformed snapshot encoded successfully")
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if test.message != "" && !strings.Contains(err.Error(), test.message) {
				t.Fatalf("error = %q, want substring %q", err, test.message)
			}
			if snapshot.textPayload != nil || snapshot.gzipPayload != nil {
				t.Fatalf("failed encode retained payloads %q/%q", snapshot.textPayload, snapshot.gzipPayload)
			}
		})
	}
}

func directScalarExpositionSnapshot() *snapshot {
	return &snapshot{
		Families:       []snapshotFamily{{Name: "metric", MetricType: Gauge, SampleCount: 1}},
		Samples:        []snapshotSample{{Value: 1, LabelCount: 1}},
		Labels:         []snapshotLabel{{Name: "route", Value: "/v1"}},
		EstimatedBytes: 256,
	}
}

func TestEncodeExpositionClearsPayloadsOnEveryStageError(t *testing.T) {
	wantErr := errors.New("injected exposition failure")
	tests := []struct {
		name     string
		makeOps  func(*snapshot, expositionPlan) expositionOps
		want     error
		contains string
	}{
		{
			name: "encoder factory",
			makeOps: func(*snapshot, expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newEncoder = func(io.Writer) (expositionEncoder, error) { return nil, wantErr }
				return ops
			},
			want: wantErr,
		},
		{
			name: "encoder encode",
			makeOps: func(*snapshot, expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newEncoder = func(io.Writer) (expositionEncoder, error) {
					return &injectedExpositionEncoder{encodeErr: wantErr}, nil
				}
				return ops
			},
			want: wantErr,
		},
		{
			name: "encoder close",
			makeOps: func(*snapshot, expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newEncoder = func(io.Writer) (expositionEncoder, error) {
					return &injectedExpositionEncoder{closeErr: wantErr}, nil
				}
				return ops
			},
			want: wantErr,
		},
		{
			name: "text capacity",
			makeOps: func(_ *snapshot, plan expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newEncoder = func(writer io.Writer) (expositionEncoder, error) {
					return &injectedExpositionEncoder{writer: writer, writeBytes: int(plan.textCapacity) + 1}, nil
				}
				return ops
			},
			want: ErrSnapshotLimit,
		},
		{
			name: "gzip factory",
			makeOps: func(*snapshot, expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newGzipWriter = func(io.Writer) (expositionWriteCloser, error) { return nil, wantErr }
				return ops
			},
			want: wantErr,
		},
		{
			name: "gzip write",
			makeOps: func(*snapshot, expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newGzipWriter = func(io.Writer) (expositionWriteCloser, error) {
					return &injectedExpositionWriteCloser{writeErr: wantErr}, nil
				}
				return ops
			},
			want: wantErr,
		},
		{
			name: "gzip short write",
			makeOps: func(*snapshot, expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newGzipWriter = func(io.Writer) (expositionWriteCloser, error) {
					return &injectedExpositionWriteCloser{shortWrite: true}, nil
				}
				return ops
			},
			want: io.ErrShortWrite,
		},
		{
			name: "gzip close",
			makeOps: func(*snapshot, expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newGzipWriter = func(io.Writer) (expositionWriteCloser, error) {
					return &injectedExpositionWriteCloser{closeErr: wantErr}, nil
				}
				return ops
			},
			want: wantErr,
		},
		{
			name: "gzip capacity",
			makeOps: func(_ *snapshot, plan expositionPlan) expositionOps {
				ops := defaultExpositionOps
				ops.newGzipWriter = func(writer io.Writer) (expositionWriteCloser, error) {
					return &injectedExpositionWriteCloser{writer: writer, writeBytes: int(plan.gzipCapacity) + 1}, nil
				}
				return ops
			},
			want: ErrSnapshotLimit,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot := directScalarExpositionSnapshot()
			plan, err := planExposition(snapshot, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			snapshot.textPayload = make([]byte, 8, 128)
			snapshot.gzipPayload = make([]byte, 8, 256)
			ops := test.makeOps(snapshot, plan)
			originalNewEncoder := ops.newEncoder
			ops.newEncoder = func(writer io.Writer) (expositionEncoder, error) {
				if snapshot.textPayload != nil || snapshot.gzipPayload != nil {
					t.Fatal("old payloads were not cleared before encoding")
				}
				return originalNewEncoder(writer)
			}
			err = encodeExpositionWithOps(snapshot, 16<<20, ops)
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if test.contains != "" && !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("error = %q, want substring %q", err, test.contains)
			}
			if snapshot.textPayload != nil || snapshot.gzipPayload != nil {
				t.Fatalf("failed encode retained payloads %q/%q", snapshot.textPayload, snapshot.gzipPayload)
			}
		})
	}
}

type injectedExpositionEncoder struct {
	writer     io.Writer
	writeBytes int
	encodeErr  error
	closeErr   error
}

func (e *injectedExpositionEncoder) Encode(*dto.MetricFamily) error {
	if e.writeBytes > 0 {
		_, err := e.writer.Write(make([]byte, e.writeBytes))
		return err
	}
	return e.encodeErr
}

func (e *injectedExpositionEncoder) Close() error { return e.closeErr }

type injectedExpositionWriteCloser struct {
	writer     io.Writer
	writeBytes int
	writeErr   error
	closeErr   error
	shortWrite bool
}

func (w *injectedExpositionWriteCloser) Write(payload []byte) (int, error) {
	if w.writeBytes > 0 {
		return w.writer.Write(make([]byte, w.writeBytes))
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if w.shortWrite {
		return len(payload) / 2, nil
	}
	return len(payload), nil
}

func (w *injectedExpositionWriteCloser) Close() error { return w.closeErr }

func TestEncodeExpositionBudgetBoundaryUsesBackingCapacity(t *testing.T) {
	snapshot := directScalarExpositionSnapshot()
	plan, err := planExposition(snapshot, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := encodeExposition(snapshot, plan.requiredBytes); err != nil {
		t.Fatalf("exact budget %d rejected: %v", plan.requiredBytes, err)
	}
	retained := snapshot.EstimatedBytes + int64(cap(snapshot.textPayload)) + int64(cap(snapshot.gzipPayload))
	if retained > plan.requiredBytes {
		t.Fatalf("retained bytes = %d, max = %d", retained, plan.requiredBytes)
	}
	if int64(cap(snapshot.textPayload)) != plan.textCapacity || int64(cap(snapshot.gzipPayload)) != plan.gzipCapacity {
		t.Fatalf("retained capacities = %d/%d, planned = %d/%d", cap(snapshot.textPayload), cap(snapshot.gzipPayload), plan.textCapacity, plan.gzipCapacity)
	}
	if cap(snapshot.gzipPayload) == len(snapshot.gzipPayload) {
		t.Fatalf("exact-budget encode unexpectedly compacted gzip len/cap %d/%d", len(snapshot.gzipPayload), cap(snapshot.gzipPayload))
	}
	t.Logf("exact budget=%d retained=%d text=%d/%d gzip=%d/%d dto_working=%d", plan.requiredBytes, retained,
		len(snapshot.textPayload), cap(snapshot.textPayload), len(snapshot.gzipPayload), cap(snapshot.gzipPayload), plan.dtoWorkingBytes)
	if err := encodeExposition(snapshot, plan.requiredBytes-1); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("one-below budget error = %v, want ErrSnapshotLimit", err)
	}
	if snapshot.textPayload != nil || snapshot.gzipPayload != nil {
		t.Fatal("one-below failure retained payload")
	}
}

func TestEncodeExpositionRejectsUnsafeBudgetsAndEscapedOutput(t *testing.T) {
	for _, maxBytes := range []int64{0, -1} {
		snapshot := directScalarExpositionSnapshot()
		if err := encodeExposition(snapshot, maxBytes); !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("maxBytes=%d error=%v, want ErrSnapshotLimit", maxBytes, err)
		}
	}
	overflow := directScalarExpositionSnapshot()
	overflow.EstimatedBytes = math.MaxInt64
	if err := encodeExposition(overflow, math.MaxInt64); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("overflow error = %v, want ErrSnapshotLimit", err)
	}

	escaped := directScalarExpositionSnapshot()
	escaped.Labels[0].Value = strings.Repeat("\\\"\n", 100_000)
	fullPlan, err := planExposition(escaped, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	if fullPlan.textCapacity <= int64(len(escaped.Labels[0].Value)) {
		t.Fatalf("escaped text bound = %d, raw value bytes = %d", fullPlan.textCapacity, len(escaped.Labels[0].Value))
	}
	limitedBudget := escaped.EstimatedBytes + gzipWorkingMemoryEstimate + 64
	if err := encodeExposition(escaped, limitedBudget); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("escaped output budget error = %v, want ErrSnapshotLimit", err)
	}
	if escaped.textPayload != nil || escaped.gzipPayload != nil {
		t.Fatal("escaped output failure retained payload")
	}
}

func TestEncodeExpositionReplacesBackingAndFailedReencodeClearsIt(t *testing.T) {
	snapshot := directScalarExpositionSnapshot()
	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	oldText := snapshot.textPayload
	oldGzip := snapshot.gzipPayload
	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	if unsafe.SliceData(snapshot.textPayload) == unsafe.SliceData(oldText) || unsafe.SliceData(snapshot.gzipPayload) == unsafe.SliceData(oldGzip) {
		t.Fatal("successful re-encode reused an old retained backing")
	}
	if !bytes.Equal(snapshot.textPayload, oldText) || !bytes.Equal(snapshot.gzipPayload, oldGzip) {
		t.Fatal("equivalent re-encode changed payload bytes")
	}

	wantErr := errors.New("failed re-encode")
	ops := defaultExpositionOps
	ops.newEncoder = func(io.Writer) (expositionEncoder, error) {
		return &injectedExpositionEncoder{encodeErr: wantErr}, nil
	}
	if err := encodeExpositionWithOps(snapshot, 16<<20, ops); !errors.Is(err, wantErr) {
		t.Fatalf("failed re-encode error = %v, want %v", err, wantErr)
	}
	if snapshot.textPayload != nil || snapshot.gzipPayload != nil {
		t.Fatal("failed re-encode retained old or partial payload")
	}
	// Keep the old slices live through the replacement checks so allocator
	// reuse cannot make the pointer assertion vacuous.
	if len(oldText) == 0 || len(oldGzip) == 0 {
		t.Fatal("old payload unexpectedly empty")
	}
}

func TestEncodeExpositionDoesNotPoolReplacedLargePayloads(t *testing.T) {
	snapshot, oldText, oldGzip := replaceLargeExpositionPayloads(t)
	for range 2 {
		runtime.GC()
	}
	if oldText.Value() != nil || oldGzip.Value() != nil {
		t.Fatal("replaced payload backing larger than 1 MiB remains reachable")
	}
	runtime.KeepAlive(snapshot)
}

func replaceLargeExpositionPayloads(t *testing.T) (*snapshot, weak.Pointer[byte], weak.Pointer[byte]) {
	t.Helper()
	snapshot := directScalarExpositionSnapshot()
	snapshot.Labels[0].Value = strings.Repeat("large-payload\\\"\n", 64_000)
	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	if cap(snapshot.textPayload) <= 1<<20 || cap(snapshot.gzipPayload) != len(snapshot.gzipPayload) {
		t.Fatalf("payload capacities = %d/%d, want large identity and exact gzip", cap(snapshot.textPayload), cap(snapshot.gzipPayload))
	}
	oldText := weak.Make(unsafe.SliceData(snapshot.textPayload))
	oldGzip := weak.Make(unsafe.SliceData(snapshot.gzipPayload))
	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	return snapshot, oldText, oldGzip
}

func TestDTOTypeRejectsUnsupportedTypes(t *testing.T) {
	if _, err := dtoType(Summary); !errors.Is(err, ErrUnsupportedSummary) {
		t.Fatalf("Summary error = %v, want ErrUnsupportedSummary", err)
	}
	if _, err := dtoType(MetricType(99)); err == nil || !strings.Contains(err.Error(), "unsupported metric type 99") {
		t.Fatalf("unknown type error = %v", err)
	}
}

func TestEncodeExposition100000SeriesMemoryBudget(t *testing.T) {
	const maxBytes = int64(128 << 20)
	collector := newTask5LabeledCounterCollector(100_000)
	snapshot, err := buildTask5LabeledCounterSnapshot(collector)
	if err != nil {
		t.Fatal(err)
	}
	collector = nil
	plan, err := planExposition(snapshot, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if plan.requiredBytes > maxBytes {
		t.Fatalf("planned construction peak = %d, max = %d", plan.requiredBytes, maxBytes)
	}

	allocs, measured := measuredAllocsPerRun(1, func() {
		if err := encodeExposition(snapshot, maxBytes); err != nil {
			panic(err)
		}
	})
	if measured && allocs > 1_000 {
		t.Fatalf("100K encode allocated %.0f objects, want constant-family allocation rather than per-series escaping", allocs)
	}

	snapshot.textPayload = nil
	snapshot.gzipPayload = nil
	runtime.GC()
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := encodeExposition(snapshot, maxBytes); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	totalAllocated := after.TotalAlloc - before.TotalAlloc
	heapGrowth := after.HeapAlloc - before.HeapAlloc
	retained := snapshot.EstimatedBytes + int64(cap(snapshot.textPayload)) + int64(cap(snapshot.gzipPayload))
	if retained > maxBytes {
		t.Fatalf("100K retained canonical+text+gzip = %d, max = %d", retained, maxBytes)
	}
	retiredSelectedPayload := max(int64(cap(snapshot.textPayload)), int64(cap(snapshot.gzipPayload)))
	if retained+retiredSelectedPayload > maxBytes {
		t.Fatalf("100K current plus one retired selected payload = %d, max = %d", retained+retiredSelectedPayload, maxBytes)
	}
	if totalAllocated > uint64(maxBytes) || heapGrowth > uint64(maxBytes) {
		t.Fatalf("100K encode allocated/grew heap %d/%d, max evidence threshold %d", totalAllocated, heapGrowth, maxBytes)
	}
	t.Logf("100K exposition: canonical=%d text=%d/%d gzip=%d/%d retained=%d current_plus_retired=%d planned_peak=%d dto_working=%d allocations=%.0f TotalAlloc=%d HeapAlloc=%d",
		snapshot.EstimatedBytes, len(snapshot.textPayload), cap(snapshot.textPayload), len(snapshot.gzipPayload), cap(snapshot.gzipPayload), retained,
		retained+retiredSelectedPayload, plan.requiredBytes, plan.dtoWorkingBytes, allocs, totalAllocated, heapGrowth)

	runtime.ReadMemStats(&before)
	if err := encodeExposition(snapshot, snapshot.EstimatedBytes+1); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("100K over-budget error = %v, want ErrSnapshotLimit", err)
	}
	runtime.ReadMemStats(&after)
	rejectAllocated := after.TotalAlloc - before.TotalAlloc
	if rejectAllocated > 1<<20 {
		t.Fatalf("100K over-budget preflight allocated %d bytes, want at most 1 MiB", rejectAllocated)
	}
	if snapshot.textPayload != nil || snapshot.gzipPayload != nil {
		t.Fatal("100K over-budget preflight retained payload")
	}
	t.Logf("100K over-budget preflight TotalAlloc=%d", rejectAllocated)
	runtime.KeepAlive(snapshot)
}

var benchmarkExpositionSnapshotSink *snapshot

func BenchmarkEncodeExposition100000Series(b *testing.B) {
	collector := newTask5LabeledCounterCollector(100_000)
	snapshot, err := buildTask5LabeledCounterSnapshot(collector)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := encodeExposition(snapshot, 128<<20); err != nil {
			b.Fatal(err)
		}
	}
	benchmarkExpositionSnapshotSink = snapshot
}

func TestEncodeExposition100000FamiliesAllocationBudget(t *testing.T) {
	const maxBytes = int64(128 << 20)
	snapshot := syntheticManyFamilySnapshot(t, 100_000)
	plan, err := planExposition(snapshot, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if plan.requiredBytes > maxBytes {
		t.Fatalf("planned construction peak = %d, max = %d", plan.requiredBytes, maxBytes)
	}

	allocs := float64(-1)
	if !raceInstrumentedBuild() {
		var measured bool
		allocs, measured = measuredAllocsPerRun(1, func() {
			if err := encodeExposition(snapshot, maxBytes); err != nil {
				panic(err)
			}
		})
		if measured && allocs > 1_000 {
			t.Fatalf("100K one-sample families allocated %.0f objects, want at most 1000 with reusable DTO workspace", allocs)
		}
	}

	snapshot.textPayload = nil
	snapshot.gzipPayload = nil
	previousGCPercent := debug.SetGCPercent(100)
	defer debug.SetGCPercent(previousGCPercent)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := encodeExposition(snapshot, maxBytes); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	totalAllocated := after.TotalAlloc - before.TotalAlloc
	gcCycles := after.NumGC - before.NumGC
	retained := snapshot.EstimatedBytes + int64(cap(snapshot.textPayload)) + int64(cap(snapshot.gzipPayload))
	if retained > maxBytes || plan.requiredBytes > maxBytes {
		t.Fatalf("100K families retained/peak = %d/%d, max = %d", retained, plan.requiredBytes, maxBytes)
	}
	if totalAllocated > uint64(maxBytes) {
		t.Fatalf("100K families TotalAlloc = %d, max evidence threshold = %d", totalAllocated, maxBytes)
	}
	if !raceInstrumentedBuild() && gcCycles > 1 {
		t.Fatalf("100K families triggered %d GC cycles during encoding, want at most 1", gcCycles)
	}
	t.Logf("100K families: canonical=%d text=%d/%d gzip=%d/%d retained=%d planned_peak=%d dto_working=%d allocations=%.0f TotalAlloc=%d GC=%d",
		snapshot.EstimatedBytes, len(snapshot.textPayload), cap(snapshot.textPayload), len(snapshot.gzipPayload), cap(snapshot.gzipPayload), retained,
		plan.requiredBytes, plan.dtoWorkingBytes, allocs, totalAllocated, gcCycles)

	first := syntheticManyFamilySnapshot(t, 100)
	second := syntheticManyFamilySnapshot(t, 100)
	if err := encodeExposition(first, maxBytes); err != nil {
		t.Fatal(err)
	}
	if err := encodeExposition(second, maxBytes); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.textPayload, second.textPayload) || !bytes.Equal(first.gzipPayload, second.gzipPayload) {
		t.Fatal("equivalent many-family snapshots encoded non-deterministically")
	}
	if families := parseExposition(t, first.textPayload); len(families) != 100 {
		t.Fatalf("parsed %d families, want 100", len(families))
	}
	runtime.KeepAlive(snapshot)
}

func raceInstrumentedBuild() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key == "-race" {
			return setting.Value == "true"
		}
	}
	return false
}

func syntheticManyFamilySnapshot(t testing.TB, families int) *snapshot {
	t.Helper()
	result := &snapshot{
		Families:       make([]snapshotFamily, families),
		Samples:        make([]snapshotSample, families),
		EstimatedBytes: snapshotBaseEstimate,
	}
	for index := range families {
		name := fmt.Sprintf("family_%06d", index)
		result.Families[index] = snapshotFamily{
			Name:        name,
			MetricType:  Gauge,
			SampleStart: uint32(index),
			SampleCount: 1,
		}
		result.Samples[index].Value = float64(index)
		familyBytes, ok := addEstimate(snapshotFamilyEstimate+snapshotSampleEstimate, int64(len(name)))
		if !ok {
			t.Fatal(ErrSnapshotLimit)
		}
		result.EstimatedBytes, ok = addEstimate(result.EstimatedBytes, familyBytes)
		if !ok {
			t.Fatal(ErrSnapshotLimit)
		}
	}
	return result
}

func BenchmarkEncodeExposition100000Families(b *testing.B) {
	snapshot := syntheticManyFamilySnapshot(b, 100_000)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := encodeExposition(snapshot, 128<<20); err != nil {
			b.Fatal(err)
		}
	}
	benchmarkExpositionSnapshotSink = snapshot
}

func TestEncodeExpositionReusesWorkspaceAcrossMixedFamilies(t *testing.T) {
	snapshot := mixedFamilyExpositionSnapshot(t)
	plan, err := planExposition(snapshot, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	if plan.dtoWorkspace.metricCapacity != 2 || plan.dtoWorkspace.labelPairCapacity != 3 ||
		plan.dtoWorkspace.labelPointerCapacity != 4 ||
		plan.dtoWorkspace.counterCapacity != 2 || plan.dtoWorkspace.gaugeCapacity != 1 {
		t.Fatalf("workspace plan = %#v, want metrics=2 label_pairs=3 label_pointers=4 counters=2 gauges=1", plan.dtoWorkspace)
	}
	workspace := newFamilyDTOWorkspace(plan.dtoWorkspace)
	checker := &mixedFamilyCheckingEncoder{t: t, wantTypes: []dto.MetricType{
		dto.MetricType_COUNTER,
		dto.MetricType_GAUGE,
		dto.MetricType_HISTOGRAM,
		dto.MetricType_GAUGE,
	}}
	for familyIndex := range snapshot.Families {
		if err := encodeSnapshotFamily(checker, &workspace, snapshot, familyIndex); err != nil {
			t.Fatal(err)
		}
		assertFamilyDTOWorkspaceCleared(t, &workspace)
	}
	if checker.calls != len(snapshot.Families) {
		t.Fatalf("checked %d families, want %d", checker.calls, len(snapshot.Families))
	}

	if err := encodeExposition(snapshot, 16<<20); err != nil {
		t.Fatal(err)
	}
	families := parseExposition(t, snapshot.textPayload)
	counter := families["app_reuse_a_counter"]
	if counter == nil || counter.GetType() != dto.MetricType_COUNTER || len(counter.Metric) != 2 {
		t.Fatalf("counter family = %#v", counter)
	}
	if counter.Metric[0].GetCounter().GetValue() != 1 || counter.Metric[1].GetCounter().GetValue() != 2 ||
		!reflect.DeepEqual(labelMap(counter.Metric[0]), map[string]string{"common": "shared", "id": "a"}) ||
		!reflect.DeepEqual(labelMap(counter.Metric[1]), map[string]string{"common": "shared", "id": "b"}) {
		t.Fatalf("counter metrics leaked workspace state: %#v", counter.Metric)
	}
	assertScalarFamily(t, families["app_reuse_b_gauge"], dto.MetricType_GAUGE, -3.5, map[string]string{
		"common": "shared",
		"room":   "lab",
	})
	histogram := families["app_reuse_c_histogram"].Metric[0]
	if histogram.GetHistogram().GetSampleCount() != 2 || histogram.GetHistogram().GetSampleSum() != 3 ||
		!reflect.DeepEqual(labelMap(histogram), map[string]string{"common": "shared", "kind": "latency"}) {
		t.Fatalf("histogram leaked workspace state: %#v", histogram)
	}
	assertScalarFamily(t, families["app_reuse_d_gauge"], dto.MetricType_GAUGE, 9, map[string]string{"common": "shared"})
}

func TestFamilyDTOWorkspaceSharesCommonLabelPairsAcrossSamples(t *testing.T) {
	snapshot := mixedFamilyExpositionSnapshot(t)
	plan, err := planExposition(snapshot, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := plan.dtoWorkspace.labelPairCapacity, 3; got != want {
		t.Fatalf("label pair struct capacity = %d, want %d with one shared common pair", got, want)
	}
	workspace := newFamilyDTOWorkspace(plan.dtoWorkspace)
	family, err := snapshotFamilyDTO(&workspace, snapshot, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(family.Metric) != 2 || len(family.Metric[0].Label) != 2 || len(family.Metric[1].Label) != 2 {
		t.Fatalf("unexpected family label topology: %#v", family.Metric)
	}
	if family.Metric[0].Label[0] != family.Metric[1].Label[0] {
		t.Fatal("common label pair was duplicated across samples")
	}
}

func TestExpositionWorkspaceChunksLargeMetricFamilyWithoutRepeatingMetadata(t *testing.T) {
	collector := newTask5LabeledCounterCollector(10_001)
	snapshot, err := buildTask5LabeledCounterSnapshot(collector)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planExposition(snapshot, 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := plan.dtoWorkspace.metricCapacity, 10_000; got != want {
		t.Fatalf("metric workspace capacity = %d, want bounded chunk %d", got, want)
	}
	if got, want := plan.dtoWorkspace.labelPairCapacity, 30_000; got != want {
		t.Fatalf("label pair workspace capacity = %d, want bounded chunk %d", got, want)
	}
	if err := encodeExposition(snapshot, 128<<20); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(snapshot.textPayload), "# TYPE bench_snapshot_requests_total counter\n"); got != 1 {
		t.Fatalf("TYPE metadata lines = %d, want 1", got)
	}
	families := parseExposition(t, snapshot.textPayload)
	if got := len(families["bench_snapshot_requests_total"].Metric); got != 10_001 {
		t.Fatalf("parsed samples = %d, want 10001", got)
	}
}

func TestExpositionMetadataWriterFiltersFragmentedHelpAndType(t *testing.T) {
	input := []byte("# HELP family_total generated help\n# TYPE family_total counter\nfamily_total 1\n")
	want := "family_total 1\n"
	for split := 0; split <= len(input); split++ {
		t.Run(fmt.Sprintf("split_%d", split), func(t *testing.T) {
			var output bytes.Buffer
			writer := &expositionMetadataWriter{writer: &output}
			writer.beginChunk(true)
			for _, fragment := range [][]byte{input[:split], input[split:]} {
				n, err := writer.Write(fragment)
				if err != nil || n != len(fragment) {
					t.Fatalf("Write(%q) = %d/%v, want %d/nil", fragment, n, err, len(fragment))
				}
			}
			if got := output.String(); got != want {
				t.Fatalf("filtered output = %q, want %q", got, want)
			}
		})
	}

	var output bytes.Buffer
	writer := &expositionMetadataWriter{writer: &output}
	writer.beginChunk(true)
	for _, value := range input {
		if n, err := writer.Write([]byte{value}); err != nil || n != 1 {
			t.Fatalf("single-byte Write(%q) = %d/%v, want 1/nil", value, n, err)
		}
	}
	if got := output.String(); got != want {
		t.Fatalf("single-byte filtered output = %q, want %q", got, want)
	}
}

func TestExpositionMetadataWriterPropagatesShortWriteAndError(t *testing.T) {
	metadata := "# HELP family_total generated help\n# TYPE family_total counter\n"
	sample := "family_total 1\n"
	input := []byte(metadata + sample)
	wantErr := errors.New("downstream failed")
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "short write"},
		{name: "partial error", err: wantErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sink := &limitedMetadataSink{limit: 3, err: tt.err}
			writer := &expositionMetadataWriter{writer: sink}
			writer.beginChunk(true)
			n, err := writer.Write(input)
			wantWriteErr := tt.err
			if wantWriteErr == nil {
				wantWriteErr = io.ErrShortWrite
			}
			if !errors.Is(err, wantWriteErr) {
				t.Fatalf("Write error = %v, want %v", err, wantWriteErr)
			}
			if want := len(metadata) + sink.limit; n != want {
				t.Fatalf("Write count = %d, want %d consumed metadata+sample bytes", n, want)
			}
			if got, want := string(sink.payload), sample[:sink.limit]; got != want {
				t.Fatalf("downstream payload = %q, want %q", got, want)
			}
		})
	}
}

func TestExpositionMetadataWriterRetriesAcceptedPrefixWithoutLoss(t *testing.T) {
	firstErr := errors.New("blocked")
	secondErr := errors.New("still blocked")
	sink := &retryMetadataSink{steps: []metadataWriteStep{
		{limit: 0, err: firstErr},
		{limit: 1},
		{limit: 1, err: secondErr},
		{limit: -1},
		{limit: -1},
	}}
	writer := &expositionMetadataWriter{writer: sink}
	writer.beginChunk(true)
	if n, err := writer.Write([]byte("# H")); err != nil || n != 3 {
		t.Fatalf("prefix Write = %d/%v, want 3/nil", n, err)
	}

	payload := []byte("X sample\n")
	for index, wantErr := range []error{firstErr, io.ErrShortWrite, secondErr} {
		n, err := writer.Write(payload)
		if n != 0 || !errors.Is(err, wantErr) {
			t.Fatalf("retry %d = %d/%v, want 0/%v", index, n, err, wantErr)
		}
	}
	if n, err := writer.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("successful retry = %d/%v, want %d/nil", n, err, len(payload))
	}
	if got, want := string(sink.payload), "# HX sample\n"; got != want {
		t.Fatalf("retried output = %q, want %q", got, want)
	}
}

func TestExpositionMetadataWriterRetriesCurrentPayloadFromReturnedOffset(t *testing.T) {
	sink := &retryMetadataSink{steps: []metadataWriteStep{
		{limit: -1},
		{limit: 2},
		{limit: -1},
	}}
	writer := &expositionMetadataWriter{writer: sink}
	writer.beginChunk(true)
	if n, err := writer.Write([]byte("# H")); err != nil || n != 3 {
		t.Fatalf("prefix Write = %d/%v, want 3/nil", n, err)
	}
	payload := []byte("X sample\n")
	n, err := writer.Write(payload)
	if n != 2 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("partial current Write = %d/%v, want 2/io.ErrShortWrite", n, err)
	}
	if retryN, retryErr := writer.Write(payload[n:]); retryErr != nil || retryN != len(payload)-n {
		t.Fatalf("current retry = %d/%v, want %d/nil", retryN, retryErr, len(payload)-n)
	}
	if got, want := string(sink.payload), "# HX sample\n"; got != want {
		t.Fatalf("offset retry output = %q, want %q", got, want)
	}
}

type limitedMetadataSink struct {
	limit   int
	err     error
	payload []byte
}

func (w *limitedMetadataSink) Write(payload []byte) (int, error) {
	written := min(w.limit, len(payload))
	w.payload = append(w.payload, payload[:written]...)
	return written, w.err
}

type metadataWriteStep struct {
	limit int
	err   error
}

type retryMetadataSink struct {
	steps   []metadataWriteStep
	payload []byte
}

func (w *retryMetadataSink) Write(payload []byte) (int, error) {
	if len(w.steps) == 0 {
		panic("unexpected metadata sink write")
	}
	step := w.steps[0]
	w.steps = w.steps[1:]
	written := len(payload)
	if step.limit >= 0 {
		written = min(written, step.limit)
	}
	w.payload = append(w.payload, payload[:written]...)
	return written, step.err
}

func TestEncodeExpositionClearsWorkspaceAfterEncoderError(t *testing.T) {
	snapshot := mixedFamilyExpositionSnapshot(t)
	wantErr := errors.New("capture workspace then fail")
	capturing := &workspaceCapturingErrorEncoder{err: wantErr}
	ops := defaultExpositionOps
	ops.newEncoder = func(io.Writer) (expositionEncoder, error) { return capturing, nil }
	if err := encodeExpositionWithOps(snapshot, 16<<20, ops); !errors.Is(err, wantErr) {
		t.Fatalf("encode error = %v, want %v", err, wantErr)
	}
	if capturing.family == nil || capturing.metric == nil || capturing.label == nil || capturing.counter == nil {
		t.Fatal("capturing encoder did not observe the first DTO family")
	}
	if capturing.family.Name != nil || capturing.family.Help != nil || capturing.family.Type != nil ||
		capturing.family.Unit != nil || capturing.family.Metric != nil {
		t.Fatalf("failed Encode retained MetricFamily pointers: %#v", capturing.family)
	}
	if len(capturing.metric.Label) != 0 || capturing.metric.Counter != nil || capturing.metric.Gauge != nil ||
		capturing.metric.Histogram != nil || capturing.metric.Summary != nil || capturing.metric.Untyped != nil ||
		capturing.metric.TimestampMs != nil {
		t.Fatalf("failed Encode retained Metric pointers: %#v", capturing.metric)
	}
	if capturing.label.Name != nil || capturing.label.Value != nil {
		t.Fatalf("failed Encode retained LabelPair pointers: %#v", capturing.label)
	}
	if capturing.counter.Value != nil {
		t.Fatalf("failed Encode retained scalar value pointer: %#v", capturing.counter)
	}
}

func mixedFamilyExpositionSnapshot(t *testing.T) *snapshot {
	t.Helper()
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:   time.Unix(1_700_000_000, 0),
		namespace:    "app",
		subsystem:    "reuse",
		commonLabels: []snapshotLabel{{Name: "common", Value: "shared"}},
		maxBytes:     16 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := builder.AppendScalar("a_counter", Counter, 2, []snapshotLabel{{Name: "id", Value: "b"}}); err != nil {
		t.Fatal(err)
	}
	if err := builder.AppendScalar("a_counter", Counter, 1, []snapshotLabel{{Name: "id", Value: "a"}}); err != nil {
		t.Fatal(err)
	}
	if err := builder.AppendScalar("b_gauge", Gauge, -3.5, []snapshotLabel{{Name: "room", Value: "lab"}}); err != nil {
		t.Fatal(err)
	}
	count := uint64(2)
	sum := float64(3)
	bucketCount := uint64(1)
	upperBound := float64(1)
	if err := builder.AppendHistogram("c_histogram", &dto.Histogram{
		SampleCount: &count,
		SampleSum:   &sum,
		Bucket: []*dto.Bucket{{
			CumulativeCount: &bucketCount,
			UpperBound:      &upperBound,
		}},
	}, []snapshotLabel{{Name: "kind", Value: "latency"}}); err != nil {
		t.Fatal(err)
	}
	if err := builder.AppendScalar("d_gauge", Gauge, 9, nil); err != nil {
		t.Fatal(err)
	}
	snapshot, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

type mixedFamilyCheckingEncoder struct {
	t         *testing.T
	wantTypes []dto.MetricType
	calls     int
}

func (encoder *mixedFamilyCheckingEncoder) Encode(family *dto.MetricFamily) error {
	encoder.t.Helper()
	if encoder.calls >= len(encoder.wantTypes) {
		encoder.t.Fatalf("unexpected family %q", family.GetName())
	}
	if family.GetType() != encoder.wantTypes[encoder.calls] {
		encoder.t.Fatalf("family %q type = %s, want %s", family.GetName(), family.GetType(), encoder.wantTypes[encoder.calls])
	}
	for _, metric := range family.Metric {
		if metric.TimestampMs != nil {
			encoder.t.Fatalf("family %q retained timestamp", family.GetName())
		}
	}
	encoder.calls++
	return nil
}

func (*mixedFamilyCheckingEncoder) Close() error { return nil }

type workspaceCapturingErrorEncoder struct {
	err     error
	family  *dto.MetricFamily
	metric  *dto.Metric
	label   *dto.LabelPair
	counter *dto.Counter
}

func (encoder *workspaceCapturingErrorEncoder) Encode(family *dto.MetricFamily) error {
	encoder.family = family
	encoder.metric = family.Metric[0]
	encoder.label = family.Metric[0].Label[0]
	encoder.counter = family.Metric[0].Counter
	return encoder.err
}

func (*workspaceCapturingErrorEncoder) Close() error { return nil }

func assertFamilyDTOWorkspaceCleared(t *testing.T, workspace *familyDTOWorkspace) {
	t.Helper()
	if workspace.family.Name != nil || workspace.family.Help != nil || workspace.family.Type != nil ||
		workspace.family.Unit != nil || workspace.family.Metric != nil || workspace.metricType != 0 ||
		len(workspace.metrics) != 0 || len(workspace.metricPointers) != 0 || len(workspace.labelPairs) != 0 ||
		len(workspace.labelPointers) != 0 || len(workspace.counters) != 0 || len(workspace.gauges) != 0 {
		t.Fatalf("workspace live fields were not cleared: %#v", workspace)
	}
	for index := range workspace.metrics[:cap(workspace.metrics)] {
		metric := &workspace.metrics[:cap(workspace.metrics)][index]
		if len(metric.Label) != 0 || metric.Gauge != nil || metric.Counter != nil || metric.Summary != nil ||
			metric.Untyped != nil || metric.Histogram != nil || metric.TimestampMs != nil {
			t.Fatalf("metric backing %d retained pointers: %#v", index, metric)
		}
	}
	for index, metric := range workspace.metricPointers[:cap(workspace.metricPointers)] {
		if metric != nil {
			t.Fatalf("metric pointer backing %d retained %p", index, metric)
		}
	}
	for index := range workspace.labelPairs[:cap(workspace.labelPairs)] {
		label := &workspace.labelPairs[:cap(workspace.labelPairs)][index]
		if label.Name != nil || label.Value != nil {
			t.Fatalf("label backing %d retained pointers: %#v", index, label)
		}
	}
	for index, label := range workspace.labelPointers[:cap(workspace.labelPointers)] {
		if label != nil {
			t.Fatalf("label pointer backing %d retained %p", index, label)
		}
	}
	for index := range workspace.counters[:cap(workspace.counters)] {
		counter := &workspace.counters[:cap(workspace.counters)][index]
		if counter.Value != nil {
			t.Fatalf("counter backing %d retained value pointer", index)
		}
	}
	for index := range workspace.gauges[:cap(workspace.gauges)] {
		gauge := &workspace.gauges[:cap(workspace.gauges)][index]
		if gauge.Value != nil {
			t.Fatalf("gauge backing %d retained value pointer", index)
		}
	}
}

func TestGzipPayloadCapacityBoundsDefaultWriter(t *testing.T) {
	sizes := []int{0, 1, 16<<10 - 1, 16 << 10, 16<<10 + 1, 65_535, 65_536, 1 << 20}
	for _, random := range []bool{false, true} {
		for _, size := range sizes {
			input := make([]byte, size)
			if random {
				state := uint64(0x9e3779b97f4a7c15)
				for index := range input {
					state ^= state << 7
					state ^= state >> 9
					state ^= state << 8
					input[index] = byte(state)
				}
			}
			capacity, ok := gzipPayloadCapacity(int64(size))
			if !ok {
				t.Fatalf("size %d has no gzip capacity", size)
			}
			output, err := newFixedPayloadBuffer(capacity)
			if err != nil {
				t.Fatal(err)
			}
			writer := gzip.NewWriter(output)
			written, writeErr := writer.Write(input)
			closeErr := writer.Close()
			if writeErr != nil || closeErr != nil || written != len(input) {
				t.Fatalf("random=%t size=%d gzip write/close/count = %v/%v/%d", random, size, writeErr, closeErr, written)
			}
			reader, err := gzip.NewReader(bytes.NewReader(output.payload()))
			if err != nil {
				t.Fatalf("random=%t size=%d: %v", random, size, err)
			}
			decoded, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("random=%t size=%d: %v", random, size, err)
			}
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(decoded, input) {
				t.Fatalf("random=%t size=%d gzip round trip differs", random, size)
			}
		}
	}
}

func parseExposition(t *testing.T, payload []byte) map[string]*dto.MetricFamily {
	t.Helper()
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	return families
}

func assertScalarFamily(t *testing.T, family *dto.MetricFamily, wantType dto.MetricType, wantValue float64, wantLabels map[string]string) {
	t.Helper()
	if family == nil {
		t.Fatal("missing metric family")
	}
	if family.GetType() != wantType || len(family.Metric) != 1 {
		t.Fatalf("family type/metrics = %s/%d, want %s/1", family.GetType(), len(family.Metric), wantType)
	}
	metric := family.Metric[0]
	var gotValue float64
	switch wantType {
	case dto.MetricType_COUNTER:
		gotValue = metric.GetCounter().GetValue()
	case dto.MetricType_GAUGE:
		gotValue = metric.GetGauge().GetValue()
	default:
		t.Fatalf("unsupported test metric type %s", wantType)
	}
	if gotValue != wantValue {
		t.Fatalf("metric value = %v, want %v", gotValue, wantValue)
	}
	gotLabels := make(map[string]string, len(metric.Label))
	gotLabels = labelMap(metric)
	if !reflect.DeepEqual(gotLabels, wantLabels) {
		t.Fatalf("labels = %#v, want %#v", gotLabels, wantLabels)
	}
	if metric.TimestampMs != nil {
		t.Fatalf("unexpected timestamp %d", metric.GetTimestampMs())
	}
}

func labelMap(metric *dto.Metric) map[string]string {
	labels := make(map[string]string, len(metric.Label))
	for _, label := range metric.Label {
		labels[label.GetName()] = label.GetValue()
	}
	return labels
}
