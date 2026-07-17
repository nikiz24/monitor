package monitor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"
	"weak"
)

func TestRegistrySnapshotCodecRoundTrip(t *testing.T) {
	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "codec",
		Subsystem:   "worker",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}, registrySnapshotCollector{name: "codec", collectTo: func(app SnapshotAppender) error {
		if err := app.AppendScalar("requests_total", Counter, 3, []SnapshotLabel{{Name: "queue", Value: "critical"}}); err != nil {
			return err
		}
		if err := app.AppendScalar("workers", Gauge, 7, nil); err != nil {
			return err
		}
		return app.AppendHistogram("latency_seconds", testClassicHistogram(2, false), []SnapshotLabel{{Name: "route", Value: "/v1"}})
	}})
	original, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	var wire bytes.Buffer
	if err := EncodeRegistrySnapshot(&wire, original); err != nil {
		t.Fatalf("EncodeRegistrySnapshot returned error: %v", err)
	}
	decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire.Bytes()), DecodeLimits{})
	if err != nil {
		t.Fatalf("DecodeRegistrySnapshot returned error: %v", err)
	}
	if decoded.SchemaVersion != original.SchemaVersion || decoded.CapturedAt.UnixNano() != original.CapturedAt.UnixNano() ||
		decoded.Namespace != original.Namespace || decoded.Subsystem != original.Subsystem {
		t.Fatalf("decoded metadata = %#v, want %#v", decoded, original)
	}
	if got, want := decoded.Families(), original.Families(); !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded families = %#v, want %#v", got, want)
	}
}

func TestDecodeRegistrySnapshotRejectsMalformedInput(t *testing.T) {
	if snapshot, err := DecodeRegistrySnapshot(bytes.NewReader([]byte("not-a-snapshot")), DecodeLimits{}); snapshot != nil || !errors.Is(err, ErrRegistrySnapshotMalformed) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/ErrRegistrySnapshotMalformed", snapshot, err)
	}
}

func TestDecodeRegistrySnapshotEnforcesWireLimit(t *testing.T) {
	if snapshot, err := DecodeRegistrySnapshot(bytes.NewReader([]byte("too large")), DecodeLimits{MaxWireBytes: 1}); snapshot != nil || !errors.Is(err, ErrRegistrySnapshotLimit) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/ErrRegistrySnapshotLimit", snapshot, err)
	}
}

func TestDecodeRegistrySnapshotExpandedSeriesCountsClassicHistogram(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		return app.AppendHistogram("latency_seconds", testClassicHistogram(2, false), nil)
	})
	wire := encodeRegistryCodecSnapshot(t, original)

	limits := DecodeLimits{MaxExpandedSeries: 5}
	if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), limits); err != nil || decoded == nil {
		t.Fatalf("exact expanded-series boundary snapshot/error = %#v/%v, want snapshot/nil", decoded, err)
	}
	limits.MaxExpandedSeries = 4
	if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), limits); decoded != nil || !errors.Is(err, ErrRegistrySnapshotLimit) {
		t.Fatalf("over expanded-series boundary snapshot/error = %#v/%v, want nil/limit", decoded, err)
	}
}

func TestDecodeRegistrySnapshotRejectsNonFiniteWireBucket(t *testing.T) {
	wire := buildRegistrySnapshotTestWire(func(w *registrySnapshotTestWire) {
		w.uvarint(1)
		w.string("latency_seconds")
		w.byte(registrySnapshotWireHistogram)
		w.uvarint(1)
		w.uvarint(0)
		w.uvarint(1)
		w.float64(1)
		w.uvarint(1)
		w.float64(math.Inf(1))
		w.uvarint(1)
	})
	if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{}); decoded != nil || !errors.Is(err, ErrRegistrySnapshotMalformed) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/malformed", decoded, err)
	}
}

func TestDecodeRegistrySnapshotRejectsEmptyFamily(t *testing.T) {
	wire := buildRegistrySnapshotTestWire(func(w *registrySnapshotTestWire) {
		w.uvarint(1)
		w.string("workers")
		w.byte(registrySnapshotWireGauge)
		w.uvarint(0)
	})
	if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{}); decoded != nil || !errors.Is(err, ErrRegistrySnapshotMalformed) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/malformed", decoded, err)
	}
}

