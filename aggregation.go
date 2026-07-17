package monitor

import (
	"context"
	"errors"
	"fmt"
)

var (
	// ErrAggregationInvalidConfig identifies an invalid AggregationConfig value.
	ErrAggregationInvalidConfig = errors.New("invalid aggregation config")
	// ErrAggregationInvalidLimits identifies an invalid AggregationLimits value.
	ErrAggregationInvalidLimits = errors.New("invalid aggregation limits")
	// ErrAggregationLimit identifies a generation rejected by an aggregation limit.
	ErrAggregationLimit = errors.New("aggregation limit exceeded")
	// ErrAggregationSourceResult identifies an invalid result passed to the merger.
	ErrAggregationSourceResult = errors.New("invalid aggregation source result")
	// ErrAggregationProviderContract identifies provider callback lifecycle misuse.
	ErrAggregationProviderContract = errors.New("aggregation provider contract violation")
)

// SnapshotProvider emits source snapshots during one gather operation.
type SnapshotProvider interface {
	// Name is the provider's bounded control-plane identity. It is not exported
	// as a Prometheus label.
	Name() string
	// GatherSnapshots must call emit synchronously and serially, must not retain
	// it, and must not call it after GatherSnapshots returns. A result containing
	// Err reports one failed source: that source is skipped and the successfully
	// built generation is partial. Returning an error from GatherSnapshots is a
	// provider-fatal failure and rejects the entire generation. Providers must
	// respond to ctx cancellation promptly; the SDK cannot forcibly stop one
	// that ignores the context.
	GatherSnapshots(ctx context.Context, emit SnapshotEmitFunc) error
}

// SnapshotEmitFunc synchronously consumes one source snapshot result.
type SnapshotEmitFunc func(SourceSnapshotResult) error

// SourceSnapshotResult carries one source identity and exactly one of Snapshot
// or Err. Snapshot is a successful source result. Err is a single-source
// failure: aggregation skips that source and marks an otherwise successful
// generation partial.
type SourceSnapshotResult struct {
	Source   SourceDescriptor
	Snapshot *RegistrySnapshot
	Err      error
}

// SourceDescriptor supplies control-plane identity and exported source labels.
type SourceDescriptor struct {
	SourceID     string
	ServiceName  string
	InstanceIP   string
	CustomLabels map[string]string
}

// AggregationLimits bounds one fully merged snapshot generation. Zero fields
// use DefaultAggregationLimits; negative fields are invalid.
type AggregationLimits struct {
	MaxSources                   int64
	MaxSourceIDBytes             int64
	MaxFamilies                  int64
	MaxSeries                    int64
	MaxExpandedSeries            int64
	MaxSnapshotBytes             int64
	MaxLabelsPerSeries           int64
	MaxLabelBytesPerSeries       int64
	MaxHistogramBucketsPerSeries int64
	MaxTotalHistogramBuckets     int64
}

// DefaultAggregationLimits returns finite limits for one aggregate generation.
func DefaultAggregationLimits() AggregationLimits {
	return AggregationLimits{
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
}

func normalizeAggregationLimits(limits AggregationLimits) (AggregationLimits, error) {
	defaults := DefaultAggregationLimits()
	values := []*int64{
		&limits.MaxSources,
		&limits.MaxSourceIDBytes,
		&limits.MaxFamilies,
		&limits.MaxSeries,
		&limits.MaxExpandedSeries,
		&limits.MaxSnapshotBytes,
		&limits.MaxLabelsPerSeries,
		&limits.MaxLabelBytesPerSeries,
		&limits.MaxHistogramBucketsPerSeries,
		&limits.MaxTotalHistogramBuckets,
	}
	defaultValues := [...]int64{
		defaults.MaxSources,
		defaults.MaxSourceIDBytes,
		defaults.MaxFamilies,
		defaults.MaxSeries,
		defaults.MaxExpandedSeries,
		defaults.MaxSnapshotBytes,
		defaults.MaxLabelsPerSeries,
		defaults.MaxLabelBytesPerSeries,
		defaults.MaxHistogramBucketsPerSeries,
		defaults.MaxTotalHistogramBuckets,
	}
	for i, value := range values {
		if *value < 0 {
			return AggregationLimits{}, fmt.Errorf("%w: field %d is negative", ErrAggregationInvalidLimits, i)
		}
		if *value == 0 {
			*value = defaultValues[i]
		}
	}
	return limits, nil
}
