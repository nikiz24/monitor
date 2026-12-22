package monitor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/eryajf/promwrite"
	"go.uber.org/zap"
)

const defaultRemoteWriteInterval = 15 * time.Second

// ErrRemoteWriteBusy reports that another Remote Write attempt is active.
var ErrRemoteWriteBusy = errors.New("remote write already in progress")

func signalRemoteWrite(wake chan time.Time) {
	if wake == nil || len(wake) != 0 {
		return
	}
	select {
	case wake <- time.Now():
	default:
	}
}

func (m *managerImpl) runRemoteWrite() {
	defer m.wg.Done()
	interval := pickDuration(m.config.RemoteWriteInterval, defaultRemoteWriteInterval)
	if m.remoteWriteWake != nil {
		m.runIdleRemoteWrite(interval)
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.writeScheduledMetrics()
		case <-m.ctx.Done():
			return
		}
	}
}

func (m *managerImpl) runIdleRemoteWrite(interval time.Duration) {
	idleInterval := m.config.RemoteWriteIdleInterval
	nextWrite := time.Now().Add(idleInterval)
	timer := time.NewTimer(time.Until(nextWrite))
	defer timer.Stop()
	wake := m.remoteWriteWake
	for {
		select {
		case <-m.ctx.Done():
			return
		case updatedAt := <-wake:
			// Keep the first update's deadline while more updates arrive.
			wake = nil
			if deadline := updatedAt.Add(interval); deadline.Before(nextWrite) {
				nextWrite = deadline
				timer.Reset(time.Until(nextWrite))
			}
		case <-timer.C:
			// Updates before collection are covered by this write. Updates during
			// collection or sending leave a signal for the next write.
			select {
			case <-m.remoteWriteWake:
			default:
			}
			if m.ctx.Err() != nil {
				return
			}
			delay := idleInterval
			wake = m.remoteWriteWake
			if err := m.writeScheduledMetrics(); err != nil {
				delay = interval
				wake = nil
			}
			nextWrite = time.Now().Add(delay)
			timer.Reset(time.Until(nextWrite))
		}
	}
}

func (m *managerImpl) writeScheduledMetrics() error {
	err := m.writeMetrics()
	if err != nil && m.config.Logger != nil {
		m.config.Logger.Error("Failed to write metrics", zap.Error(err))
	}
	return err
}

// Idle scheduling collects directly so activity following a pull scrape appears
// in the next push, even if the pull snapshot is still cached.
func (m *managerImpl) buildRemoteWriteSnapshot(ctx context.Context) (*snapshot, error) {
	if m.remoteWriteWake != nil {
		// A direct build must finish before Stop detaches its collectors.
		m.lifecycleMu.Lock()
		if m.stopping {
			m.lifecycleMu.Unlock()
			return nil, context.Canceled
		}
		m.wg.Add(1)
		m.lifecycleMu.Unlock()
		defer m.wg.Done()
	}
	if m.snapshotCache == nil {
		return m.buildLegacyRemoteWriteSnapshot(ctx)
	}
	started := time.Now()
	built, err := m.collectCanonicalSnapshot(ctx)
	duration := time.Since(started)
	m.internal.recordSnapshotBuild(built, err, duration)
	if m.aggregationConfig != nil {
		m.internal.recordAggregationBuild(built, err, duration)
	}
	m.reportExporterSnapshotError(err)
	return built, err
}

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
	labels := remoteLabelBuffer{remaining: cap(batch), reuse: batchSize < total}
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
		// The synchronous write and any DNS retry have consumed these labels.
		labels.reset(min(batchSize, total-accepted))
		clear(batch)
		batch = batch[:0]
		return nil
	}

	if err := rangeRemoteSeriesValidated(snapshot, &labels, func(series promwrite.TimeSeries) error {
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
		if family.MetricType != Histogram {
			total += int(family.SampleCount)
			continue
		}
		for index := start; index < end; index++ {
			total += len(snapshot.Samples[index].Histogram.Bucket) + 3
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
	// Callbacks may retain yielded series, so never recycle their label storage.
	labels := remoteLabelBuffer{remaining: remoteSeriesCountValidated(snapshot)}
	return rangeRemoteSeriesValidated(snapshot, &labels, yield)
}

func rangeRemoteSeriesValidated(snapshot *snapshot, labels *remoteLabelBuffer, yield func(promwrite.TimeSeries) error) error {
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
					Labels: labels.remoteLabelsValidated(snapshot, sample, name, extra),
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

// remoteLabelBuffer packs consecutive series into bounded blocks. Only
// batched writes keep blocks for reuse, and only for the duration of one write.
type remoteLabelBuffer struct {
	remaining int // expanded series left in this batch, including the next one
	reuse     bool
	blocks    [][]promwrite.Label
	next      int
	free      []promwrite.Label
}

func (b *remoteLabelBuffer) reset(remaining int) {
	b.remaining = remaining
	b.next = 0
	b.free = nil
}

func (b *remoteLabelBuffer) take(n int) []promwrite.Label {
	const blockLabels = 1024 // 32 KiB on 64-bit systems
	remaining := b.remaining
	b.remaining--
	if len(b.free) < n {
		if n > blockLabels || remaining <= 0 {
			return make([]promwrite.Label, n)
		}
		size := n * min(remaining, blockLabels/n)
		if !b.reuse {
			b.free = make([]promwrite.Label, size)
		} else {
			if b.next == len(b.blocks) {
				b.blocks = append(b.blocks, nil)
			}
			// A later batch may contain wider series.
			if len(b.blocks[b.next]) < n {
				b.blocks[b.next] = make([]promwrite.Label, size)
			}
			b.free = b.blocks[b.next]
			b.next++
		}
	}
	labels := b.free[:n:n]
	b.free = b.free[n:]
	return labels
}

func (b *remoteLabelBuffer) remoteLabelsValidated(snapshot *snapshot, sample snapshotSample, name string, extra *SnapshotLabel) []promwrite.Label {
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
	labels := b.take(1 + len(snapshot.CommonLabels) + len(sourceLabels) + len(businessLabels) + extraCount)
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
