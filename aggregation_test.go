package monitor

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"
	"weak"

	dto "github.com/prometheus/client_model/go"
)

type aggregationTestProvider struct{}

func (aggregationTestProvider) Name() string { return "test" }

func (aggregationTestProvider) GatherSnapshots(context.Context, SnapshotEmitFunc) error { return nil }

var _ SnapshotProvider = aggregationTestProvider{}

func TestAggregationLimitsDefaultsAndNormalization(t *testing.T) {
	want := AggregationLimits{
		MaxSources:                   4_096,
		MaxSourceIDBytes:             1_024,
		MaxFamilies:                  100_000,
		MaxSeries:                    1_000_000,
		MaxExpandedSeries:            16_000_000,
		MaxSnapshotBytes:             128 << 20,
		MaxLabelsPerSeries:           32,
		MaxLabelBytesPerSeries:       16 << 10,
		MaxHistogramBucketsPerSeries: 10_000,
		MaxTotalHistogramBuckets:     16_000_000,
	}
	if got := DefaultAggregationLimits(); !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultAggregationLimits() = %+v, want %+v", got, want)
	}
	got, err := normalizeAggregationLimits(AggregationLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized zero limits = %+v, want %+v", got, want)
	}
}

func TestAggregationLimitsRejectEveryNegativeField(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*AggregationLimits)
	}{
		{name: "sources", mutate: func(l *AggregationLimits) { l.MaxSources = -1 }},
		{name: "source ID bytes", mutate: func(l *AggregationLimits) { l.MaxSourceIDBytes = -1 }},
		{name: "families", mutate: func(l *AggregationLimits) { l.MaxFamilies = -1 }},
		{name: "series", mutate: func(l *AggregationLimits) { l.MaxSeries = -1 }},
		{name: "expanded series", mutate: func(l *AggregationLimits) { l.MaxExpandedSeries = -1 }},
		{name: "snapshot bytes", mutate: func(l *AggregationLimits) { l.MaxSnapshotBytes = -1 }},
		{name: "labels per series", mutate: func(l *AggregationLimits) { l.MaxLabelsPerSeries = -1 }},
		{name: "label bytes per series", mutate: func(l *AggregationLimits) { l.MaxLabelBytesPerSeries = -1 }},
		{name: "histogram buckets per series", mutate: func(l *AggregationLimits) { l.MaxHistogramBucketsPerSeries = -1 }},
		{name: "total histogram buckets", mutate: func(l *AggregationLimits) { l.MaxTotalHistogramBuckets = -1 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := AggregationLimits{}
			test.mutate(&limits)
			if _, err := normalizeAggregationLimits(limits); !errors.Is(err, ErrAggregationInvalidLimits) {
				t.Fatalf("normalize error = %v, want ErrAggregationInvalidLimits", err)
			}
		})
	}
}

