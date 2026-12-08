package monitor

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrSeriesLimit              = errors.New("monitor series limit reached")
	ErrCollectorLimiterConflict = errors.New("monitor collector already attached to a different series limiter")
	ErrManagerStopped           = errors.New("monitor manager stopped")
)

const (
	// The fixed charge covers Histogram/Desc state, count objects, slice headers,
	// and allocator padding. Each slot covers a bound, hot/cold counts, and exemplar state.
	histogramStoreFixedBytes     int64 = 2048
	histogramStoreBytesPerBucket int64 = 64
	maxSeriesReservationBytes          = int64(^uint64(0) >> 1)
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
	unqualifiedNames    bool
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

type managerRegisteredCollector interface {
	registerManager(*collectorRegistrationToken, *seriesLimiter) (bool, error)
	unregisterManager(*collectorRegistrationToken)
}

type collectorRegistrationToken struct {
	limited                 bool
	reserveInternalFamilies bool
	labelNames              []string
	remoteWriteWake         chan time.Time
}

type collectorRegistrations struct {
	limited   *collectorRegistrationToken
	push      map[*collectorRegistrationToken]struct{}
	labelRefs map[string]int
	// Published lists are immutable so metric writes can notify without taking a lock.
	remoteWriteWakes atomic.Pointer[[]chan time.Time]
}

type seriesReservationPlan struct {
	target        *seriesReservation
	name          string
	businessPairs []string
	extraBytes    int64
}

type seriesReservationResize struct {
	limiter     *seriesLimiter
	reservation *seriesReservation
	oldBytes    int64
	newBytes    int64
	prepared    bool
}

type admissionCleanupCollector interface {
	cleanupExpiredForAdmission()
}

func histogramStoreExtraBytes(finiteBuckets int64) (int64, error) {
	maxFiniteBuckets := (maxSeriesReservationBytes-histogramStoreFixedBytes)/histogramStoreBytesPerBucket - 1
	if finiteBuckets < 0 || finiteBuckets > maxFiniteBuckets {
		return 0, ErrSeriesLimit
	}
	return histogramStoreFixedBytes + histogramStoreBytesPerBucket*(finiteBuckets+1), nil
}

func (l *seriesLimiter) reserve(name string, businessPairs []string) (seriesReservation, error) {
	return l.reserveWithExtra(name, businessPairs, 0)
}

func (l *seriesLimiter) reserveWithExtra(name string, businessPairs []string, extraBytes int64) (seriesReservation, error) {
	reservation := seriesReservation{}
	err := l.reserveBatch([]seriesReservationPlan{{
		target:        &reservation,
		name:          name,
		businessPairs: businessPairs,
		extraBytes:    extraBytes,
	}})
	return reservation, err
}

func (l *seriesLimiter) reserveBatch(plans []seriesReservationPlan) error {
	if len(plans) == 0 {
		return nil
	}
	charges := make([]int64, len(plans))
	var totalCharge int64
	for i, plan := range plans {
		charge, labelCount, labelBytes := l.seriesCharge(plan.name, plan.businessPairs)
		if plan.target == nil || plan.target.active ||
			l.maxLabels > 0 && labelCount > l.maxLabels ||
			l.maxLabelBytes > 0 && labelBytes > int64(l.maxLabelBytes) ||
			plan.extraBytes < 0 || charge > maxSeriesReservationBytes-plan.extraBytes {
			return ErrSeriesLimit
		}
		charge += plan.extraBytes
		if charge > 0 && totalCharge > maxSeriesReservationBytes-charge {
			return ErrSeriesLimit
		}
		charges[i] = charge
		totalCharge += charge
	}
	seriesCharge := int64(len(plans))

	cleaned := false
	for {
		l.mu.Lock()
		currentSeries := l.series.Load()
		currentBytes := l.bytes.Load()
		if !cleaned && l.underPressure(currentSeries, currentBytes, seriesCharge, totalCharge) {
			now := l.currentTime()
			if l.lastPressureCleanup.IsZero() || now.Sub(l.lastPressureCleanup) >= time.Minute {
				l.lastPressureCleanup = now
				l.mu.Unlock()
				l.runCleanup()
				cleaned = true
				continue
			}
		}

		if !l.overLimit(currentSeries, currentBytes, seriesCharge, totalCharge) {
			l.series.Add(seriesCharge)
			l.bytes.Add(totalCharge)
			for i, plan := range plans {
				*plan.target = seriesReservation{bytes: charges[i], active: true, owner: l}
			}
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()

		if cleaned {
			return ErrSeriesLimit
		}
		l.runCleanup()
		cleaned = true
	}
}

func (l *seriesLimiter) resizeReservation(reservation *seriesReservation, name string, businessPairs []string, extraBytes int64) error {
	resize, err := l.prepareReservationResize(reservation, name, businessPairs, extraBytes)
	if err != nil {
		return err
	}
	return resize.commit()
}

func (l *seriesLimiter) prepareReservationResize(reservation *seriesReservation, name string, businessPairs []string, extraBytes int64) (seriesReservationResize, error) {
	resize := seriesReservationResize{}
	charge, labelCount, labelBytes := l.seriesCharge(name, businessPairs)
	if reservation == nil ||
		l.maxLabels > 0 && labelCount > l.maxLabels ||
		l.maxLabelBytes > 0 && labelBytes > int64(l.maxLabelBytes) ||
		extraBytes < 0 || charge > maxSeriesReservationBytes-extraBytes {
		return resize, ErrSeriesLimit
	}
	charge += extraBytes

	cleaned := false
	for {
		l.mu.Lock()
		if !reservation.active || reservation.owner != l {
			l.mu.Unlock()
			return resize, ErrSeriesLimit
		}
		delta := charge - reservation.bytes
		if delta <= 0 {
			resize = seriesReservationResize{
				limiter:     l,
				reservation: reservation,
				oldBytes:    reservation.bytes,
				newBytes:    charge,
				prepared:    true,
			}
			l.mu.Unlock()
			return resize, nil
		}
		currentBytes := l.bytes.Load()
		if !cleaned && reachesPressure(currentBytes, delta, l.maxBytes) {
			now := l.currentTime()
			if l.lastPressureCleanup.IsZero() || now.Sub(l.lastPressureCleanup) >= time.Minute {
				l.lastPressureCleanup = now
				l.mu.Unlock()
				l.runCleanup()
				cleaned = true
				continue
			}
		}
		if !wouldOverflowInt64(currentBytes, delta) && !exceedsLimit(currentBytes, delta, l.maxBytes) {
			l.bytes.Add(delta)
			oldBytes := reservation.bytes
			reservation.bytes = charge
			resize = seriesReservationResize{
				limiter:     l,
				reservation: reservation,
				oldBytes:    oldBytes,
				newBytes:    charge,
				prepared:    true,
			}
			l.mu.Unlock()
			return resize, nil
		}
		l.mu.Unlock()
		if cleaned {
			return resize, ErrSeriesLimit
		}
		l.runCleanup()
		cleaned = true
	}
}

func (r *seriesReservationResize) commit() error {
	if !r.prepared {
		return nil
	}
	if r.newBytes < r.oldBytes {
		r.limiter.mu.Lock()
		if !r.reservation.active || r.reservation.owner != r.limiter || r.reservation.bytes != r.oldBytes {
			r.limiter.mu.Unlock()
			return ErrSeriesLimit
		}
		r.limiter.bytes.Add(r.newBytes - r.oldBytes)
		r.reservation.bytes = r.newBytes
		r.limiter.mu.Unlock()
	}
	r.prepared = false
	return nil
}

func (r *seriesReservationResize) rollback() {
	if !r.prepared {
		return
	}
	if r.newBytes > r.oldBytes {
		r.limiter.mu.Lock()
		if r.reservation.active && r.reservation.owner == r.limiter && r.reservation.bytes == r.newBytes {
			r.limiter.bytes.Add(r.oldBytes - r.newBytes)
			r.reservation.bytes = r.oldBytes
		}
		r.limiter.mu.Unlock()
	}
	r.prepared = false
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

func checkCollectorBinding(registrations *collectorRegistrations, token *collectorRegistrationToken, current, requested *seriesLimiter) (bool, error) {
	if token.limited {
		if registrations.limited == token {
			return true, nil
		}
		if registrations.limited != nil || len(registrations.push) != 0 || requested == nil || current != nil && current != requested {
			return false, ErrCollectorLimiterConflict
		}
		return false, nil
	}

	if _, exists := registrations.push[token]; exists {
		return true, nil
	}
	if registrations.limited != nil || current != nil {
		return false, ErrCollectorLimiterConflict
	}
	return false, nil
}

func commitCollectorBinding(registrations *collectorRegistrations, token *collectorRegistrationToken) {
	if token.limited {
		registrations.limited = token
	} else {
		if registrations.push == nil {
			registrations.push = make(map[*collectorRegistrationToken]struct{})
		}
		registrations.push[token] = struct{}{}
	}
	if token.remoteWriteWake != nil {
		registrations.updateRemoteWriteWakes()
	}
	if len(token.labelNames) == 0 {
		return
	}
	if registrations.labelRefs == nil {
		registrations.labelRefs = make(map[string]int, len(token.labelNames))
	}
	for _, name := range token.labelNames {
		registrations.labelRefs[name]++
	}
}

func unregisterCollectorBinding(registrations *collectorRegistrations, token *collectorRegistrationToken) bool {
	if token.limited {
		if registrations.limited != token {
			return false
		}
		registrations.limited = nil
		if token.remoteWriteWake != nil {
			registrations.updateRemoteWriteWakes()
		}
		releaseCollectorLabelRefs(registrations, token)
		return true
	}
	if _, exists := registrations.push[token]; !exists {
		return false
	}
	delete(registrations.push, token)
	if len(registrations.push) == 0 {
		registrations.push = nil
	}
	if token.remoteWriteWake != nil {
		registrations.updateRemoteWriteWakes()
	}
	releaseCollectorLabelRefs(registrations, token)
	return false
}

func (r *collectorRegistrations) updateRemoteWriteWakes() {
	var wakes []chan time.Time
	if r.limited != nil && r.limited.remoteWriteWake != nil {
		wakes = append(wakes, r.limited.remoteWriteWake)
	}
	for token := range r.push {
		if token.remoteWriteWake != nil {
			wakes = append(wakes, token.remoteWriteWake)
		}
	}
	if len(wakes) == 0 {
		r.remoteWriteWakes.Store(nil)
		return
	}
	r.remoteWriteWakes.Store(&wakes)
}

func (r *collectorRegistrations) notifyRemoteWrite() {
	if wakes := r.remoteWriteWakes.Load(); wakes != nil {
		for _, wake := range *wakes {
			signalRemoteWrite(wake)
		}
	}
}

func releaseCollectorLabelRefs(registrations *collectorRegistrations, token *collectorRegistrationToken) {
	for _, name := range token.labelNames {
		if registrations.labelRefs[name] <= 1 {
			delete(registrations.labelRefs, name)
		} else {
			registrations.labelRefs[name]--
		}
	}
	if len(registrations.labelRefs) == 0 {
		registrations.labelRefs = nil
	}
}

func validateRegistrationLabelPairs(pairs []string, labelNames map[string]int) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if labelNames[pairs[i]] != 0 {
			return fmt.Errorf("%w: label %q conflicts with manager common label", ErrLabelConflict, pairs[i])
		}
	}
	return nil
}

func validateTokenLabelPairs(pairs []string, token *collectorRegistrationToken) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		for _, name := range token.labelNames {
			if pairs[i] == name {
				return fmt.Errorf("%w: label %q conflicts with manager common label", ErrLabelConflict, pairs[i])
			}
		}
	}
	return nil
}

