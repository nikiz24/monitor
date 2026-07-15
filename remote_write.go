package monitor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/eryajf/promwrite"
)

// ErrRemoteWriteBusy reports that another Remote Write attempt is active.
var ErrRemoteWriteBusy = errors.New("remote write already in progress")

type remoteWritePartialError struct {
	Accepted    int
	Total       int
	FailedBatch int
	FailedStart int
	FailedEnd   int
	Err         error
}

func (e *remoteWritePartialError) Error() string {
	return fmt.Sprintf(
		"remote write accepted %d/%d series before batch %d range [%d,%d) failed: %v",
		e.Accepted,
		e.Total,
		e.FailedBatch,
		e.FailedStart,
		e.FailedEnd,
		e.Err,
	)
}

func (e *remoteWritePartialError) Unwrap() error { return e.Err }

func (m *managerImpl) writeSnapshot(ctx context.Context, snapshot *snapshot) error {
	total := remoteSeriesCount(snapshot)
	if total == 0 {
		return nil
	}

	batchSize := total
	if m.exporterConfig != nil {
		batchSize = m.exporterConfig.RemoteWriteBatchSeries
	}
	batch := make([]promwrite.TimeSeries, 0, min(batchSize, total))
	accepted := 0
	batchIndex := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		batchLength := len(batch)
		if err := m.sendRemoteWriteBatch(ctx, batch); err != nil {
			clear(batch)
			batch = batch[:0]
			return &remoteWritePartialError{
				Accepted:    accepted,
				Total:       total,
				FailedBatch: batchIndex,
				FailedStart: accepted,
				FailedEnd:   accepted + batchLength,
				Err:         err,
			}
		}
		accepted += batchLength
		batchIndex++
		clear(batch)
		batch = batch[:0]
		return nil
	}

	if err := rangeRemoteSeries(snapshot, func(series promwrite.TimeSeries) error {
		batch = append(batch, series)
		if len(batch) == batchSize {
			return flush()
		}
		return nil
	}); err != nil {
		clear(batch)
		return err
	}
	return flush()
}

func (m *managerImpl) sendRemoteWriteBatch(ctx context.Context, series []promwrite.TimeSeries) error {
	result := remoteWriteFailure
	defer func() {
		m.internal.recordRemoteWriteBatch(result, len(series))
	}()

	client := m.getClient()
	if client == nil {
		return fmt.Errorf("no remote write client configured")
	}
	request := &promwrite.WriteRequest{TimeSeries: series}
	if _, err := client.Write(ctx, request); err != nil {
		if contextErr := remoteWriteContextError(ctx, err); contextErr != nil {
			return fmt.Errorf("writing time series failed: %w", contextErr)
		}
		refreshed := m.refreshDNSContext(ctx, true)
		if contextErr := remoteWriteContextError(ctx, err); contextErr != nil {
			return fmt.Errorf("writing time series failed: %w", contextErr)
		}
		if !refreshed {
			return fmt.Errorf("writing time series failed: %w", err)
		}
		client = m.getClient()
		if client == nil {
			return fmt.Errorf("writing time series failed after dns refresh: no remote write client configured")
		}
		_, retryErr := client.Write(ctx, request)
		if contextErr := remoteWriteContextError(ctx, retryErr); contextErr != nil {
			return fmt.Errorf("writing time series failed after dns refresh: %w", contextErr)
		}
		if retryErr != nil {
			return fmt.Errorf("writing time series failed after dns refresh: %w", retryErr)
		}
	}
	result = remoteWriteSuccess
	return nil
}

func remoteWriteContextError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func remoteSeriesCount(snapshot *snapshot) int {
	if snapshot == nil {
		return 0
	}
	total := 0
	for _, family := range snapshot.Families {
		start := int(family.SampleStart)
		end := start + int(family.SampleCount)
		for index := start; index < end; index++ {
			if family.MetricType == Histogram && index < len(snapshot.Samples) && snapshot.Samples[index].Histogram != nil {
				total += len(snapshot.Samples[index].Histogram.Bucket) + 3
				continue
			}
			total++
		}
	}
	return total
}