func TestAggregationGenerationMergerMergesLocalAndWorkerCanonically(t *testing.T) {
	localCapturedAt := time.Unix(100, 0).UTC()
	workerCapturedAt := time.Unix(200, 0).UTC()
	generationCapturedAt := time.Unix(300, 0).UTC()
	local := aggregationTestRegistrySnapshot(t, "local", "api", localCapturedAt, func(app SnapshotAppender) error {
		return app.AppendScalar("requests_total", Counter, 2, []SnapshotLabel{{Name: "route", Value: "/local"}})
	})
	worker := aggregationTestRegistrySnapshot(t, "worker", "jobs", workerCapturedAt, func(app SnapshotAppender) error {
		return app.AppendScalar("requests_total", Counter, 3, []SnapshotLabel{{Name: "route", Value: "/worker"}})
	})

	merger, err := newAggregationGenerationMerger(generationCapturedAt, SourceSnapshotResult{
		Source: SourceDescriptor{
			SourceID:    "local-control-only",
			ServiceName: "local-service",
			InstanceIP:  "192.0.2.1",
			CustomLabels: map[string]string{
				"environment": "test",
			},
		},
		Snapshot: local,
	}, AggregationLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := merger.Merge(SourceSnapshotResult{
		Source: SourceDescriptor{
			SourceID:    "worker-control-only",
			ServiceName: "worker-service",
			InstanceIP:  "192.0.2.2",
			CustomLabels: map[string]string{
				"environment": "test",
			},
		},
		Snapshot: worker,
	}); err != nil {
		t.Fatal(err)
	}
	built, err := merger.Finish()
	if err != nil {
		t.Fatal(err)
	}

	if built.CapturedAt != generationCapturedAt {
		t.Fatalf("CapturedAt = %v, want generation time %v", built.CapturedAt, generationCapturedAt)
	}
	if got, want := aggregationFamilyNames(built), []string{"local_api_requests_total", "worker_jobs_requests_total"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("families = %v, want %v", got, want)
	}
	if len(built.SourceLabelSets) != 2 || len(built.SourceLabels) != 8 {
		t.Fatalf("source label backing = %d sets/%d labels, want 2/8", len(built.SourceLabelSets), len(built.SourceLabels))
	}

	wants := map[string][]SnapshotLabel{
		"local_api_requests_total": {
			{Name: "_instance_", Value: "192.0.2.1"},
			{Name: "_target_", Value: "local-service"},
			{Name: "environment", Value: "test"},
			{Name: "instance", Value: "192.0.2.1"},
			{Name: "route", Value: "/local"},
		},
		"worker_jobs_requests_total": {
			{Name: "_instance_", Value: "192.0.2.2"},
			{Name: "_target_", Value: "worker-service"},
			{Name: "environment", Value: "test"},
			{Name: "instance", Value: "192.0.2.2"},
			{Name: "route", Value: "/worker"},
		},
	}
	for _, family := range built.Families {
		if family.SampleCount != 1 {
			t.Fatalf("family %q sample count = %d, want 1", family.Name, family.SampleCount)
		}
		sample := built.Samples[family.SampleStart]
		if sample.SourceLabelSetID == 0 {
			t.Fatalf("family %q sample has no interned source label set", family.Name)
		}
		labels := aggregationPublishedLabels(built, sample)
		if !reflect.DeepEqual(labels, wants[family.Name]) {
			t.Fatalf("family %q labels = %#v, want %#v", family.Name, labels, wants[family.Name])
		}
		for _, label := range labels {
			if label.Name == "SourceID" || label.Value == "local-control-only" || label.Value == "worker-control-only" {
				t.Fatalf("SourceID leaked into output label %#v", label)
			}
		}
	}
}

func TestAggregationGenerationMergerAllowsDifferentBusinessLabelSchemas(t *testing.T) {
	local := aggregationTestRegistrySnapshot(t, "shared", "component", time.Unix(1, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 1, []SnapshotLabel{{Name: "route", Value: "/v1"}})
	})
	worker := aggregationTestRegistrySnapshot(t, "shared", "component", time.Unix(2, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 2, []SnapshotLabel{{Name: "status", Value: "ready"}})
	})
	descriptor := aggregationTestSource("local")
	merger, err := newAggregationGenerationMerger(time.Unix(3, 0), SourceSnapshotResult{Source: descriptor, Snapshot: local}, AggregationLimits{})
	if err != nil {
		t.Fatal(err)
	}
	descriptor.SourceID = "worker"
	if err := merger.Merge(SourceSnapshotResult{Source: descriptor, Snapshot: worker}); err != nil {
		t.Fatalf("different business label schemas were rejected: %v", err)
	}
	built, err := merger.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Families) != 1 || built.Families[0].Name != "shared_component_work" || built.Families[0].SampleCount != 2 {
		t.Fatalf("merged family = %#v", built.Families)
	}
	if len(built.SourceLabelSets) != 1 {
		t.Fatalf("identical source labels use %d sets, want one interned set", len(built.SourceLabelSets))
	}
}