func TestEncodeRegistrySnapshotIsDeterministic(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		if err := app.AppendScalar("z_total", Counter, 2, []SnapshotLabel{{Name: "zone", Value: "west"}}); err != nil {
			return err
		}
		return app.AppendScalar("a_value", Gauge, 1, []SnapshotLabel{{Name: "zone", Value: "east"}})
	})
	first := encodeRegistryCodecSnapshot(t, original)
	second := encodeRegistryCodecSnapshot(t, original)
	if !bytes.Equal(first, second) {
		t.Fatalf("encoding is nondeterministic:\nfirst  %x\nsecond %x", first, second)
	}
}

func TestEncodeRegistrySnapshotRejectsCanonicalLabelsUnsupportedByWireV1(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*snapshot)
	}{
		{
			name: "common labels",
			mutate: func(value *snapshot) {
				value.CommonLabels = []snapshotLabel{{Name: "zone", Value: "west"}}
			},
		},
		{
			name: "source set table",
			mutate: func(value *snapshot) {
				value.SourceLabelSets = []snapshotLabelSet{{LabelCount: 1}}
				value.SourceLabels = []snapshotLabel{{Name: "source", Value: "worker-1"}}
			},
		},
		{
			name: "source label backing",
			mutate: func(value *snapshot) {
				value.SourceLabels = []snapshotLabel{{Name: "source", Value: "worker-1"}}
			},
		},
		{
			name: "sample source ID",
			mutate: func(value *snapshot) {
				value.Samples[0].SourceLabelSetID = 1
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
				return app.AppendScalar("workers", Gauge, 7, nil)
			})
			test.mutate(value.snapshot)
			var wire bytes.Buffer
			err := EncodeRegistrySnapshot(&wire, value)
			if !errors.Is(err, ErrRegistrySnapshotMalformed) {
				t.Fatalf("EncodeRegistrySnapshot error = %v, want ErrRegistrySnapshotMalformed", err)
			}
			if wire.Len() != 0 {
				t.Fatalf("rejected snapshot wrote %d bytes, want no partial wire", wire.Len())
			}
		})
	}
}

func TestDecodeRegistrySnapshotAlwaysBuildsSourceLabelSetIDZero(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		return app.AppendScalar("workers", Gauge, 7, []SnapshotLabel{{Name: "queue", Value: "critical"}})
	})
	wire := encodeRegistryCodecSnapshot(t, original)
	decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.snapshot.SourceLabelSets) != 0 || len(decoded.snapshot.SourceLabels) != 0 {
		t.Fatalf("decoded source backing = %d sets/%d labels, want none", len(decoded.snapshot.SourceLabelSets), len(decoded.snapshot.SourceLabels))
	}
	for index, sample := range decoded.snapshot.Samples {
		if sample.SourceLabelSetID != 0 {
			t.Fatalf("decoded sample %d source label set ID = %d, want 0", index, sample.SourceLabelSetID)
		}
	}
}

func TestEncodeRegistrySnapshotStopsAtWriterFailure(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		if err := app.AppendScalar("a_value", Gauge, 1, nil); err != nil {
			return err
		}
		return app.AppendScalar("z_value", Gauge, 2, nil)
	})
	// If Encode keeps traversing after the first write fails, this later corrupt
	// family would replace the writer error with a malformed-snapshot error.
	original.snapshot.Families[1].SampleStart = math.MaxUint32
	want := errors.New("writer failed")
	writer := &registrySnapshotFailWriter{err: want}
	if err := EncodeRegistrySnapshot(writer, original); !errors.Is(err, want) {
		t.Fatalf("EncodeRegistrySnapshot error = %v, want writer failure", err)
	}
	if writer.calls != 1 {
		t.Fatalf("writer calls = %d, want 1", writer.calls)
	}
}

