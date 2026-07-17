package monitor

import (
	"context"
	"errors"
	"fmt"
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
	return m.writeSnapshotWithValidator(ctx, snapshot, validateCanonicalSnapshot)
}

func (m *managerImpl) writeSnapshotWithValidator(ctx context.Context, snapshot *snapshot, validate func(*snapshot) error) error {
	if validate == nil {
		return fmt.Errorf("remote write canonical snapshot: nil validator")
	}
	if err := validate(snapshot); err != nil {
		return fmt.Errorf("remote write canonical snapshot: %w", err)
	}
	if snapshot.legacyRemoteWrite && len(snapshot.legacyTimestamps) != len(snapshot.Samples) {
		return fmt.Errorf("malformed legacy snapshot: %d timestamps for %d samples", len(snapshot.legacyTimestamps), len(snapshot.Samples))
	}
	total := remoteSeriesCountValidated(snapshot)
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

	if err := rangeRemoteSeriesValidated(snapshot, func(series promwrite.TimeSeries) error {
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

func remoteSeriesCountValidated(snapshot *snapshot) int {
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
	return rangeRemoteSeriesWithValidator(snapshot, yield, validateCanonicalSnapshot)
}

func rangeRemoteSeriesWithValidator(snapshot *snapshot, yield func(promwrite.TimeSeries) error, validate func(*snapshot) error) error {
	if snapshot == nil {
		return fmt.Errorf("nil remote write snapshot")
	}
	if yield == nil {
		return fmt.Errorf("nil remote write series callback")
	}
	if validate == nil {
		return fmt.Errorf("remote write canonical snapshot: nil validator")
	}
	if err := validate(snapshot); err != nil {
		return fmt.Errorf("remote write canonical snapshot: %w", err)
	}
	if snapshot.legacyRemoteWrite && len(snapshot.legacyTimestamps) != len(snapshot.Samples) {
		return fmt.Errorf("malformed legacy snapshot: %d timestamps for %d samples", len(snapshot.legacyTimestamps), len(snapshot.Samples))
	}
	return rangeRemoteSeriesValidated(snapshot, yield)
}

func rangeRemoteSeriesValidated(snapshot *snapshot, yield func(promwrite.TimeSeries) error) error {
	for _, family := range snapshot.Families {
		start := int(family.SampleStart)
		end := start + int(family.SampleCount)
		for index := start; index < end; index++ {
			sample := snapshot.Samples[index]
			sampleTime := snapshot.CapturedAt
			if snapshot.legacyRemoteWrite {
				sampleTime = time.UnixMilli(snapshot.legacyTimestamps[index])
			}
			emit := func(name string, value float64, extra *SnapshotLabel) error {
				return yield(promwrite.TimeSeries{
					Labels: remoteLabelsValidated(snapshot, sample, name, extra),
					Sample: promwrite.Sample{Time: sampleTime, Value: value},
				})
			}
			switch family.MetricType {
			case Counter, Gauge:
				if err := emit(family.Name, sample.Value, nil); err != nil {
					return err
				}
			case Histogram:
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
			}
		}
	}
	return nil
}

func remoteLabelsValidated(snapshot *snapshot, sample snapshotSample, name string, extra *SnapshotLabel) []promwrite.Label {
	sourceLabels := publishedSourceLabels(snapshot.SourceLabelSets, snapshot.SourceLabels, sample.SourceLabelSetID)
	start := int(sample.LabelStart)
	businessLabels := snapshot.Labels[start : start+int(sample.LabelCount)]
	extraCount := 0
	var extraArray [1]snapshotLabel
	var extraLabels []snapshotLabel
	if extra != nil {
		extraCount = 1
		extraArray[0] = *extra
		extraLabels = extraArray[:]
	}
	labels := make([]promwrite.Label, 1+len(snapshot.CommonLabels)+len(sourceLabels)+len(businessLabels)+extraCount)
	nameLabel := [1]snapshotLabel{{Name: "__name__", Value: name}}
	streams := [5][]snapshotLabel{nameLabel[:], snapshot.CommonLabels, sourceLabels, businessLabels, extraLabels}
	indexes := [5]int{}
	for outputIndex := range labels {
		selected := -1
		for stream := range streams {
			if indexes[stream] >= len(streams[stream]) {
				continue
			}
			if selected < 0 || compareSnapshotLabel(streams[stream][indexes[stream]], streams[selected][indexes[selected]]) < 0 {
				selected = stream
			}
		}
		if selected < 0 {
			panic("validated remote label merge ended early")
		}
		label := streams[selected][indexes[selected]]
		labels[outputIndex] = promwrite.Label{Name: label.Name, Value: label.Value}
		indexes[selected]++
	}
	return labels
}