func TestAggregationGenerationMergerRejectsCrossSourceConflicts(t *testing.T) {
	tests := []struct {
		name        string
		localMetric func(SnapshotAppender) error
		worker      func(SnapshotAppender) error
		mutate      func(*SourceDescriptor)
		want        error
	}{
		{
			name: "custom fixed label conflict",
			localMetric: func(app SnapshotAppender) error {
				return app.AppendScalar("work", Gauge, 1, nil)
			},
			mutate: func(source *SourceDescriptor) {
				source.CustomLabels = map[string]string{"_target_": "override"}
			},
			want: ErrLabelConflict,
		},
		{
			name: "source business label conflict",
			localMetric: func(app SnapshotAppender) error {
				return app.AppendScalar("work", Gauge, 1, []SnapshotLabel{{Name: "region", Value: "business"}})
			},
			mutate: func(source *SourceDescriptor) {
				source.CustomLabels = map[string]string{"region": "source"}
			},
			want: ErrLabelConflict,
		},
		{
			name: "metric type conflict",
			localMetric: func(app SnapshotAppender) error {
				return app.AppendScalar("work", Gauge, 1, nil)
			},
			worker: func(app SnapshotAppender) error {
				return app.AppendScalar("work", Counter, 2, nil)
			},
			want: ErrMetricTypeConflict,
		},
		{
			name: "derived family conflict",
			localMetric: func(app SnapshotAppender) error {
				return app.AppendHistogram("latency", testClassicHistogram(2, false), nil)
			},
			worker: func(app SnapshotAppender) error {
				return app.AppendScalar("latency_bucket", Gauge, 2, nil)
			},
			want: ErrMetricTypeConflict,
		},
		{
			name: "full label duplicate ignores control source ID",
			localMetric: func(app SnapshotAppender) error {
				return app.AppendScalar("work", Gauge, 1, []SnapshotLabel{{Name: "kind", Value: "same"}})
			},
			worker: func(app SnapshotAppender) error {
				return app.AppendScalar("work", Gauge, 2, []SnapshotLabel{{Name: "kind", Value: "same"}})
			},
			want: ErrDuplicateSeries,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			local := aggregationTestRegistrySnapshot(t, "shared", "component", time.Unix(1, 0), test.localMetric)
			localSource := aggregationTestSource("local")
			if test.mutate != nil {
				test.mutate(&localSource)
			}
			merger, err := newAggregationGenerationMerger(time.Unix(3, 0), SourceSnapshotResult{Source: localSource, Snapshot: local}, AggregationLimits{})
			if test.worker == nil {
				if merger != nil || !errors.Is(err, test.want) {
					t.Fatalf("constructor merger/error = %#v/%v, want nil/%v", merger, err, test.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			worker := aggregationTestRegistrySnapshot(t, "shared", "component", time.Unix(2, 0), test.worker)
			workerSource := aggregationTestSource("worker")
			if err := merger.Merge(SourceSnapshotResult{Source: workerSource, Snapshot: worker}); !errors.Is(err, test.want) {
				t.Fatalf("Merge error = %v, want %v", err, test.want)
			}
			if built, err := merger.Finish(); built != nil || !errors.Is(err, ErrAggregationSourceResult) {
				t.Fatalf("failed generation Finish = %#v/%v, want nil/inactive", built, err)
			}
		})
	}
}

func TestAggregationGenerationMergerRejectsMalformedRegistrySnapshots(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*RegistrySnapshot)
	}{
		{
			name: "common labels",
			mutate: func(value *RegistrySnapshot) {
				value.snapshot.CommonLabels = []snapshotLabel{{Name: "unexpected", Value: "value"}}
			},
		},
		{
			name: "source backing",
			mutate: func(value *RegistrySnapshot) {
				value.snapshot.SourceLabelSets = []snapshotLabelSet{{LabelCount: 1}}
				value.snapshot.SourceLabels = []snapshotLabel{{Name: "unexpected", Value: "value"}}
			},
		},
		{
			name: "input source ID",
			mutate: func(value *RegistrySnapshot) {
				value.snapshot.Samples[0].SourceLabelSetID = 1
			},
		},
		{
			name: "uncovered sample",
			mutate: func(value *RegistrySnapshot) {
				value.snapshot.Samples = append(value.snapshot.Samples, value.snapshot.Samples[0])
			},
		},
		{
			name: "uncovered label",
			mutate: func(value *RegistrySnapshot) {
				value.snapshot.Labels = append(value.snapshot.Labels, snapshotLabel{Name: "unused", Value: "value"})
			},
		},
		{
			name: "scalar with histogram",
			mutate: func(value *RegistrySnapshot) {
				value.snapshot.Samples[0].Histogram = testClassicHistogram(1, false)
			},
		},
		{
			name: "transport payload",
			mutate: func(value *RegistrySnapshot) {
				value.snapshot.textPayload = []byte("unexpected")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := aggregationTestRegistrySnapshot(t, "shared", "component", time.Unix(1, 0), func(app SnapshotAppender) error {
				return app.AppendScalar("work", Gauge, 1, []SnapshotLabel{{Name: "kind", Value: "valid"}})
			})
			test.mutate(value)
			merger, err := newAggregationGenerationMerger(time.Unix(2, 0), SourceSnapshotResult{
				Source: aggregationTestSource("local"), Snapshot: value,
			}, AggregationLimits{})
			if merger != nil || !errors.Is(err, ErrRegistrySnapshotMalformed) {
				t.Fatalf("merger/error = %#v/%v, want nil/ErrRegistrySnapshotMalformed", merger, err)
			}
		})
	}
}

func TestAggregationGenerationMergerRejectsResultContractMisuse(t *testing.T) {
	value := aggregationTestRegistrySnapshot(t, "shared", "component", time.Unix(1, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 1, nil)
	})
	upstream := errors.New("upstream failed")
	for _, test := range []struct {
		name   string
		result SourceSnapshotResult
	}{
		{name: "nil snapshot", result: SourceSnapshotResult{Source: aggregationTestSource("local")}},
		{name: "error without snapshot", result: SourceSnapshotResult{Source: aggregationTestSource("local"), Err: upstream}},
		{name: "error with snapshot", result: SourceSnapshotResult{Source: aggregationTestSource("local"), Snapshot: value, Err: upstream}},
	} {
		t.Run(test.name, func(t *testing.T) {
			merger, err := newAggregationGenerationMerger(time.Unix(2, 0), test.result, AggregationLimits{})
			if merger != nil || !errors.Is(err, ErrAggregationSourceResult) {
				t.Fatalf("merger/error = %#v/%v, want nil/ErrAggregationSourceResult", merger, err)
			}
		})
	}
}