func TestRegistrySnapshotCodecFramingErrors(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		return app.AppendScalar("workers", Gauge, 7, nil)
	})
	valid := encodeRegistryCodecSnapshot(t, original)

	t.Run("unknown version", func(t *testing.T) {
		wire := bytes.Clone(valid)
		wire[len(registrySnapshotWireMagic)] = registrySnapshotWireVersionV1 + 1
		if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{}); decoded != nil || !errors.Is(err, ErrRegistrySnapshotUnknownVersion) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/unknown version", decoded, err)
		}
	})
	t.Run("bad magic", func(t *testing.T) {
		wire := bytes.Clone(valid)
		wire[0] ^= 0xff
		assertRegistrySnapshotMalformed(t, wire)
	})
	t.Run("every truncated prefix", func(t *testing.T) {
		for length := range len(valid) {
			if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(valid[:length]), DecodeLimits{}); decoded != nil || !errors.Is(err, ErrRegistrySnapshotMalformed) {
				t.Fatalf("length %d snapshot/error = %#v/%v, want nil/malformed", length, decoded, err)
			}
		}
	})
	t.Run("trailing bytes", func(t *testing.T) {
		assertRegistrySnapshotMalformed(t, append(bytes.Clone(valid), 0))
	})
	t.Run("overflow varint", func(t *testing.T) {
		wire := append([]byte(nil), registrySnapshotWireMagic[:]...)
		wire = append(wire, registrySnapshotWireVersionV1)
		wire = append(wire, make([]byte, 8)...)
		wire = append(wire, bytes.Repeat([]byte{0x80}, binary.MaxVarintLen64)...)
		assertRegistrySnapshotMalformed(t, wire)
	})
}

func TestRegistrySnapshotCodecNilAndVersionArguments(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		return app.AppendScalar("workers", Gauge, 7, nil)
	})
	if err := EncodeRegistrySnapshot(nil, original); !errors.Is(err, ErrRegistrySnapshotMalformed) {
		t.Fatalf("nil writer error = %v, want malformed", err)
	}
	if err := EncodeRegistrySnapshot(io.Discard, nil); !errors.Is(err, ErrRegistrySnapshotMalformed) {
		t.Fatalf("nil snapshot error = %v, want malformed", err)
	}
	original.SchemaVersion = "v2"
	if err := EncodeRegistrySnapshot(io.Discard, original); !errors.Is(err, ErrRegistrySnapshotUnknownVersion) {
		t.Fatalf("unknown schema error = %v, want unknown version", err)
	}
	if decoded, err := DecodeRegistrySnapshot(nil, DecodeLimits{}); decoded != nil || !errors.Is(err, ErrRegistrySnapshotMalformed) {
		t.Fatalf("nil reader snapshot/error = %#v/%v, want nil/malformed", decoded, err)
	}
	if err := EncodeRegistrySnapshot(registrySnapshotShortWriter{}, original); !errors.Is(err, ErrRegistrySnapshotUnknownVersion) {
		t.Fatalf("schema must be checked before writer: %v", err)
	}
	original.SchemaVersion = RegistrySnapshotSchemaVersionV1
	if err := EncodeRegistrySnapshot(registrySnapshotShortWriter{}, original); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short writer error = %v, want io.ErrShortWrite", err)
	}
}

