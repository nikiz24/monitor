package monitor

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrSeriesLimit              = errors.New("monitor series limit reached")
	ErrCollectorLimiterConflict = errors.New("monitor collector already attached to a different series limiter")
)

type seriesReservation struct {
	bytes  int64
	active bool
	owner  *seriesLimiter
}

type seriesLimiter struct {
	mu                  sync.Mutex
	namespace           string
	subsystem           string
	commonLabels        []validatedLabel
	maxSeries           int64
	maxBytes            int64
	maxLabels           int
	maxLabelBytes       int
	cleanup             func()
	series              atomic.Int64
	bytes               atomic.Int64
	now                 func() time.Time
	lastPressureCleanup time.Time
}

type seriesLimitedCollector interface {
	setSeriesLimiter(*seriesLimiter) error
}

type admissionCleanupCollector interface {
	cleanupExpiredForAdmission()
}

func (l *seriesLimiter) reserve(name string, businessPairs []string) (seriesReservation, error) {
	charge, labelCount, labelBytes := l.seriesCharge(name, businessPairs)
	if l.maxLabels > 0 && labelCount > l.maxLabels ||
		l.maxLabelBytes > 0 && labelBytes > int64(l.maxLabelBytes) {
		return seriesReservation{}, ErrSeriesLimit
	}

	cleaned := false
	for {
		l.mu.Lock()
		currentSeries := l.series.Load()
		currentBytes := l.bytes.Load()
		if !cleaned && l.underPressure(currentSeries, currentBytes, charge) {
			now := l.currentTime()
			if l.lastPressureCleanup.IsZero() || now.Sub(l.lastPressureCleanup) >= time.Minute {
				l.lastPressureCleanup = now
				l.mu.Unlock()
				l.runCleanup()
				cleaned = true
				continue
			}
		}

		if !l.overLimit(currentSeries, currentBytes, charge) {
			l.series.Add(1)
			l.bytes.Add(charge)
			l.mu.Unlock()
			return seriesReservation{bytes: charge, active: true, owner: l}, nil
		}
		l.mu.Unlock()

		if cleaned {
			return seriesReservation{}, ErrSeriesLimit
		}
		l.runCleanup()
		cleaned = true
	}
}

func (l *seriesLimiter) forceAccount(name string, businessPairs []string) seriesReservation {
	charge, _, _ := l.seriesCharge(name, businessPairs)
	l.mu.Lock()
	l.series.Add(1)
	l.bytes.Add(charge)
	l.mu.Unlock()
	return seriesReservation{bytes: charge, active: true, owner: l}
}

func (l *seriesLimiter) release(reservation *seriesReservation) {
	if reservation == nil {
		return
	}
	if reservation.owner != nil && reservation.owner != l {
		reservation.owner.release(reservation)
		return
	}
	l.mu.Lock()
	if reservation.active && reservation.owner == l {
		reservation.active = false
		l.series.Add(-1)
		l.bytes.Add(-reservation.bytes)
	}
	l.mu.Unlock()
}

func releaseSeriesReservation(reservation *seriesReservation) {
	if reservation != nil && reservation.owner != nil {
		reservation.owner.release(reservation)
	}
}

func (l *seriesLimiter) seriesCharge(name string, businessPairs []string) (int64, int, int64) {
	charge := int64(256) + int64(len(l.namespace)) + 1 + int64(len(l.subsystem)) + 1 + int64(len(name))
	labelCount := len(l.commonLabels) + len(businessPairs)/2
	var labelBytes int64
	for _, label := range l.commonLabels {
		pairBytes := int64(len(label.Name)) + int64(len(label.Value))
		labelBytes += pairBytes
		charge += 32 + pairBytes
	}
	for i := 0; i+1 < len(businessPairs); i += 2 {
		pairBytes := int64(len(businessPairs[i])) + int64(len(businessPairs[i+1]))
		labelBytes += pairBytes
		charge += 32 + pairBytes
	}
	return charge, labelCount, labelBytes
}

func (l *seriesLimiter) underPressure(currentSeries, currentBytes, charge int64) bool {
	return reachesPressure(currentSeries, 1, l.maxSeries) || reachesPressure(currentBytes, charge, l.maxBytes)
}

func (l *seriesLimiter) overLimit(currentSeries, currentBytes, charge int64) bool {
	return exceedsLimit(currentSeries, 1, l.maxSeries) || exceedsLimit(currentBytes, charge, l.maxBytes)
}

func reachesPressure(current, added, limit int64) bool {
	if limit <= 0 {
		return false
	}
	threshold := limit - limit/5
	return current >= threshold || added >= threshold-current
}

func exceedsLimit(current, added, limit int64) bool {
	if limit <= 0 {
		return false
	}
	return current > limit-added
}

func (l *seriesLimiter) currentTime() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *seriesLimiter) runCleanup() {
	if l.cleanup != nil {
		l.cleanup()
	}
}