func TestAggregationGenerationMergerValidatesSourceDescriptors(t *testing.T) {
	value := aggregationTestRegistrySnapshot(t, "shared", "component", time.Unix(1, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 1, nil)
	})
	invalidUTF8 := string([]byte{0xff})
	tests := []struct {
		name   string
		mutate func(*SourceDescriptor)
		want   error
	}{
		{name: "empty source ID", mutate: func(source *SourceDescriptor) { source.SourceID = "" }, want: ErrAggregationSourceResult},
		{name: "empty service", mutate: func(source *SourceDescriptor) { source.ServiceName = "" }, want: ErrAggregationSourceResult},
		{name: "empty instance", mutate: func(source *SourceDescriptor) { source.InstanceIP = "" }, want: ErrAggregationSourceResult},
		{name: "source ID UTF-8", mutate: func(source *SourceDescriptor) { source.SourceID = invalidUTF8 }, want: ErrAggregationSourceResult},
		{name: "service UTF-8", mutate: func(source *SourceDescriptor) { source.ServiceName = invalidUTF8 }, want: ErrAggregationSourceResult},
		{name: "instance UTF-8", mutate: func(source *SourceDescriptor) { source.InstanceIP = invalidUTF8 }, want: ErrAggregationSourceResult},
		{name: "custom fixed label", mutate: func(source *SourceDescriptor) { source.CustomLabels = map[string]string{"instance": "override"} }, want: ErrLabelConflict},
		{name: "custom name label", mutate: func(source *SourceDescriptor) { source.CustomLabels = map[string]string{"__name__": "override"} }, want: ErrLabelConflict},
		{name: "custom le label", mutate: func(source *SourceDescriptor) { source.CustomLabels = map[string]string{"le": "1"} }, want: ErrLabelConflict},
		{name: "custom quantile label", mutate: func(source *SourceDescriptor) { source.CustomLabels = map[string]string{"quantile": "1"} }, want: ErrLabelConflict},
		{name: "custom invalid name", mutate: func(source *SourceDescriptor) { source.CustomLabels = map[string]string{"bad-name": "value"} }, want: ErrInvalidLabels},
		{name: "custom invalid value", mutate: func(source *SourceDescriptor) { source.CustomLabels = map[string]string{"valid": invalidUTF8} }, want: ErrInvalidLabels},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := aggregationTestSource("local")
			test.mutate(&source)
			merger, err := newAggregationGenerationMerger(time.Unix(2, 0), SourceSnapshotResult{Source: source, Snapshot: value}, AggregationLimits{})
			if merger != nil || !errors.Is(err, test.want) {
				t.Fatalf("merger/error = %#v/%v, want nil/%v", merger, err, test.want)
			}
		})
	}
}

func TestAggregationGenerationMergerEnforcesEveryCountLimitAtExactBoundary(t *testing.T) {
	capturedAt := time.Unix(10, 0)
	empty := aggregationTestRegistrySnapshot(t, "limit", "empty", capturedAt, func(SnapshotAppender) error { return nil })
	twoFamilies := aggregationTestRegistrySnapshot(t, "limit", "families", capturedAt, func(app SnapshotAppender) error {
		if err := app.AppendScalar("alpha", Gauge, 1, nil); err != nil {
			return err
		}
		return app.AppendScalar("beta", Gauge, 2, nil)
	})
	twoSeries := aggregationTestRegistrySnapshot(t, "limit", "series", capturedAt, func(app SnapshotAppender) error {
		if err := app.AppendScalar("work", Gauge, 1, []SnapshotLabel{{Name: "kind", Value: "a"}}); err != nil {
			return err
		}
		return app.AppendScalar("work", Gauge, 2, []SnapshotLabel{{Name: "kind", Value: "b"}})
	})
	expanded := aggregationTestRegistrySnapshot(t, "limit", "expanded", capturedAt, func(app SnapshotAppender) error {
		if err := app.AppendScalar("work", Gauge, 1, nil); err != nil {
			return err
		}
		return app.AppendHistogram("latency", testClassicHistogram(2, false), nil)
	})
	twoHistograms := aggregationTestRegistrySnapshot(t, "limit", "buckets", capturedAt, func(app SnapshotAppender) error {
		if err := app.AppendHistogram("latency", testClassicHistogram(2, false), []SnapshotLabel{{Name: "kind", Value: "a"}}); err != nil {
			return err
		}
		return app.AppendHistogram("latency", testClassicHistogram(2, false), []SnapshotLabel{{Name: "kind", Value: "b"}})
	})

	tests := []struct {
		name  string
		exact int64
		run   func(int64) error
	}{
		{
			name:  "sources includes local",
			exact: 2,
			run: func(limit int64) error {
				limits := AggregationLimits{MaxSources: limit}
				merger, err := newAggregationGenerationMerger(capturedAt, SourceSnapshotResult{Source: aggregationTestSource("local"), Snapshot: empty}, limits)
				if err != nil {
					return err
				}
				workerSource := aggregationTestSource("worker")
				workerSource.InstanceIP = "192.0.2.11"
				if err := merger.Merge(SourceSnapshotResult{Source: workerSource, Snapshot: empty}); err != nil {
					return err
				}
				_, err = merger.Finish()
				return err
			},
		},
		{
			name:  "source ID bytes",
			exact: int64(len("local")),
			run: func(limit int64) error {
				merger, err := newAggregationGenerationMerger(capturedAt, SourceSnapshotResult{Source: aggregationTestSource("local"), Snapshot: empty}, AggregationLimits{MaxSourceIDBytes: limit})
				if err != nil {
					return err
				}
				_, err = merger.Finish()
				return err
			},
		},
		{
			name:  "families",
			exact: 2,
			run: func(limit int64) error {
				return aggregationTestMergeOne(t, capturedAt, twoFamilies, AggregationLimits{MaxFamilies: limit})
			},
		},
		{
			name:  "logical series",
			exact: 2,
			run: func(limit int64) error {
				return aggregationTestMergeOne(t, capturedAt, twoSeries, AggregationLimits{MaxSeries: limit})
			},
		},
		{
			name:  "expanded series histogram buckets plus three",
			exact: 6,
			run: func(limit int64) error {
				return aggregationTestMergeOne(t, capturedAt, expanded, AggregationLimits{MaxExpandedSeries: limit})
			},
		},
		{
			name:  "histogram buckets per series",
			exact: 2,
			run: func(limit int64) error {
				return aggregationTestMergeOne(t, capturedAt, expanded, AggregationLimits{MaxHistogramBucketsPerSeries: limit})
			},
		},
		{
			name:  "total histogram buckets",
			exact: 4,
			run: func(limit int64) error {
				return aggregationTestMergeOne(t, capturedAt, twoHistograms, AggregationLimits{MaxTotalHistogramBuckets: limit})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.run(test.exact); err != nil {
				t.Fatalf("exact limit %d rejected: %v", test.exact, err)
			}
			if err := test.run(test.exact - 1); !errors.Is(err, ErrAggregationLimit) {
				t.Fatalf("one-over limit %d error = %v, want ErrAggregationLimit", test.exact-1, err)
			}
		})
	}
}