func TestDecodeRegistrySnapshotLimitBoundaries(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		if err := app.AppendScalar("requests_total", Counter, 1, []SnapshotLabel{{Name: "route", Value: "/a"}, {Name: "zone", Value: "east"}}); err != nil {
			return err
		}
		if err := app.AppendScalar("requests_total", Counter, 2, []SnapshotLabel{{Name: "route", Value: "/b"}, {Name: "zone", Value: "west"}}); err != nil {
			return err
		}
		return app.AppendHistogram("latency_seconds", testClassicHistogram(2, false), []SnapshotLabel{{Name: "kind", Value: "x"}})
	})
	wire := encodeRegistryCodecSnapshot(t, original)

	tests := []struct {
		name  string
		exact int64
		set   func(*DecodeLimits, int64)
	}{
		{name: "wire bytes", exact: int64(len(wire)), set: func(l *DecodeLimits, value int64) { l.MaxWireBytes = value }},
		{name: "non-label string bytes", exact: 15, set: func(l *DecodeLimits, value int64) { l.MaxStringBytes = value }},
		{name: "families", exact: 2, set: func(l *DecodeLimits, value int64) { l.MaxFamilies = value }},
		{name: "series", exact: 3, set: func(l *DecodeLimits, value int64) { l.MaxSeries = value }},
		{name: "total labels", exact: 5, set: func(l *DecodeLimits, value int64) { l.MaxTotalLabels = value }},
		{name: "labels per series", exact: 2, set: func(l *DecodeLimits, value int64) { l.MaxLabelsPerSeries = value }},
		{name: "total label bytes", exact: 35, set: func(l *DecodeLimits, value int64) { l.MaxTotalLabelBytes = value }},
		{name: "label bytes per series", exact: 15, set: func(l *DecodeLimits, value int64) { l.MaxLabelBytesPerSeries = value }},
		{name: "single label bytes", exact: 8, set: func(l *DecodeLimits, value int64) { l.MaxSingleLabelBytes = value }},
		{name: "histogram buckets per series", exact: 2, set: func(l *DecodeLimits, value int64) { l.MaxHistogramBucketsPerSeries = value }},
		{name: "total histogram buckets", exact: 2, set: func(l *DecodeLimits, value int64) { l.MaxTotalHistogramBuckets = value }},
		{name: "expanded series", exact: 7, set: func(l *DecodeLimits, value int64) { l.MaxExpandedSeries = value }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := DecodeLimits{}
			test.set(&limits, test.exact)
			if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), limits); err != nil || decoded == nil {
				t.Fatalf("exact boundary %d snapshot/error = %#v/%v, want snapshot/nil", test.exact, decoded, err)
			}
			test.set(&limits, test.exact-1)
			if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), limits); decoded != nil || !errors.Is(err, ErrRegistrySnapshotLimit) {
				t.Fatalf("over boundary %d snapshot/error = %#v/%v, want nil/limit", test.exact-1, decoded, err)
			}
		})
	}

	t.Run("decoded bytes", func(t *testing.T) {
		if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{MaxDecodedBytes: 1}); decoded != nil || !errors.Is(err, ErrRegistrySnapshotLimit) {
			t.Fatalf("snapshot/error = %#v/%v, want nil/limit", decoded, err)
		}
	})
}

func TestDecodeRegistrySnapshotZeroLimitsUseDefaults(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		return app.AppendScalar("workers", Gauge, 7, nil)
	})
	wire := encodeRegistryCodecSnapshot(t, original)
	zero, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{})
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DefaultDecodeLimits())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(zero.Families(), explicit.Families()) {
		t.Fatalf("zero/default decoded families differ: %#v / %#v", zero.Families(), explicit.Families())
	}
}

func TestDecodeRegistrySnapshotRejectsEveryNegativeLimit(t *testing.T) {
	setters := []struct {
		name string
		set  func(*DecodeLimits)
	}{
		{name: "wire bytes", set: func(l *DecodeLimits) { l.MaxWireBytes = -1 }},
		{name: "non-label string bytes", set: func(l *DecodeLimits) { l.MaxStringBytes = -1 }},
		{name: "decoded bytes", set: func(l *DecodeLimits) { l.MaxDecodedBytes = -1 }},
		{name: "families", set: func(l *DecodeLimits) { l.MaxFamilies = -1 }},
		{name: "series", set: func(l *DecodeLimits) { l.MaxSeries = -1 }},
		{name: "total labels", set: func(l *DecodeLimits) { l.MaxTotalLabels = -1 }},
		{name: "labels per series", set: func(l *DecodeLimits) { l.MaxLabelsPerSeries = -1 }},
		{name: "total label bytes", set: func(l *DecodeLimits) { l.MaxTotalLabelBytes = -1 }},
		{name: "label bytes per series", set: func(l *DecodeLimits) { l.MaxLabelBytesPerSeries = -1 }},
		{name: "single label bytes", set: func(l *DecodeLimits) { l.MaxSingleLabelBytes = -1 }},
		{name: "histogram buckets per series", set: func(l *DecodeLimits) { l.MaxHistogramBucketsPerSeries = -1 }},
		{name: "total histogram buckets", set: func(l *DecodeLimits) { l.MaxTotalHistogramBuckets = -1 }},
		{name: "expanded series", set: func(l *DecodeLimits) { l.MaxExpandedSeries = -1 }},
	}
	for _, test := range setters {
		t.Run(test.name, func(t *testing.T) {
			limits := DecodeLimits{}
			test.set(&limits)
			if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(nil), limits); decoded != nil || !errors.Is(err, ErrRegistrySnapshotInvalidLimits) {
				t.Fatalf("snapshot/error = %#v/%v, want nil/invalid limits", decoded, err)
			}
		})
	}
}

