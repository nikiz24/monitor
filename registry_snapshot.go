package monitor

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// RegistrySnapshotSchemaVersionV1 identifies the initial structured registry
// snapshot contract.
const RegistrySnapshotSchemaVersionV1 = "v1"

// RegistrySnapshotGatherer exposes business metrics as an owned structured
// snapshot without changing the legacy Manager interface.
type RegistrySnapshotGatherer interface {
	GatherRegistrySnapshot(context.Context) (*RegistrySnapshot, error)
}

// RegistrySnapshot is an immutable point-in-time view of business metrics.
// Families returns caller-owned copies for public inspection.
type RegistrySnapshot struct {
	SchemaVersion string
	CapturedAt    time.Time
	Namespace     string
	Subsystem     string

	snapshot *snapshot
}

// RegistryFamily groups samples that share a business metric name and type.
type RegistryFamily struct {
	Name       string
	MetricType MetricType
	Samples    []RegistrySample
}

// RegistrySample is one scalar or histogram sample with business labels only.
type RegistrySample struct {
	Value     float64
	Labels    []SnapshotLabel
	Histogram *RegistryHistogram
}

// RegistryHistogram preserves a classic histogram's count, sum, and finite
// cumulative buckets.
type RegistryHistogram struct {
	Count   uint64
	Sum     float64
	Buckets []RegistryHistogramBucket
}

// RegistryHistogramBucket is one finite upper bound and cumulative count.
type RegistryHistogramBucket struct {
	UpperBound      float64
	CumulativeCount uint64
}

// Families returns a deep-copy view that callers may retain or mutate without
// changing the snapshot.
func (s *RegistrySnapshot) Families() []RegistryFamily {
	if s == nil || s.snapshot == nil || len(s.snapshot.Families) == 0 {
		return nil
	}
	families := make([]RegistryFamily, len(s.snapshot.Families))
	for familyIndex, storedFamily := range s.snapshot.Families {
		family := &families[familyIndex]
		family.Name = strings.Clone(storedFamily.Name)
		family.MetricType = storedFamily.MetricType
		family.Samples = make([]RegistrySample, storedFamily.SampleCount)
		for sampleOffset := range storedFamily.SampleCount {
			storedSample := s.snapshot.Samples[storedFamily.SampleStart+sampleOffset]
			sample := &family.Samples[sampleOffset]
			sample.Value = storedSample.Value
			if storedSample.LabelCount > 0 {
				start := storedSample.LabelStart
				sample.Labels = make([]SnapshotLabel, storedSample.LabelCount)
				for labelOffset := range storedSample.LabelCount {
					storedLabel := s.snapshot.Labels[start+uint32(labelOffset)]
					sample.Labels[labelOffset] = SnapshotLabel{
						Name:  strings.Clone(storedLabel.Name),
						Value: strings.Clone(storedLabel.Value),
					}
				}
			}
			if storedSample.Histogram != nil {
				histogram := &RegistryHistogram{
					Count: storedSample.Histogram.GetSampleCount(),
					Sum:   storedSample.Histogram.GetSampleSum(),
				}
				if len(storedSample.Histogram.Bucket) > 0 {
					histogram.Buckets = make([]RegistryHistogramBucket, len(storedSample.Histogram.Bucket))
					for bucketIndex, storedBucket := range storedSample.Histogram.Bucket {
						histogram.Buckets[bucketIndex] = RegistryHistogramBucket{
							UpperBound:      storedBucket.GetUpperBound(),
							CumulativeCount: storedBucket.GetCumulativeCount(),
						}
					}
				}
				sample.Histogram = histogram
			}
		}
	}
	return families
}

// GatherRegistrySnapshot gathers business metrics without transport labels,
// transport self-metrics, exposition payloads, or Remote Write state.
func (m *managerImpl) GatherRegistrySnapshot(ctx context.Context) (*RegistrySnapshot, error) {
	if ctx == nil {
		return nil, fmt.Errorf("registry snapshot context is nil")
	}
	m.lifecycleMu.Lock()
	stopped := m.stopping
	m.lifecycleMu.Unlock()
	if stopped {
		return nil, ErrManagerStopped
	}

	gatherCtx, cancel := context.WithCancelCause(ctx)
	stopManagerCancellation := context.AfterFunc(m.ctx, func() {
		cancel(ErrManagerStopped)
	})
	defer func() {
		stopManagerCancellation()
		cancel(nil)
	}()

	snapshotLimits := DefaultRegistryLimits()
	if m.registryLimits != nil {
		snapshotLimits = *m.registryLimits
	}
	buildConfig := snapshotBuildConfig{
		capturedAt:       time.Now(),
		namespace:        m.config.Namespace,
		subsystem:        m.config.Subsystem,
		unqualifiedNames: true,
		maxSeries:        snapshotLimits.MaxSnapshotSeries,
		maxBytes:         snapshotLimits.MaxSnapshotBytes,
		maxLabels:        snapshotLimits.MaxLabelsPerSeries,
		maxLabelBytes:    snapshotLimits.MaxLabelBytesPerSeries,
	}
	built, err := m.collectSnapshot(gatherCtx, buildConfig, false, false)
	if cause := context.Cause(gatherCtx); cause != nil {
		return nil, cause
	}
	if err != nil {
		return nil, err
	}
	select {
	case <-m.ctx.Done():
		return nil, ErrManagerStopped
	default:
	}
	m.lifecycleMu.Lock()
	stopped = m.stopping
	m.lifecycleMu.Unlock()
	if stopped {
		return nil, ErrManagerStopped
	}
	return &RegistrySnapshot{
		SchemaVersion: RegistrySnapshotSchemaVersionV1,
		CapturedAt:    built.CapturedAt,
		Namespace:     strings.Clone(m.config.Namespace),
		Subsystem:     strings.Clone(m.config.Subsystem),
		snapshot:      built,
	}, nil
}

// GatherRegistrySnapshot gathers from the initialized global manager.
func GatherRegistrySnapshot(ctx context.Context) (*RegistrySnapshot, error) {
	manager := getGlobalManager()
	if manager == nil {
		return nil, fmt.Errorf("monitor system not initialized")
	}
	gatherer, ok := manager.(RegistrySnapshotGatherer)
	if !ok {
		return nil, fmt.Errorf("global monitor manager does not support registry snapshots")
	}
	return gatherer.GatherRegistrySnapshot(ctx)
}
