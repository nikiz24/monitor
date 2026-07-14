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
	metricErrorReasonCount
)

type internalMetrics struct {
	metricErrors                [metricErrorReasonCount]atomic.Uint64
	lastErrorLog                [metricErrorReasonCount]atomic.Int64
	droppedSeries               atomic.Uint64
	lastDroppedSeriesLog        atomic.Int64
	collectorRegistrationErrors atomic.Uint64
}

func (m *internalMetrics) recordMetricError(reason metricErrorReason) {
	if reason >= metricErrorReasonCount {
		return
	}
	m.metricErrors[reason].Add(1)
}

func classifyMetricError(err error) metricErrorReason {
	switch {
	case errors.Is(err, ErrInvalidMetricName):
		return errorInvalidName
	case errors.Is(err, ErrLabelConflict):
		return errorLabelConflict
	case errors.Is(err, ErrNonMonotonicCounter):
		return errorNonMonotonicCounter
	default:
		return errorInvalidLabels
	}
}

func reportGlobalMetricError(err error) {
	mgr := getGlobalManager()
	impl, ok := mgr.(*managerImpl)
	if !ok || impl.internal == nil {
		return
	}
	if errors.Is(err, ErrSeriesLimit) {
		impl.internal.droppedSeries.Add(1)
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