func TestDecodeRegistrySnapshotReusesCanonicalValidation(t *testing.T) {
	tests := []struct {
		name string
		body func(*registrySnapshotTestWire)
		want error
	}{
		{
			name: "invalid family name",
			body: func(w *registrySnapshotTestWire) {
				w.gaugeFamily("bad-name", nil)
			},
			want: ErrInvalidMetricName,
		},
		{
			name: "invalid family UTF-8",
			body: func(w *registrySnapshotTestWire) {
				w.gaugeFamily(string([]byte{0xff}), nil)
			},
		},
		{
			name: "invalid metric type",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(1)
				w.string("workers")
				w.byte(99)
				w.uvarint(1)
			},
		},
		{
			name: "invalid label name",
			body: func(w *registrySnapshotTestWire) {
				w.gaugeFamily("workers", []SnapshotLabel{{Name: "bad-name", Value: "x"}})
			},
			want: ErrInvalidLabels,
		},
		{
			name: "reserved label",
			body: func(w *registrySnapshotTestWire) {
				w.gaugeFamily("workers", []SnapshotLabel{{Name: "le", Value: "1"}})
			},
			want: ErrLabelConflict,
		},
		{
			name: "invalid label UTF-8",
			body: func(w *registrySnapshotTestWire) {
				w.gaugeFamily("workers", []SnapshotLabel{{Name: "zone", Value: string([]byte{0xff})}})
			},
		},
		{
			name: "duplicate labels",
			body: func(w *registrySnapshotTestWire) {
				w.gaugeFamily("workers", []SnapshotLabel{{Name: "zone", Value: "a"}, {Name: "zone", Value: "b"}})
			},
			want: ErrLabelConflict,
		},
		{
			name: "duplicate series",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(1)
				w.string("workers")
				w.byte(registrySnapshotWireGauge)
				w.uvarint(2)
				w.gaugeSample(nil, 1)
				w.gaugeSample(nil, 2)
			},
			want: ErrDuplicateSeries,
		},
		{
			name: "metric type conflict",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(2)
				w.string("value")
				w.byte(registrySnapshotWireGauge)
				w.uvarint(1)
				w.gaugeSample(nil, 1)
				w.string("value")
				w.byte(registrySnapshotWireCounter)
				w.uvarint(1)
				w.gaugeSample([]SnapshotLabel{{Name: "kind", Value: "other"}}, 2)
			},
			want: ErrMetricTypeConflict,
		},
		{
			name: "histogram derived family conflict",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(2)
				w.histogramFamily("latency", 1, 1, []RegistryHistogramBucket{{UpperBound: 1, CumulativeCount: 1}}, nil)
				w.string("latency_sum")
				w.byte(registrySnapshotWireGauge)
				w.uvarint(1)
				w.gaugeSample(nil, 1)
			},
			want: ErrMetricTypeConflict,
		},
		{
			name: "histogram decreasing bounds",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(1)
				w.histogramFamily("latency", 2, 3, []RegistryHistogramBucket{{UpperBound: 2, CumulativeCount: 1}, {UpperBound: 1, CumulativeCount: 2}}, nil)
			},
			want: ErrMalformedHistogram,
		},
		{
			name: "histogram count exceeds total",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(1)
				w.histogramFamily("latency", 1, 1, []RegistryHistogramBucket{{UpperBound: 1, CumulativeCount: 2}}, nil)
			},
			want: ErrMalformedHistogram,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wire := buildRegistrySnapshotTestWire(test.body)
			decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{})
			if decoded != nil || !errors.Is(err, ErrRegistrySnapshotMalformed) {
				t.Fatalf("snapshot/error = %#v/%v, want nil/malformed", decoded, err)
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want wrapped %v", err, test.want)
			}
		})
	}
}

func TestDecodeRegistrySnapshotDecodedBudgetIncludesWireBuffer(t *testing.T) {
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		return app.AppendScalar("workers", Gauge, 7, nil)
	})
	wire := encodeRegistryCodecSnapshot(t, original)
	wire = append(wire, make([]byte, 1<<20)...)
	limits := DecodeLimits{MaxWireBytes: 2 << 20, MaxDecodedBytes: 512 << 10}
	if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), limits); decoded != nil || !errors.Is(err, ErrRegistrySnapshotLimit) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/limit", decoded, err)
	}
}