func TestAggregationGenerationMergerEnforcesFullLabelLimitsAtExactBoundary(t *testing.T) {
	capturedAt := time.Unix(10, 0)
	value := aggregationTestRegistrySnapshot(t, "limit", "labels", capturedAt, func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 1, []SnapshotLabel{{Name: "kind", Value: "business"}})
	})
	source := aggregationTestSource("local")
	sourceLabels, err := exportedCommonLabels(Config{ServiceName: source.ServiceName, InstanceIP: source.InstanceIP})
	if err != nil {
		t.Fatal(err)
	}
	exactLabelBytes := int64(len("kind") + len("business"))
	for _, label := range sourceLabels {
		exactLabelBytes += int64(len(label.Name) + len(label.Value))
	}
	for _, test := range []struct {
		name  string
		exact int64
		run   func(int64) error
	}{
		{
			name:  "labels per series includes source labels",
			exact: 4,
			run: func(limit int64) error {
				return aggregationTestMergeOne(t, capturedAt, value, AggregationLimits{MaxLabelsPerSeries: limit})
			},
		},
		{
			name:  "label bytes per series includes source labels",
			exact: exactLabelBytes,
			run: func(limit int64) error {
				return aggregationTestMergeOne(t, capturedAt, value, AggregationLimits{MaxLabelBytesPerSeries: limit})
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.run(test.exact); err != nil {
				t.Fatalf("exact limit %d rejected: %v", test.exact, err)
			}
			if err := test.run(test.exact - 1); !errors.Is(err, ErrAggregationLimit) {
				t.Fatalf("one-over limit %d error = %v, want ErrAggregationLimit", test.exact-1, err)
			}
		})
	}
}

func TestAggregationGenerationMergerEnforcesSnapshotBytesAtExactBoundary(t *testing.T) {
	capturedAt := time.Unix(10, 0)
	value := aggregationTestRegistrySnapshot(t, "limit", "bytes", capturedAt, func(app SnapshotAppender) error {
		return app.AppendScalar("work", Gauge, 1, []SnapshotLabel{{Name: "kind", Value: "business"}})
	})
	run := func(sourceID string, limit int64) error {
		source := aggregationTestSource(sourceID)
		merger, err := newAggregationGenerationMerger(capturedAt, SourceSnapshotResult{Source: source, Snapshot: value}, AggregationLimits{
			MaxSources: 1, MaxSourceIDBytes: 1_024, MaxSnapshotBytes: limit,
		})
		if err != nil {
			return err
		}
		_, err = merger.Finish()
		return err
	}
	minimum := func(sourceID string) int64 {
		low, high := int64(1), int64(1<<20)
		if err := run(sourceID, high); err != nil {
			t.Fatalf("high snapshot budget rejected: %v", err)
		}
		for low < high {
			middle := low + (high-low)/2
			if err := run(sourceID, middle); err == nil {
				high = middle
			} else if errors.Is(err, ErrAggregationLimit) {
				low = middle + 1
			} else {
				t.Fatalf("snapshot budget %d returned unexpected error: %v", middle, err)
			}
		}
		if err := run(sourceID, low); err != nil {
			t.Fatalf("exact snapshot budget %d rejected: %v", low, err)
		}
		if err := run(sourceID, low-1); !errors.Is(err, ErrAggregationLimit) {
			t.Fatalf("one-over snapshot budget %d error = %v, want ErrAggregationLimit", low-1, err)
		}
		return low
	}
	shortExact := minimum("s")
	longExact := minimum(strings.Repeat("x", 1_024))
	if longExact <= shortExact {
		t.Fatalf("snapshot exact budgets short/long SourceID = %d/%d, want control bytes to increase peak", shortExact, longExact)
	}
}