func collectorHasRegistrations(registrations *collectorRegistrations) bool {
	return registrations.limited != nil || len(registrations.push) != 0
}

func moveSeriesReservation(reservation *seriesReservation, moved *[]seriesReservation) {
	if reservation.active {
		*moved = append(*moved, *reservation)
	}
	*reservation = seriesReservation{}
}

func releaseMovedReservations(reservations []seriesReservation) {
	for i := range reservations {
		releaseSeriesReservation(&reservations[i])
	}
}

func (l *seriesLimiter) seriesCharge(name string, businessPairs []string) (int64, int, int64) {
	charge := int64(256) + int64(len(name))
	if !l.unqualifiedNames {
		charge += int64(len(l.namespace)) + 1 + int64(len(l.subsystem)) + 1
	}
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

func (l *seriesLimiter) underPressure(currentSeries, currentBytes, seriesCharge, byteCharge int64) bool {
	return reachesPressure(currentSeries, seriesCharge, l.maxSeries) || reachesPressure(currentBytes, byteCharge, l.maxBytes)
}

func (l *seriesLimiter) overLimit(currentSeries, currentBytes, seriesCharge, byteCharge int64) bool {
	return wouldOverflowInt64(currentSeries, seriesCharge) || wouldOverflowInt64(currentBytes, byteCharge) ||
		exceedsLimit(currentSeries, seriesCharge, l.maxSeries) || exceedsLimit(currentBytes, byteCharge, l.maxBytes)
}

func wouldOverflowInt64(current, added int64) bool {
	return current < 0 || added < 0 || current > maxSeriesReservationBytes-added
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