func TestDecodeRegistrySnapshotSmallDecodedBudgetCanDecodeEmptyRegistry(t *testing.T) {
	capturedAt := time.Unix(123, 456).UTC()
	builder, err := newSnapshotBuilder(snapshotBuildConfig{capturedAt: capturedAt, unqualifiedNames: true})
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	original := &RegistrySnapshot{
		SchemaVersion: RegistrySnapshotSchemaVersionV1,
		CapturedAt:    capturedAt,
		snapshot:      canonical,
	}
	wire := encodeRegistryCodecSnapshot(t, original)
	// The decoder splits this budget between the wire buffer and builder peak;
	// each half must cover the builder's two-base construction requirement.
	decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{MaxDecodedBytes: 4 * snapshotBaseEstimate})
	if err != nil || decoded == nil {
		t.Fatalf("snapshot/error = %#v/%v, want empty snapshot/nil", decoded, err)
	}
	if decoded.CapturedAt != capturedAt || len(decoded.Families()) != 0 {
		t.Fatalf("decoded empty snapshot = %#v", decoded)
	}
}

func TestDecodeRegistrySnapshotReadGrowthHonorsDecodedBudget(t *testing.T) {
	reader := &registrySnapshotSizedReader{remaining: 80 << 10}
	limits := DecodeLimits{MaxWireBytes: 128 << 10, MaxDecodedBytes: 96 << 10}
	if decoded, err := DecodeRegistrySnapshot(reader, limits); decoded != nil || !errors.Is(err, ErrRegistrySnapshotLimit) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/limit before parse", decoded, err)
	}
}

func TestDecodeRegistrySnapshotStopsZeroProgressReader(t *testing.T) {
	reader := &registrySnapshotZeroProgressReader{emptyReadsBeforeEOF: 1_000}
	decoded, err := DecodeRegistrySnapshot(reader, DecodeLimits{})
	if decoded != nil || !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/io.ErrNoProgress", decoded, err)
	}
	if reader.calls > 100 {
		t.Fatalf("zero-progress reader calls = %d, want at most 100", reader.calls)
	}
}

func TestDecodeRegistrySnapshotRejectsLargeNonLabelStringWithSmallError(t *testing.T) {
	wire := buildRegistrySnapshotTestWire(func(w *registrySnapshotTestWire) {
		w.uvarint(1)
		w.string(strings.Repeat("-", 32<<10))
		w.byte(registrySnapshotWireGauge)
		w.uvarint(1)
		w.gaugeSample(nil, 1)
	})
	decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{})
	if decoded != nil || !errors.Is(err, ErrRegistrySnapshotLimit) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/limit", decoded, err)
	}
	if len(err.Error()) > 256 {
		t.Fatalf("limit error retained/formatted payload bytes: %d-byte error", len(err.Error()))
	}
}

func TestDecodedRegistrySnapshotDoesNotRetainWireBuffer(t *testing.T) {
	decoded, wireBacking := decodeRegistrySnapshotFromLargeWireBacking(t)
	for range 3 {
		runtime.GC()
	}
	if wireBacking.Value() != nil {
		t.Fatal("decoded registry snapshot retained the wire buffer")
	}
	families := decoded.Families()
	if len(families) != 1 || families[0].Name != "retained_family" ||
		!reflect.DeepEqual(families[0].Samples[0].Labels, []SnapshotLabel{{Name: "kind", Value: "retained_value"}}) {
		t.Fatalf("decoded families = %#v", families)
	}
	runtime.KeepAlive(decoded)
}

func decodeRegistrySnapshotFromLargeWireBacking(t *testing.T) (*RegistrySnapshot, weak.Pointer[byte]) {
	t.Helper()
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		return app.AppendScalar("retained_family", Gauge, 1, []SnapshotLabel{{Name: "kind", Value: "retained_value"}})
	})
	encoded := encodeRegistryCodecSnapshot(t, original)
	wire := make([]byte, len(encoded), 8<<20)
	copy(wire, encoded)
	wireBacking := weak.Make(unsafe.SliceData(wire))
	limits, err := normalizeRegistrySnapshotDecodeLimits(DecodeLimits{})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeRegistrySnapshotPayload(wire, limits)
	if err != nil {
		t.Fatal(err)
	}
	return decoded, wireBacking
}