func TestAggregationGenerationMergerOwnsInputsBeforeFinish(t *testing.T) {
	merger, refs := aggregationMergeOwnedInput(t, false)
	for range 10 {
		if refs.cleared() {
			break
		}
		runtime.GC()
	}
	if !refs.cleared() {
		t.Fatal("active merger retained RegistrySnapshot, custom-label, or histogram input backing")
	}
	built, err := merger.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Samples) != 1 || built.Samples[0].Histogram == nil ||
		built.Samples[0].Histogram.GetSampleCount() != 2 || len(built.Samples[0].Histogram.Bucket) != 2 {
		t.Fatalf("owned histogram was not preserved: %#v", built.Samples)
	}
	labels := aggregationPublishedLabels(built, built.Samples[0])
	foundCustom := false
	for _, label := range labels {
		if label.Name == "source_group" && label.Value == "owned-source" {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Fatalf("owned custom label missing from %#v", labels)
	}
}

func TestAggregationGenerationMergerFailureReleasesInputs(t *testing.T) {
	merger, refs := aggregationMergeOwnedInput(t, true)
	if merger != nil {
		t.Fatal("malformed input returned active merger")
	}
	for range 10 {
		if refs.cleared() {
			break
		}
		runtime.GC()
	}
	if !refs.cleared() {
		t.Fatal("failed merger retained RegistrySnapshot, custom-label, or histogram input backing")
	}
}

func TestAggregationMalformedMillionSamplesDoesNotAllocatePerSampleScratch(t *testing.T) {
	canonical := &snapshot{Samples: make([]snapshotSample, 1<<20)}
	value := &RegistrySnapshot{
		SchemaVersion: RegistrySnapshotSchemaVersionV1,
		Namespace:     "malformed",
		Subsystem:     "million",
		snapshot:      canonical,
	}
	limits := AggregationLimits{
		MaxSources:       1,
		MaxSourceIDBytes: int64(len("local")),
		MaxSeries:        2 << 20,
		MaxSnapshotBytes: 64 << 10,
	}
	var mergeErr error
	allocated := task12TotalAlloc(func() {
		_, mergeErr = newAggregationGenerationMerger(time.Unix(2, 0), SourceSnapshotResult{
			Source: aggregationTestSource("local"), Snapshot: value,
		}, limits)
	})
	if !errors.Is(mergeErr, ErrRegistrySnapshotMalformed) {
		t.Fatalf("merge error = %v, want ErrRegistrySnapshotMalformed", mergeErr)
	}
	if allocated > 256<<10 {
		t.Fatalf("malformed million-sample validation allocated %d bytes, want at most %d", allocated, 256<<10)
	}
	t.Logf("malformed million-sample TotalAlloc=%d", allocated)
	runtime.KeepAlive(value)
}

func TestAggregationLargeLabelHeadersAreRejectedBeforeExternalCopy(t *testing.T) {
	const labelCount = 2_048
	labels := make([]snapshotLabel, labelCount)
	for index := range labels {
		labels[index] = snapshotLabel{Name: fmt.Sprintf("label_%04d", index), Value: "x"}
	}
	canonical := &snapshot{
		Families: []snapshotFamily{{Name: "work", MetricType: Gauge, SampleCount: 1}},
		Samples:  []snapshotSample{{LabelCount: labelCount}},
		Labels:   labels,
	}
	value := &RegistrySnapshot{
		SchemaVersion: RegistrySnapshotSchemaVersionV1,
		Namespace:     "large",
		Subsystem:     "labels",
		snapshot:      canonical,
	}
	limits := AggregationLimits{
		MaxSources:             1,
		MaxSourceIDBytes:       int64(len("local")),
		MaxSnapshotBytes:       64 << 10,
		MaxLabelsPerSeries:     4_096,
		MaxLabelBytesPerSeries: 1 << 20,
	}
	var mergeErr error
	allocated := task12TotalAlloc(func() {
		_, mergeErr = newAggregationGenerationMerger(time.Unix(2, 0), SourceSnapshotResult{
			Source: aggregationTestSource("local"), Snapshot: value,
		}, limits)
	})
	if !errors.Is(mergeErr, ErrAggregationLimit) {
		t.Fatalf("merge error = %v, want ErrAggregationLimit", mergeErr)
	}
	if allocated > 64<<10 {
		t.Fatalf("large label rejection allocated %d bytes, want at most %d before copy", allocated, 64<<10)
	}
	t.Logf("large-label preflight TotalAlloc=%d", allocated)
	runtime.KeepAlive(value)
}

