package monitor

import (
	"errors"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

type metricErrorReason uint8

const (
	errorInvalidName metricErrorReason = iota
	errorInvalidLabels
	errorLabelConflict
	errorNonMonotonicCounter
	errorSnapshot
	errorSeriesLimit
	metricErrorReasonCount
)

type snapshotResult uint8

const (
	snapshotSuccess snapshotResult = iota
	snapshotValidationFailure
	snapshotLimitFailure
	snapshotResultCount
)

type snapshotByteKind uint8

const (
	snapshotCanonical snapshotByteKind = iota
	snapshotText
	snapshotGzip
	snapshotByteKindCount
)

type exporterCode uint8

const (
	exporter200 exporterCode = iota
	exporter404
	exporter405
	exporter500
	exporter503
	exporterCodeCount
)

type remoteWriteResult uint8

const (
	remoteWriteSuccess remoteWriteResult = iota
	remoteWriteFailure
	remoteWriteResultCount
)

type aggregationGenerationResult uint8

const (
	aggregationGenerationSuccess aggregationGenerationResult = iota
	aggregationGenerationPartial
	aggregationGenerationFailure
	aggregationGenerationResultCount
)

type aggregationSourceResult uint8

const (
	aggregationSourceSuccess aggregationSourceResult = iota
	aggregationSourceFailure
	aggregationSourceResultCount
)

type droppedSeriesReason uint8

const (
	dropSeriesLimit droppedSeriesReason = iota
	droppedSeriesReasonCount
)

const (
	internalMetricSnapshotBuilds           = "monitor_snapshot_builds_total"
	internalMetricSnapshotDuration         = "monitor_snapshot_build_duration_seconds"
	internalMetricSnapshotSeries           = "monitor_snapshot_series"
	internalMetricSnapshotBytes            = "monitor_snapshot_bytes"
	internalMetricCacheRequests            = "monitor_snapshot_cache_requests_total"
	internalMetricExporterRequests         = "monitor_exporter_requests_total"
	internalMetricExporterInFlight         = "monitor_exporter_requests_in_flight"
	internalMetricErrors                   = "monitor_metric_errors_total"
	internalMetricDroppedSeries            = "monitor_dropped_series_total"
	internalMetricRemoteWriteBatches       = "monitor_remote_write_batches_total"
	internalMetricRemoteWriteBatchSize     = "monitor_remote_write_batch_series"
	internalMetricAggregationGenerations   = "monitor_aggregation_generations_total"
	internalMetricAggregationSourceResults = "monitor_aggregation_source_results_total"
	internalMetricAggregationSources       = "monitor_aggregation_sources"
	internalMetricAggregationDuration      = "monitor_aggregation_duration_seconds"

	internalMetricLabelResult   = "result"
	internalMetricLabelKind     = "kind"
	internalMetricLabelConsumer = "consumer"
	internalMetricLabelCode     = "code"
	internalMetricLabelReason   = "reason"
)

var internalMetricFamilyNames = [...]string{
	internalMetricSnapshotBuilds,
	internalMetricSnapshotDuration,
	internalMetricSnapshotSeries,
	internalMetricSnapshotBytes,
	internalMetricCacheRequests,
	internalMetricExporterRequests,
	internalMetricExporterInFlight,
	internalMetricErrors,
	internalMetricDroppedSeries,
	internalMetricRemoteWriteBatches,
	internalMetricRemoteWriteBatchSize,
}

// aggregationInternalMetricFamilyNames is deliberately separate from the
// legacy self schema. Aggregation=nil managers must keep accepting these names
// as ordinary business metric families.
var aggregationInternalMetricFamilyNames = [...]string{
	internalMetricAggregationGenerations,
	internalMetricAggregationSourceResults,
	internalMetricAggregationSources,
	internalMetricAggregationDuration,
}

var internalMetricLabelNames = [...]string{
	internalMetricLabelResult,
	internalMetricLabelKind,
	internalMetricLabelConsumer,
	internalMetricLabelCode,
	internalMetricLabelReason,
}

var internalMetricFamilySet = func() map[string]struct{} {
	result := make(map[string]struct{}, len(internalMetricFamilyNames))
	for _, name := range internalMetricFamilyNames {
		result[name] = struct{}{}
	}
	return result
}()

func isInternalMetricFamily(name string) bool {
	_, exists := internalMetricFamilySet[name]
	return exists
}

func isInternalMetricLabelName(name string) bool {
	for _, internalName := range internalMetricLabelNames {
		if name == internalName {
			return true
		}
	}
	return false
}

const internalMetricSeriesCount = int(snapshotResultCount) + 2 + int(snapshotByteKindCount) +
	int(cacheConsumerCount)*int(cacheResultCount) + int(exporterCodeCount) + 1 +
	int(metricErrorReasonCount) + int(droppedSeriesReasonCount) +
	int(remoteWriteResultCount) + 1

const aggregationInternalMetricSeriesCount = int(aggregationGenerationResultCount) +
	2*int(aggregationSourceResultCount) + 1

var (
	internalSnapshotResultLabels = [snapshotResultCount][1]SnapshotLabel{
		{{Name: internalMetricLabelResult, Value: "success"}},
		{{Name: internalMetricLabelResult, Value: "validation_failure"}},
		{{Name: internalMetricLabelResult, Value: "limit_failure"}},
	}
	internalSnapshotByteKindLabels = [snapshotByteKindCount][1]SnapshotLabel{
		{{Name: internalMetricLabelKind, Value: "canonical"}},
		{{Name: internalMetricLabelKind, Value: "text"}},
		{{Name: internalMetricLabelKind, Value: "gzip"}},
	}
	internalCacheRequestLabels = [cacheConsumerCount][cacheResultCount][2]SnapshotLabel{
		{
			{{Name: internalMetricLabelConsumer, Value: "push"}, {Name: internalMetricLabelResult, Value: "hit"}},
			{{Name: internalMetricLabelConsumer, Value: "push"}, {Name: internalMetricLabelResult, Value: "miss"}},
		},
		{
			{{Name: internalMetricLabelConsumer, Value: "pull"}, {Name: internalMetricLabelResult, Value: "hit"}},
			{{Name: internalMetricLabelConsumer, Value: "pull"}, {Name: internalMetricLabelResult, Value: "miss"}},
		},
	}
	internalExporterCodeLabels = [exporterCodeCount][1]SnapshotLabel{
		{{Name: internalMetricLabelCode, Value: "200"}},
		{{Name: internalMetricLabelCode, Value: "404"}},
		{{Name: internalMetricLabelCode, Value: "405"}},
		{{Name: internalMetricLabelCode, Value: "500"}},
		{{Name: internalMetricLabelCode, Value: "503"}},
	}
	internalMetricErrorReasonLabels = [metricErrorReasonCount][1]SnapshotLabel{
		{{Name: internalMetricLabelReason, Value: "invalid_name"}},
		{{Name: internalMetricLabelReason, Value: "invalid_labels"}},
		{{Name: internalMetricLabelReason, Value: "label_conflict"}},
		{{Name: internalMetricLabelReason, Value: "non_monotonic_counter"}},
		{{Name: internalMetricLabelReason, Value: "snapshot"}},
		{{Name: internalMetricLabelReason, Value: "series_limit"}},
	}
	internalDroppedSeriesReasonLabels = [droppedSeriesReasonCount][1]SnapshotLabel{
		{{Name: internalMetricLabelReason, Value: "series_limit"}},
	}
	internalRemoteWriteResultLabels = [remoteWriteResultCount][1]SnapshotLabel{
		{{Name: internalMetricLabelResult, Value: "success"}},
		{{Name: internalMetricLabelResult, Value: "failure"}},
	}
	internalAggregationGenerationResultLabels = [aggregationGenerationResultCount][1]SnapshotLabel{
		{{Name: internalMetricLabelResult, Value: "success"}},
		{{Name: internalMetricLabelResult, Value: "partial"}},
		{{Name: internalMetricLabelResult, Value: "failure"}},
	}
	internalAggregationSourceResultLabels = [aggregationSourceResultCount][1]SnapshotLabel{
		{{Name: internalMetricLabelResult, Value: "success"}},
		{{Name: internalMetricLabelResult, Value: "failure"}},
	}
)

type internalMetrics struct {
	metricErrors                [metricErrorReasonCount]atomic.Uint64
	lastErrorLog                [metricErrorReasonCount]atomic.Int64
	droppedSeries               atomic.Uint64
	lastDroppedSeriesLog        atomic.Int64
	collectorRegistrationErrors atomic.Uint64
	snapshotBuilds              [snapshotResultCount]atomic.Uint64
	snapshotDurationNanos       atomic.Uint64
	snapshotSeries              atomic.Int64
	snapshotBytes               [snapshotByteKindCount]atomic.Int64
	cacheRequests               [cacheConsumerCount][cacheResultCount]atomic.Uint64
	exporterRequests            [exporterCodeCount]atomic.Uint64
	exporterInFlight            atomic.Int64
	remoteWriteBatches          [remoteWriteResultCount]atomic.Uint64
	remoteWriteBatchSeries      atomic.Int64
	aggregationGenerations      [aggregationGenerationResultCount]atomic.Uint64
	aggregationSourceResults    [aggregationSourceResultCount]atomic.Uint64
	aggregationSources          [aggregationSourceResultCount]atomic.Int64
	aggregationDurationNanos    atomic.Uint64
}

var _ SnapshotCollector = (*internalMetrics)(nil)

func (*internalMetrics) Name() string { return "monitor_internal" }

// Collect is intentionally empty: SDK self-metrics bypass public collection
// and are appended directly to canonical snapshots through CollectTo.
func (*internalMetrics) Collect() []Metric { return nil }

func (*internalMetrics) reserveAggregationCapacity(app SnapshotAppender) error {
	capacityAppender, ok := app.(snapshotCapacityAppender)
	if !ok {
		return nil
	}
	return capacityAppender.reserveSnapshotCapacity(internalAggregationCapacityHint())
}

func internalAggregationCapacityHint() snapshotCapacityHint {
	hint := snapshotCapacityHint{
		sampleCount: internalMetricSeriesCount + aggregationInternalMetricSeriesCount,
		familyCount: len(internalMetricFamilyNames) + len(aggregationInternalMetricFamilyNames),
	}
	addLabels := func(labels []SnapshotLabel) {
		labelBytes := int64(0)
		for _, label := range labels {
			labelBytes += int64(len(label.Name) + len(label.Value))
		}
		hint.labelCount += len(labels)
		hint.labelDataBytes += labelBytes
		if len(labels) > hint.maxSampleLabels {
			hint.maxSampleLabels = len(labels)
		}
		if labelBytes > hint.maxSampleLabelBytes {
			hint.maxSampleLabelBytes = labelBytes
		}
	}
	for result := snapshotResult(0); result < snapshotResultCount; result++ {
		addLabels(internalSnapshotResultLabels[result][:])
	}
	for kind := snapshotByteKind(0); kind < snapshotByteKindCount; kind++ {
		addLabels(internalSnapshotByteKindLabels[kind][:])
	}
	for consumer := cacheConsumer(0); consumer < cacheConsumerCount; consumer++ {
		for result := cacheResult(0); result < cacheResultCount; result++ {
			addLabels(internalCacheRequestLabels[consumer][result][:])
		}
	}
	for code := exporterCode(0); code < exporterCodeCount; code++ {
		addLabels(internalExporterCodeLabels[code][:])
	}
	for reason := metricErrorReason(0); reason < metricErrorReasonCount; reason++ {
		addLabels(internalMetricErrorReasonLabels[reason][:])
	}
	for reason := droppedSeriesReason(0); reason < droppedSeriesReasonCount; reason++ {
		addLabels(internalDroppedSeriesReasonLabels[reason][:])
	}
	for result := remoteWriteResult(0); result < remoteWriteResultCount; result++ {
		addLabels(internalRemoteWriteResultLabels[result][:])
	}
	for result := aggregationGenerationResult(0); result < aggregationGenerationResultCount; result++ {
		addLabels(internalAggregationGenerationResultLabels[result][:])
	}
	for repeat := 0; repeat < 2; repeat++ {
		for result := aggregationSourceResult(0); result < aggregationSourceResultCount; result++ {
			addLabels(internalAggregationSourceResultLabels[result][:])
		}
	}
	return hint
}

func (m *internalMetrics) CollectTo(app SnapshotAppender) error {
	for result := snapshotResult(0); result < snapshotResultCount; result++ {
		if err := app.AppendScalar(internalMetricSnapshotBuilds, Counter,
			float64(m.snapshotBuilds[result].Load()), internalSnapshotResultLabels[result][:]); err != nil {
			return err
		}
	}
	if err := app.AppendScalar(internalMetricSnapshotDuration, Gauge,
		float64(m.snapshotDurationNanos.Load())/float64(time.Second), nil); err != nil {
		return err
	}
	if err := app.AppendScalar(internalMetricSnapshotSeries, Gauge, float64(m.snapshotSeries.Load()), nil); err != nil {
		return err
	}
	for kind := snapshotByteKind(0); kind < snapshotByteKindCount; kind++ {
		if err := app.AppendScalar(internalMetricSnapshotBytes, Gauge,
			float64(m.snapshotBytes[kind].Load()), internalSnapshotByteKindLabels[kind][:]); err != nil {
			return err
		}
	}
	for consumer := cacheConsumer(0); consumer < cacheConsumerCount; consumer++ {
		for result := cacheResult(0); result < cacheResultCount; result++ {
			if err := app.AppendScalar(internalMetricCacheRequests, Counter,
				float64(m.cacheRequests[consumer][result].Load()), internalCacheRequestLabels[consumer][result][:]); err != nil {
				return err
			}
		}
	}
	for code := exporterCode(0); code < exporterCodeCount; code++ {
		if err := app.AppendScalar(internalMetricExporterRequests, Counter,
			float64(m.exporterRequests[code].Load()), internalExporterCodeLabels[code][:]); err != nil {
			return err
		}
	}
	if err := app.AppendScalar(internalMetricExporterInFlight, Gauge,
		float64(m.exporterInFlight.Load()), nil); err != nil {
		return err
	}
	for reason := metricErrorReason(0); reason < metricErrorReasonCount; reason++ {
		if err := app.AppendScalar(internalMetricErrors, Counter,
			float64(m.metricErrors[reason].Load()), internalMetricErrorReasonLabels[reason][:]); err != nil {
			return err
		}
	}
	for reason := droppedSeriesReason(0); reason < droppedSeriesReasonCount; reason++ {
		if err := app.AppendScalar(internalMetricDroppedSeries, Counter,
			float64(m.droppedSeries.Load()), internalDroppedSeriesReasonLabels[reason][:]); err != nil {
			return err
		}
	}
	for result := remoteWriteResult(0); result < remoteWriteResultCount; result++ {
		if err := app.AppendScalar(internalMetricRemoteWriteBatches, Counter,
			float64(m.remoteWriteBatches[result].Load()), internalRemoteWriteResultLabels[result][:]); err != nil {
			return err
		}
	}
	return app.AppendScalar(internalMetricRemoteWriteBatchSize, Gauge,
		float64(m.remoteWriteBatchSeries.Load()), nil)
}

// CollectAggregationTo appends aggregation-only self-metrics. Callers must
// invoke it only while building a transport-active aggregation generation.
func (m *internalMetrics) CollectAggregationTo(app SnapshotAppender) error {
	for result := aggregationGenerationResult(0); result < aggregationGenerationResultCount; result++ {
		if err := app.AppendScalar(internalMetricAggregationGenerations, Counter,
			float64(m.aggregationGenerations[result].Load()), internalAggregationGenerationResultLabels[result][:]); err != nil {
			return err
		}
	}
	for result := aggregationSourceResult(0); result < aggregationSourceResultCount; result++ {
		if err := app.AppendScalar(internalMetricAggregationSourceResults, Counter,
			float64(m.aggregationSourceResults[result].Load()), internalAggregationSourceResultLabels[result][:]); err != nil {
			return err
		}
	}
	for result := aggregationSourceResult(0); result < aggregationSourceResultCount; result++ {
		if err := app.AppendScalar(internalMetricAggregationSources, Gauge,
			float64(m.aggregationSources[result].Load()), internalAggregationSourceResultLabels[result][:]); err != nil {
			return err
		}
	}
	return app.AppendScalar(internalMetricAggregationDuration, Gauge,
		float64(m.aggregationDurationNanos.Load())/float64(time.Second), nil)
}

func (m *internalMetrics) recordAggregationBuild(built *snapshot, err error, duration time.Duration) {
	if duration < 0 {
		duration = 0
	}
	m.aggregationDurationNanos.Store(uint64(duration))
	if err != nil {
		m.aggregationGenerations[aggregationGenerationFailure].Add(1)
		return
	}

	result := aggregationGenerationSuccess
	if built != nil && (built.aggregation.Partial || built.aggregation.FailedSources > 0) {
		result = aggregationGenerationPartial
	}
	m.aggregationGenerations[result].Add(1)
	if built == nil || !built.aggregation.Valid {
		return
	}
	m.aggregationSourceResults[aggregationSourceSuccess].Add(uint64(built.aggregation.SucceededSources))
	m.aggregationSourceResults[aggregationSourceFailure].Add(uint64(built.aggregation.FailedSources))
	m.aggregationSources[aggregationSourceSuccess].Store(built.aggregation.SucceededSources)
	m.aggregationSources[aggregationSourceFailure].Store(built.aggregation.FailedSources)
}

func (m *internalMetrics) recordMetricError(reason metricErrorReason) {
	if reason >= metricErrorReasonCount {
		return
	}
	m.metricErrors[reason].Add(1)
}

func (m *internalMetrics) recordDroppedSeries(reason droppedSeriesReason) {
	if reason >= droppedSeriesReasonCount {
		return
	}
	m.droppedSeries.Add(1)
}

func (m *internalMetrics) recordSnapshotResult(result snapshotResult, duration time.Duration, series int, canonicalBytes int64) {
	if result >= snapshotResultCount {
		return
	}
	m.snapshotBuilds[result].Add(1)
	if duration < 0 {
		duration = 0
	}
	m.snapshotDurationNanos.Store(uint64(duration))
	m.snapshotSeries.Store(int64(series))
	m.snapshotBytes[snapshotCanonical].Store(canonicalBytes)
}

func (m *internalMetrics) recordSnapshotBuild(built *snapshot, err error, duration time.Duration) {
	if err != nil {
		m.recordMetricError(errorSnapshot)
	}
	m.recordSnapshotResult(classifySnapshotError(err), duration, snapshotSeriesCount(built), snapshotCanonicalBytes(built))
}

func (m *internalMetrics) recordSnapshotEncoding(textBytes, gzipBytes int64, err error) {
	if err != nil {
		textBytes = 0
		gzipBytes = 0
	}
	m.snapshotBytes[snapshotText].Store(textBytes)
	m.snapshotBytes[snapshotGzip].Store(gzipBytes)
}

func (m *internalMetrics) recordCacheRequest(consumer cacheConsumer, result cacheResult) {
	if consumer >= cacheConsumerCount || result >= cacheResultCount {
		return
	}
	m.cacheRequests[consumer][result].Add(1)
}

func (m *internalMetrics) recordExporterRequest(code exporterCode) {
	if code >= exporterCodeCount {
		return
	}
	m.exporterRequests[code].Add(1)
}

func (m *internalMetrics) addExporterInFlight(delta int64) {
	m.exporterInFlight.Add(delta)
}

func (m *internalMetrics) recordRemoteWriteBatch(result remoteWriteResult, series int) {
	if result >= remoteWriteResultCount {
		return
	}
	m.remoteWriteBatches[result].Add(1)
	m.remoteWriteBatchSeries.Store(int64(series))
}

func classifyMetricError(err error) metricErrorReason {
	switch {
	case errors.Is(err, ErrInvalidMetricName):
		return errorInvalidName
	case errors.Is(err, ErrLabelConflict):
		return errorLabelConflict
	case errors.Is(err, ErrNonMonotonicCounter):
		return errorNonMonotonicCounter
	case errors.Is(err, ErrReservedMetricName):
		return errorInvalidName
	case errors.Is(err, ErrSeriesLimit):
		return errorSeriesLimit
	default:
		return errorInvalidLabels
	}
}

func classifySnapshotError(err error) snapshotResult {
	switch {
	case err == nil:
		return snapshotSuccess
	case errors.Is(err, ErrSnapshotLimit), errors.Is(err, ErrRetiredPayloadBusy):
		return snapshotLimitFailure
	default:
		return snapshotValidationFailure
	}
}

func reportGlobalMetricError(err error) {
	mgr := getGlobalManager()
	impl, ok := mgr.(*managerImpl)
	if !ok || impl.internal == nil {
		return
	}
	if errors.Is(err, ErrSeriesLimit) {
		impl.internal.recordMetricError(errorSeriesLimit)
		impl.internal.recordDroppedSeries(dropSeriesLimit)
		if impl.config.Logger == nil {
			return
		}
		now := time.Now().UnixNano()
		last := impl.internal.lastDroppedSeriesLog.Load()
		if now-last < int64(time.Minute) || !impl.internal.lastDroppedSeriesLog.CompareAndSwap(last, now) {
			return
		}
		impl.config.Logger.Warn("monitor series dropped", zap.Error(err))
		return
	}

	reason := classifyMetricError(err)
	impl.internal.recordMetricError(reason)
	if impl.config.Logger == nil {
		return
	}

	now := time.Now().UnixNano()
	last := impl.internal.lastErrorLog[reason].Load()
	if now-last < int64(time.Minute) || !impl.internal.lastErrorLog[reason].CompareAndSwap(last, now) {
		return
	}
	impl.config.Logger.Warn("monitor metric rejected",
		zap.Error(err),
		zap.Uint8("reason", uint8(reason)))
}