func TestDecodeRegistrySnapshotRejectsDeclaredBombsBeforeLargeAllocation(t *testing.T) {
	tests := []struct {
		name string
		body func(*registrySnapshotTestWire)
	}{
		{
			name: "family count",
			body: func(w *registrySnapshotTestWire) { w.uvarint(math.MaxUint64) },
		},
		{
			name: "family name length",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(1)
				w.uvarint(math.MaxUint64)
			},
		},
		{
			name: "series count",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(1)
				w.string("workers")
				w.byte(registrySnapshotWireGauge)
				w.uvarint(math.MaxUint64)
			},
		},
		{
			name: "label count",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(1)
				w.string("workers")
				w.byte(registrySnapshotWireGauge)
				w.uvarint(1)
				w.uvarint(math.MaxUint64)
			},
		},
		{
			name: "bucket count",
			body: func(w *registrySnapshotTestWire) {
				w.uvarint(1)
				w.string("latency")
				w.byte(registrySnapshotWireHistogram)
				w.uvarint(1)
				w.uvarint(0)
				w.uvarint(1)
				w.float64(1)
				w.uvarint(math.MaxUint64)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wire := buildRegistrySnapshotTestWire(test.body)
			if len(wire) >= 128 {
				t.Fatalf("malicious seed is not tiny: %d bytes", len(wire))
			}
			const runs = 100
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for range runs {
				decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{})
				if decoded != nil || !errors.Is(err, ErrRegistrySnapshotLimit) {
					t.Fatalf("snapshot/error = %#v/%v, want nil/limit", decoded, err)
				}
			}
			runtime.ReadMemStats(&after)
			average := (after.TotalAlloc - before.TotalAlloc) / runs
			if average > 64<<10 {
				t.Fatalf("tiny declared bomb allocated %d bytes/run", average)
			}
		})
	}
}

func FuzzDecodeRegistrySnapshot(f *testing.F) {
	valid := buildRegistrySnapshotTestWire(func(w *registrySnapshotTestWire) {
		w.gaugeFamily("workers", []SnapshotLabel{{Name: "zone", Value: "east"}})
	})
	f.Add([]byte(nil))
	f.Add(valid)
	f.Add(append(bytes.Clone(valid), 0))
	f.Fuzz(func(t *testing.T, wire []byte) {
		limits := DefaultDecodeLimits()
		limits.MaxWireBytes = 1 << 20
		limits.MaxDecodedBytes = 2 << 20
		decoded, _ := DecodeRegistrySnapshot(bytes.NewReader(wire), limits)
		if decoded != nil {
			_ = decoded.Families()
		}
	})
}

func TestEncodeRegistrySnapshotUsesCanonicalBackingWithoutDeepCopy(t *testing.T) {
	const series = 2_000
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		for i := range series {
			if err := app.AppendScalar("jobs_total", Counter, float64(i), []SnapshotLabel{{Name: "id", Value: strconv.Itoa(i)}}); err != nil {
				return err
			}
		}
		return nil
	})
	allocations, measured := measuredAllocsPerRun(20, func() {
		if err := EncodeRegistrySnapshot(io.Discard, original); err != nil {
			panic(err)
		}
	})
	if measured && allocations > 10 {
		t.Fatalf("EncodeRegistrySnapshot allocations = %g, want constant allocation without Families deep-copy", allocations)
	}
}

func TestEncodeRegistrySnapshotWritesInBoundedChunks(t *testing.T) {
	const series = 2_000
	original := gatherRegistryCodecSnapshot(t, func(app SnapshotAppender) error {
		for i := range series {
			if err := app.AppendScalar("jobs_total", Counter, float64(i), []SnapshotLabel{{Name: "id", Value: strconv.Itoa(i)}}); err != nil {
				return err
			}
		}
		return nil
	})
	writer := &registrySnapshotCountingWriter{}
	if err := EncodeRegistrySnapshot(writer, original); err != nil {
		t.Fatal(err)
	}
	if writer.calls > 8 {
		t.Fatalf("underlying Write calls = %d for %d bytes, want chunked writes", writer.calls, writer.bytes)
	}
}

func assertRegistrySnapshotMalformed(t *testing.T, wire []byte) {
	t.Helper()
	if decoded, err := DecodeRegistrySnapshot(bytes.NewReader(wire), DecodeLimits{}); decoded != nil || !errors.Is(err, ErrRegistrySnapshotMalformed) {
		t.Fatalf("snapshot/error = %#v/%v, want nil/malformed", decoded, err)
	}
}