func TestAggregationSourceIDControlGrowthHonorsSnapshotPeakBudget(t *testing.T) {
	const (
		sourceCount  = 4_096
		sourceIDSize = 1_024
	)
	value := aggregationTestRegistrySnapshot(t, "control", "empty", time.Unix(1, 0), func(SnapshotAppender) error { return nil })
	sourceIDs := make([]string, sourceCount)
	for index := range sourceIDs {
		prefix := fmt.Sprintf("%04d", index)
		sourceIDs[index] = prefix + strings.Repeat("x", sourceIDSize-len(prefix))
	}
	limits := AggregationLimits{
		MaxSources:       sourceCount,
		MaxSourceIDBytes: sourceIDSize,
		MaxSnapshotBytes: 64 << 10,
	}
	merged := 0
	var mergeErr error
	allocated := task12TotalAlloc(func() {
		localSource := aggregationTestSource(sourceIDs[0])
		merger, err := newAggregationGenerationMerger(time.Unix(2, 0), SourceSnapshotResult{Source: localSource, Snapshot: value}, limits)
		if err != nil {
			mergeErr = err
			return
		}
		merged = 1
		for _, sourceID := range sourceIDs[1:] {
			source := aggregationTestSource(sourceID)
			if err := merger.Merge(SourceSnapshotResult{Source: source, Snapshot: value}); err != nil {
				mergeErr = err
				return
			}
			merged++
		}
		_, mergeErr = merger.Finish()
	})
	if !errors.Is(mergeErr, ErrAggregationLimit) {
		t.Fatalf("merge error = %v after %d sources, want ErrAggregationLimit", mergeErr, merged)
	}
	if merged == 0 || merged >= sourceCount {
		t.Fatalf("merged sources = %d, want early stop in (0,%d)", merged, sourceCount)
	}
	if allocated > 512<<10 {
		t.Fatalf("source ID control growth allocated %d bytes, want at most %d", allocated, 512<<10)
	}
	t.Logf("source ID control stopped after %d sources with TotalAlloc=%d", merged, allocated)
	runtime.KeepAlive(sourceIDs)
}

func TestAggregationRejectsNewFamilyBeforeQualifiedNameAllocation(t *testing.T) {
	local := aggregationTestRegistrySnapshot(t, "local", "base", time.Unix(1, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("existing", Gauge, 1, nil)
	})
	namespace := strings.Repeat("n", 40<<10)
	subsystem := strings.Repeat("s", 40<<10)
	familyName := strings.Repeat("f", 48<<10)
	worker := aggregationTestRegistrySnapshot(t, namespace, subsystem, time.Unix(1, 0), func(app SnapshotAppender) error {
		return app.AppendScalar(familyName, Gauge, 2, nil)
	})
	qualifiedBytes := int64(len(namespace) + len(subsystem) + len(familyName) + 2)
	limits := AggregationLimits{
		MaxSources:       2,
		MaxSourceIDBytes: int64(len("worker")),
		MaxFamilies:      1,
		MaxSnapshotBytes: qualifiedBytes + 1_024,
	}
	merger, err := newAggregationGenerationMerger(time.Unix(2, 0), SourceSnapshotResult{
		Source: aggregationTestSource("local"), Snapshot: local,
	}, limits)
	if err != nil {
		t.Fatal(err)
	}
	workerSource := aggregationTestSource("worker")
	workerSource.InstanceIP = "192.0.2.11"
	var mergeErr error
	allocated := task12TotalAlloc(func() {
		mergeErr = merger.Merge(SourceSnapshotResult{Source: workerSource, Snapshot: worker})
	})
	if !errors.Is(mergeErr, ErrAggregationLimit) {
		t.Fatalf("Merge error = %v, want ErrAggregationLimit", mergeErr)
	}
	if allocated > 64<<10 {
		t.Fatalf("qualified-name preflight allocated %d bytes, want at most %d before concat", allocated, 64<<10)
	}
	t.Logf("qualified-name preflight TotalAlloc=%d", allocated)
	runtime.KeepAlive(worker)
}

func TestAggregationHistogramDerivedNamesArePreflightedWithQualifiedScratch(t *testing.T) {
	local := aggregationTestRegistrySnapshot(t, "local", "base", time.Unix(1, 0), func(app SnapshotAppender) error {
		return app.AppendScalar("existing", Gauge, 1, nil)
	})
	familyName := strings.Repeat("h", 128<<10)
	worker := aggregationTestRegistrySnapshot(t, "worker", "hist", time.Unix(1, 0), func(app SnapshotAppender) error {
		return app.AppendHistogram(familyName, testClassicHistogram(1, false), nil)
	})
	qualifiedBytes := int64(len("worker") + len("hist") + len(familyName) + 2)
	limits := AggregationLimits{
		MaxSources:       2,
		MaxSourceIDBytes: int64(len("worker")),
		MaxFamilies:      2,
		MaxSnapshotBytes: 2*qualifiedBytes + 1_024,
	}
	merger, err := newAggregationGenerationMerger(time.Unix(2, 0), SourceSnapshotResult{
		Source: aggregationTestSource("local"), Snapshot: local,
	}, limits)
	if err != nil {
		t.Fatal(err)
	}
	workerSource := aggregationTestSource("worker")
	workerSource.InstanceIP = "192.0.2.11"
	var mergeErr error
	allocated := task12TotalAlloc(func() {
		mergeErr = merger.Merge(SourceSnapshotResult{Source: workerSource, Snapshot: worker})
	})
	if !errors.Is(mergeErr, ErrAggregationLimit) {
		t.Fatalf("Merge error = %v, want ErrAggregationLimit", mergeErr)
	}
	if allocated > uint64(2*qualifiedBytes) {
		t.Fatalf("histogram derived-name rejection allocated %d bytes, want at most %d", allocated, 2*qualifiedBytes)
	}
	t.Logf("histogram derived-name preflight TotalAlloc=%d", allocated)
	runtime.KeepAlive(worker)
}