func rangeRemoteSeries(snapshot *snapshot, yield func(promwrite.TimeSeries) error) error {
	if snapshot == nil {
		return fmt.Errorf("nil remote write snapshot")
	}
	if yield == nil {
		return fmt.Errorf("nil remote write series callback")
	}
	if snapshot.legacyRemoteWrite && len(snapshot.legacyTimestamps) != len(snapshot.Samples) {
		return fmt.Errorf("malformed legacy snapshot: %d timestamps for %d samples", len(snapshot.legacyTimestamps), len(snapshot.Samples))
	}
	for _, family := range snapshot.Families {
		start := uint64(family.SampleStart)
		end := start + uint64(family.SampleCount)
		if end < start || end > uint64(len(snapshot.Samples)) {
			return fmt.Errorf("malformed snapshot: family %q sample range [%d,%d) for %d samples", family.Name, start, end, len(snapshot.Samples))
		}
		for index := int(start); index < int(end); index++ {
			sample := snapshot.Samples[index]
			sampleTime := snapshot.CapturedAt
			if snapshot.legacyRemoteWrite {
				sampleTime = time.UnixMilli(snapshot.legacyTimestamps[index])
			}
			emit := func(name string, value float64, extra *SnapshotLabel) error {
				return yield(promwrite.TimeSeries{
					Labels: remoteLabels(snapshot, sample, name, extra),
					Sample: promwrite.Sample{Time: sampleTime, Value: value},
				})
			}
			switch family.MetricType {
			case Counter, Gauge:
				if sample.Histogram != nil {
					return fmt.Errorf("malformed snapshot: scalar family %q sample %d has histogram data", family.Name, index)
				}
				if err := emit(family.Name, sample.Value, nil); err != nil {
					return err
				}
			case Histogram:
				if sample.Histogram == nil {
					return fmt.Errorf("%w: nil histogram for %q sample %d", ErrMalformedHistogram, family.Name, index)
				}
				for _, bucket := range sample.Histogram.Bucket {
					bound := strconv.FormatFloat(bucket.GetUpperBound(), 'g', -1, 64)
					if snapshot.legacyRemoteWrite {
						bound = formatLegacyBucketLabel(bucket.GetUpperBound())
					}
					upperBound := SnapshotLabel{
						Name:  "le",
						Value: bound,
					}
					if err := emit(family.Name+"_bucket", float64(bucket.GetCumulativeCount()), &upperBound); err != nil {
						return err
					}
				}
				infinity := SnapshotLabel{Name: "le", Value: "+Inf"}
				if err := emit(family.Name+"_bucket", float64(sample.Histogram.GetSampleCount()), &infinity); err != nil {
					return err
				}
				if err := emit(family.Name+"_sum", sample.Histogram.GetSampleSum(), nil); err != nil {
					return err
				}
				if err := emit(family.Name+"_count", float64(sample.Histogram.GetSampleCount()), nil); err != nil {
					return err
				}
			case Summary:
				return ErrUnsupportedSummary
			default:
				return fmt.Errorf("%w: unsupported metric type %d", ErrMetricTypeConflict, family.MetricType)
			}
		}
	}
	return nil
}

func remoteLabels(snapshot *snapshot, sample snapshotSample, name string, extra *SnapshotLabel) []promwrite.Label {
	extraCount := 0
	if extra != nil {
		extraCount = 1
	}
	labels := make([]promwrite.Label, 0, 1+len(snapshot.CommonLabels)+int(sample.LabelCount)+extraCount)
	labels = append(labels, promwrite.Label{Name: "__name__", Value: name})
	for _, label := range snapshot.CommonLabels {
		labels = append(labels, promwrite.Label{Name: label.Name, Value: label.Value})
	}
	start := int(sample.LabelStart)
	end := start + int(sample.LabelCount)
	if start >= 0 && end >= start && end <= len(snapshot.Labels) {
		for _, label := range snapshot.Labels[start:end] {
			labels = append(labels, promwrite.Label{Name: label.Name, Value: label.Value})
		}
	}
	if extra != nil {
		labels = append(labels, promwrite.Label{Name: extra.Name, Value: extra.Value})
	}
	sort.Slice(labels, func(left, right int) bool {
		return labels[left].Name < labels[right].Name
	})
	return labels
}