type registrySnapshotFailWriter struct {
	err   error
	calls int
}

type registrySnapshotCountingWriter struct {
	calls int
	bytes int
}

func (w *registrySnapshotCountingWriter) Write(value []byte) (int, error) {
	w.calls++
	w.bytes += len(value)
	return len(value), nil
}

type registrySnapshotSizedReader struct {
	remaining int
}

func (r *registrySnapshotSizedReader) Read(value []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(value), r.remaining)
	clear(value[:n])
	r.remaining -= n
	return n, nil
}

type registrySnapshotZeroProgressReader struct {
	emptyReadsBeforeEOF int
	calls               int
}

func (r *registrySnapshotZeroProgressReader) Read([]byte) (int, error) {
	r.calls++
	if r.calls > r.emptyReadsBeforeEOF {
		return 0, io.EOF
	}
	return 0, nil
}

type registrySnapshotShortWriter struct{}

func (registrySnapshotShortWriter) Write(value []byte) (int, error) {
	return max(0, len(value)-1), nil
}

func (w *registrySnapshotFailWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, w.err
}

func gatherRegistryCodecSnapshot(t *testing.T, collect func(SnapshotAppender) error) *RegistrySnapshot {
	t.Helper()
	manager := newRegistryOnlyManager(t, Config{
		Namespace:   "codec",
		Subsystem:   "worker",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	}, registrySnapshotCollector{name: "codec", collectTo: collect})
	snapshot, err := manager.GatherRegistrySnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func encodeRegistryCodecSnapshot(t *testing.T, snapshot *RegistrySnapshot) []byte {
	t.Helper()
	var wire bytes.Buffer
	if err := EncodeRegistrySnapshot(&wire, snapshot); err != nil {
		t.Fatal(err)
	}
	return wire.Bytes()
}

type registrySnapshotTestWire struct {
	bytes.Buffer
}

func buildRegistrySnapshotTestWire(body func(*registrySnapshotTestWire)) []byte {
	wire := &registrySnapshotTestWire{}
	wire.Write(registrySnapshotWireMagic[:])
	wire.byte(registrySnapshotWireVersionV1)
	wire.uint64(123)
	wire.string("codec")
	wire.string("worker")
	body(wire)
	return wire.Bytes()
}

func (w *registrySnapshotTestWire) byte(value byte) {
	w.WriteByte(value)
}

func (w *registrySnapshotTestWire) uint64(value uint64) {
	var scratch [8]byte
	binary.BigEndian.PutUint64(scratch[:], value)
	w.Write(scratch[:])
}

func (w *registrySnapshotTestWire) float64(value float64) {
	w.uint64(math.Float64bits(value))
}

func (w *registrySnapshotTestWire) uvarint(value uint64) {
	var scratch [binary.MaxVarintLen64]byte
	w.Write(scratch[:binary.PutUvarint(scratch[:], value)])
}

func (w *registrySnapshotTestWire) string(value string) {
	w.uvarint(uint64(len(value)))
	w.WriteString(value)
}

func (w *registrySnapshotTestWire) labels(labels []SnapshotLabel) {
	w.uvarint(uint64(len(labels)))
	for _, label := range labels {
		w.string(label.Name)
		w.string(label.Value)
	}
}

func (w *registrySnapshotTestWire) gaugeSample(labels []SnapshotLabel, value float64) {
	w.labels(labels)
	w.float64(value)
}

func (w *registrySnapshotTestWire) gaugeFamily(name string, labels []SnapshotLabel) {
	w.uvarint(1)
	w.string(name)
	w.byte(registrySnapshotWireGauge)
	w.uvarint(1)
	w.gaugeSample(labels, 1)
}

func (w *registrySnapshotTestWire) histogramFamily(name string, count uint64, sum float64, buckets []RegistryHistogramBucket, labels []SnapshotLabel) {
	w.string(name)
	w.byte(registrySnapshotWireHistogram)
	w.uvarint(1)
	w.labels(labels)
	w.uvarint(count)
	w.float64(sum)
	w.uvarint(uint64(len(buckets)))
	for _, bucket := range buckets {
		w.float64(bucket.UpperBound)
		w.uvarint(bucket.CumulativeCount)
	}
}