type aggregationInputWeakRefs struct {
	wrapper      weak.Pointer[RegistrySnapshot]
	canonical    weak.Pointer[snapshot]
	labelArena   weak.Pointer[byte]
	histogram    weak.Pointer[dto.Histogram]
	customString weak.Pointer[byte]
}

func (r aggregationInputWeakRefs) cleared() bool {
	return r.wrapper.Value() == nil && r.canonical.Value() == nil && r.labelArena.Value() == nil &&
		r.histogram.Value() == nil && r.customString.Value() == nil
}

//go:noinline
func aggregationMergeOwnedInput(t *testing.T, malformed bool) (*aggregationGenerationMerger, aggregationInputWeakRefs) {
	t.Helper()
	value := aggregationTestRegistrySnapshot(t, "owned", "worker", time.Unix(1, 0), func(app SnapshotAppender) error {
		return app.AppendHistogram("latency", testClassicHistogram(2, false), []SnapshotLabel{{Name: "kind", Value: "business"}})
	})
	customBacking := []byte("owned-source")
	customValue := unsafe.String(unsafe.SliceData(customBacking), len(customBacking))
	source := aggregationTestSource("owned-input")
	source.CustomLabels = map[string]string{"source_group": customValue}
	if malformed {
		value.snapshot.textPayload = []byte("invalid")
	}
	refs := aggregationInputWeakRefs{
		wrapper:      weak.Make(value),
		canonical:    weak.Make(value.snapshot),
		labelArena:   weak.Make(unsafe.StringData(value.snapshot.labelArena)),
		histogram:    weak.Make(value.snapshot.Samples[0].Histogram),
		customString: weak.Make(unsafe.SliceData(customBacking)),
	}
	merger, err := newAggregationGenerationMerger(time.Unix(2, 0), SourceSnapshotResult{Source: source, Snapshot: value}, AggregationLimits{})
	if malformed {
		if !errors.Is(err, ErrRegistrySnapshotMalformed) {
			t.Fatalf("malformed ownership input error = %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(value)
	runtime.KeepAlive(source)
	runtime.KeepAlive(customBacking)
	return merger, refs
}

func aggregationTestRegistrySnapshot(t *testing.T, namespace, subsystem string, capturedAt time.Time, collect func(SnapshotAppender) error) *RegistrySnapshot {
	t.Helper()
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:       capturedAt,
		namespace:        namespace,
		subsystem:        subsystem,
		unqualifiedNames: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := collect(builder); err != nil {
		t.Fatal(err)
	}
	canonical, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return &RegistrySnapshot{
		SchemaVersion: RegistrySnapshotSchemaVersionV1,
		CapturedAt:    capturedAt,
		Namespace:     namespace,
		Subsystem:     subsystem,
		snapshot:      canonical,
	}
}

func aggregationFamilyNames(value *snapshot) []string {
	names := make([]string, len(value.Families))
	for i, family := range value.Families {
		names[i] = family.Name
	}
	return names
}

func aggregationPublishedLabels(value *snapshot, sample snapshotSample) []SnapshotLabel {
	source := publishedSourceLabels(value.SourceLabelSets, value.SourceLabels, sample.SourceLabelSetID)
	business := value.Labels[int(sample.LabelStart) : int(sample.LabelStart)+int(sample.LabelCount)]
	cursor := newSnapshotLabelMergeCursor(value.CommonLabels, source, business)
	labels := make([]SnapshotLabel, 0, len(value.CommonLabels)+len(source)+len(business))
	for {
		label, ok := cursor.next()
		if !ok {
			return labels
		}
		labels = append(labels, label)
	}
}

func aggregationTestSource(sourceID string) SourceDescriptor {
	return SourceDescriptor{
		SourceID:    sourceID,
		ServiceName: "service",
		InstanceIP:  "192.0.2.10",
	}
}

func aggregationTestMergeOne(t *testing.T, capturedAt time.Time, value *RegistrySnapshot, limits AggregationLimits) error {
	t.Helper()
	merger, err := newAggregationGenerationMerger(capturedAt, SourceSnapshotResult{
		Source: aggregationTestSource("local"), Snapshot: value,
	}, limits)
	if err != nil {
		return err
	}
	_, err = merger.Finish()
	return err
}
