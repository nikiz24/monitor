package monitor

import (
	"errors"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSeriesLimiterExactChargeAndRelease(t *testing.T) {
	limiter := &seriesLimiter{
		namespace: "ns",
		subsystem: "worker",
		commonLabels: []validatedLabel{
			{Name: "_instance_", Value: "10.0.0.1"},
			{Name: "region", Value: "west"},
		},
		maxSeries:     10,
		maxBytes:      1 << 20,
		maxLabels:     10,
		maxLabelBytes: 1 << 10,
		now:           time.Now,
	}

	reservation, err := limiter.reserve("requests_total", []string{"route", "/v1", "status", "200"})
	if err != nil {
		t.Fatal(err)
	}

	wantBytes := int64(256 +
		len("ns") + 1 + len("worker") + 1 + len("requests_total") +
		32 + len("_instance_") + len("10.0.0.1") +
		32 + len("region") + len("west") +
		32 + len("route") + len("/v1") +
		32 + len("status") + len("200"))
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series = %d, want 1", got)
	}
	if got := limiter.bytes.Load(); got != wantBytes {
		t.Fatalf("bytes = %d, want %d", got, wantBytes)
	}
	if !reservation.active || reservation.bytes != wantBytes {
		t.Fatalf("reservation = %+v, want active with %d bytes", reservation, wantBytes)
	}

	limiter.release(&reservation)
	limiter.release(&reservation)
	if got := limiter.series.Load(); got != 0 {
		t.Fatalf("series after release = %d, want 0", got)
	}
	if got := limiter.bytes.Load(); got != 0 {
		t.Fatalf("bytes after release = %d, want 0", got)
	}
}

func TestHistogramStoreExtraBytesUsesConservativeCheckedFormula(t *testing.T) {
	tests := []struct {
		name          string
		finiteBuckets int64
		want          int64
	}{
		{name: "empty", finiteBuckets: 0, want: 2048 + 64},
		{name: "one", finiteBuckets: 1, want: 2048 + 64*2},
		{name: "default", finiteBuckets: int64(len(defaultHistogramBuckets)), want: 2048 + 64*int64(len(defaultHistogramBuckets)+1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := histogramStoreExtraBytes(test.finiteBuckets)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("extra bytes = %d, want %d", got, test.want)
			}
		})
	}

	maxFiniteBuckets := (int64(^uint64(0)>>1)-histogramStoreFixedBytes)/histogramStoreBytesPerBucket - 1
	if _, err := histogramStoreExtraBytes(maxFiniteBuckets); err != nil {
		t.Fatalf("exact arithmetic boundary rejected: %v", err)
	}
	for _, finiteBuckets := range []int64{-1, maxFiniteBuckets + 1} {
		if _, err := histogramStoreExtraBytes(finiteBuckets); !errors.Is(err, ErrSeriesLimit) {
			t.Fatalf("bucket count %d error = %v, want ErrSeriesLimit", finiteBuckets, err)
		}
	}
	limiter := newTestSeriesLimiter(10, maxSeriesReservationBytes, 10, 1<<10, nil)
	maxExtra, err := histogramStoreExtraBytes(maxFiniteBuckets)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := limiter.reserveWithExtra("overflow", nil, maxExtra); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("combined charge overflow error = %v, want ErrSeriesLimit", err)
	}
	assertLimiterEmpty(t, limiter)
}

func TestSeriesLimiterUnlimitedTotalsRejectAtomicOverflow(t *testing.T) {
	t.Run("batch", func(t *testing.T) {
		limiter := newTestSeriesLimiter(0, 0, 10, 1<<10, nil)
		limiter.series.Store(maxSeriesReservationBytes)
		limiter.bytes.Store(maxSeriesReservationBytes)
		reservation, err := limiter.reserve("overflow_total", nil)
		if !errors.Is(err, ErrSeriesLimit) {
			t.Fatalf("reserve error = %v, want ErrSeriesLimit", err)
		}
		if reservation.active || limiter.series.Load() != maxSeriesReservationBytes || limiter.bytes.Load() != maxSeriesReservationBytes {
			t.Fatalf("overflow admission mutated totals: reservation=%+v series=%d bytes=%d", reservation, limiter.series.Load(), limiter.bytes.Load())
		}
	})

	t.Run("resize", func(t *testing.T) {
		limiter := newTestSeriesLimiter(0, 0, 10, 1<<10, nil)
		base, _, _ := limiter.seriesCharge("latency_seconds", nil)
		reservation := seriesReservation{bytes: base, active: true, owner: limiter}
		limiter.series.Store(1)
		limiter.bytes.Store(maxSeriesReservationBytes - 32)
		if err := limiter.resizeReservation(&reservation, "latency_seconds", nil, 64); !errors.Is(err, ErrSeriesLimit) {
			t.Fatalf("resize error = %v, want ErrSeriesLimit", err)
		}
		if reservation.bytes != base || limiter.bytes.Load() != maxSeriesReservationBytes-32 {
			t.Fatalf("overflow resize mutated state: reservation=%+v bytes=%d", reservation, limiter.bytes.Load())
		}
	})
}

func TestHistogramAdmissionChargesExactExtraBeforeStorage(t *testing.T) {
	tests := []struct {
		name          string
		finiteBuckets int
		insert        func(*HistogramCollector) error
	}{
		{name: "empty", finiteBuckets: 0, insert: func(collector *HistogramCollector) error {
			return collector.tryRegisterHistogram("latency_seconds", nil)
		}},
		{name: "one", finiteBuckets: 1, insert: func(collector *HistogramCollector) error {
			return collector.tryRegisterHistogram("latency_seconds", []float64{1})
		}},
		{name: "many", finiteBuckets: 8, insert: func(collector *HistogramCollector) error {
			return collector.tryRegisterHistogram("latency_seconds", []float64{1, 2, 3, 4, 5, 6, 7, 8})
		}},
		{name: "default", finiteBuckets: len(defaultHistogramBuckets), insert: func(collector *HistogramCollector) error {
			return collector.tryObserve("latency_seconds", 1)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			probe := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
			wantBytes := testHistogramReservationBytes(t, probe, "latency_seconds", test.finiteBuckets)

			exact := newTestSeriesLimiter(10, wantBytes, 10, 1<<10, nil)
			accepted := NewHistogramCollector("histogram", nil)
			if err := accepted.setSeriesLimiter(exact); err != nil {
				t.Fatal(err)
			}
			if err := test.insert(accepted); err != nil {
				t.Fatalf("exact byte limit rejected: %v", err)
			}
			if got := exact.bytes.Load(); got != wantBytes {
				t.Fatalf("accounted bytes = %d, want %d", got, wantBytes)
			}

			below := newTestSeriesLimiter(10, wantBytes-1, 10, 1<<10, nil)
			rejected := NewHistogramCollector("histogram", nil)
			if err := rejected.setSeriesLimiter(below); err != nil {
				t.Fatal(err)
			}
			if err := test.insert(rejected); !errors.Is(err, ErrSeriesLimit) {
				t.Fatalf("one-below byte limit error = %v, want ErrSeriesLimit", err)
			}
			if got := len(rejected.histograms); got != 0 {
				t.Fatalf("histograms after rejected preflight = %d, want 0", got)
			}
			assertLimiterEmpty(t, below)
		})
	}
}

func TestHistogramLimitRejectionDoesNotAllocateBucketSizedStorage(t *testing.T) {
	const largeBucketCount = 1 << 20
	largeBuckets := make([]float64, largeBucketCount)
	for index := range largeBuckets {
		largeBuckets[index] = float64(index + 1)
	}
	measure := func(buckets []float64) (uint64, float64) {
		collector := NewHistogramCollector("histogram", nil)
		limiter := newTestSeriesLimiter(1, 1, 10, 1<<10, nil)
		if err := collector.setSeriesLimiter(limiter); err != nil {
			t.Fatal(err)
		}
		var registerErr error
		allocated := task12TotalAlloc(func() {
			registerErr = collector.tryRegisterHistogram("latency_seconds", buckets)
		})
		if !errors.Is(registerErr, ErrSeriesLimit) {
			t.Fatalf("limit rejection error = %v, want ErrSeriesLimit", registerErr)
		}
		if len(collector.histograms) != 0 {
			t.Fatal("limit rejection stored a histogram")
		}
		assertLimiterEmpty(t, limiter)
		allocs, measured := measuredAllocsPerRun(1, func() {
			if err := collector.tryRegisterHistogram("latency_seconds", buckets); !errors.Is(err, ErrSeriesLimit) {
				panic(err)
			}
		})
		if !measured {
			allocs = 0
		}
		return allocated, allocs
	}

	smallBytes, smallAllocs := measure([]float64{1})
	largeBytes, largeAllocs := measure(largeBuckets)
	if largeBytes > smallBytes+64<<10 {
		t.Fatalf("limit rejection TotalAlloc grew with buckets: 1=%d, %d=%d", smallBytes, largeBucketCount, largeBytes)
	}
	if largeAllocs > smallAllocs+1 {
		t.Fatalf("limit rejection allocations grew with buckets: 1=%g, %d=%g", smallAllocs, largeBucketCount, largeAllocs)
	}
	t.Logf("histogram limit rejection: 1 bucket=%d B/%g allocs, %d buckets=%d B/%g allocs",
		smallBytes, smallAllocs, largeBucketCount, largeBytes, largeAllocs)
}

func TestHistogramInvalidBucketsRollbackAdmissionAndReplacementCharges(t *testing.T) {
	t.Run("new reservation", func(t *testing.T) {
		limiter := newTestSeriesLimiter(2, 1<<20, 10, 1<<10, nil)
		collector := NewHistogramCollector("histogram", nil)
		if err := collector.setSeriesLimiter(limiter); err != nil {
			t.Fatal(err)
		}
		if err := collector.tryRegisterHistogram("latency_seconds", []float64{2, 1, 1}); err == nil {
			t.Fatal("invalid buckets returned nil error")
		}
		if len(collector.histograms) != 0 {
			t.Fatal("invalid buckets stored a histogram")
		}
		assertLimiterEmpty(t, limiter)
	})

	for _, test := range []struct {
		name    string
		initial []float64
		invalid []float64
	}{
		{name: "grow", initial: []float64{1}, invalid: []float64{1, 2, 3, 4, 5, 5}},
		{name: "shrink", initial: []float64{1, 2, 3, 4, 5, 6}, invalid: []float64{1, 1}},
	} {
		t.Run(test.name+" replacement", func(t *testing.T) {
			limiter := newTestSeriesLimiter(2, 1<<20, 10, 1<<10, nil)
			collector := NewHistogramCollector("histogram", nil)
			if err := collector.setSeriesLimiter(limiter); err != nil {
				t.Fatal(err)
			}
			if err := collector.tryRegisterHistogram("latency_seconds", test.initial); err != nil {
				t.Fatal(err)
			}
			before := collector.histograms["latency_seconds"]
			beforeBytes := limiter.bytes.Load()
			beforeReservation := before.reservation
			if err := collector.tryRegisterHistogram("latency_seconds", test.invalid); err == nil {
				t.Fatal("invalid replacement returned nil error")
			}
			after := collector.histograms["latency_seconds"]
			if after != before || after.extraBytes != before.extraBytes || after.reservation != beforeReservation {
				t.Fatalf("invalid replacement mutated entry: before=%+v after=%+v", before, after)
			}
			if got := limiter.bytes.Load(); got != beforeBytes {
				t.Fatalf("invalid replacement bytes = %d, want rollback to %d", got, beforeBytes)
			}
			if got := limiter.series.Load(); got != 1 {
				t.Fatalf("invalid replacement series = %d, want 1", got)
			}
		})
	}
}

func TestPreparedReservationShrinkRetainsCapacityUntilCommitOrRollback(t *testing.T) {
	limiter := newTestSeriesLimiter(2, 1<<20, 10, 1<<10, nil)
	largeExtra, err := histogramStoreExtraBytes(8)
	if err != nil {
		t.Fatal(err)
	}
	smallExtra, err := histogramStoreExtraBytes(1)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := limiter.reserveWithExtra("latency_seconds", nil, largeExtra)
	if err != nil {
		t.Fatal(err)
	}
	oldBytes := reservation.bytes
	resize, err := limiter.prepareReservationResize(&reservation, "latency_seconds", nil, smallExtra)
	if err != nil {
		t.Fatal(err)
	}
	wantReservationBytes := oldBytes - (largeExtra - smallExtra)
	if reservation.bytes != oldBytes {
		t.Fatalf("prepared reservation bytes = %d, want old capacity %d retained", reservation.bytes, oldBytes)
	}
	if got := limiter.bytes.Load(); got != oldBytes {
		t.Fatalf("prepared limiter bytes = %d, want old capacity %d retained", got, oldBytes)
	}
	resize.rollback()
	if reservation.bytes != oldBytes || limiter.bytes.Load() != oldBytes {
		t.Fatalf("rollback reservation/limiter bytes = %d/%d, want %d/%d", reservation.bytes, limiter.bytes.Load(), oldBytes, oldBytes)
	}

	resize, err = limiter.prepareReservationResize(&reservation, "latency_seconds", nil, smallExtra)
	if err != nil {
		t.Fatal(err)
	}
	if err := resize.commit(); err != nil {
		t.Fatal(err)
	}
	if reservation.bytes != wantReservationBytes || limiter.bytes.Load() != wantReservationBytes {
		t.Fatalf("commit reservation/limiter bytes = %d/%d, want %d/%d",
			reservation.bytes, limiter.bytes.Load(), wantReservationBytes, wantReservationBytes)
	}
}

func TestHistogramPrefilledAttachmentUsesInsertionCharge(t *testing.T) {
	newPrefilled := func(t *testing.T) *HistogramCollector {
		t.Helper()
		collector := NewHistogramCollector("histogram", nil)
		if err := collector.tryRegisterHistogram("custom_seconds", []float64{1, 2, 3}); err != nil {
			t.Fatal(err)
		}
		if err := collector.tryObserve("default_seconds", 1); err != nil {
			t.Fatal(err)
		}
		return collector
	}
	collector := newPrefilled(t)
	probe := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
	customBytes := testHistogramReservationBytes(t, probe, "custom_seconds", 3)
	defaultBytes := testHistogramReservationBytes(t, probe, "default_seconds", len(defaultHistogramBuckets))
	wantBytes := customBytes + defaultBytes
	limiter := newTestSeriesLimiter(10, wantBytes, 10, 1<<10, nil)
	if err := collector.setSeriesLimiter(limiter); err != nil {
		t.Fatalf("exact prefilled attachment rejected: %v", err)
	}
	if got := limiter.bytes.Load(); got != wantBytes {
		t.Fatalf("prefilled accounted bytes = %d, want %d", got, wantBytes)
	}
	if got := collector.histograms["custom_seconds"].reservation.bytes; got != customBytes {
		t.Fatalf("custom reservation bytes = %d, want %d", got, customBytes)
	}
	if got := collector.histograms["default_seconds"].reservation.bytes; got != defaultBytes {
		t.Fatalf("default reservation bytes = %d, want %d", got, defaultBytes)
	}

	rejected := newPrefilled(t)
	below := newTestSeriesLimiter(10, wantBytes-1, 10, 1<<10, nil)
	if err := rejected.setSeriesLimiter(below); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("one-below prefilled attachment error = %v, want ErrSeriesLimit", err)
	}
	assertLimiterEmpty(t, below)
	if rejected.limiter != nil || rejected.histograms["custom_seconds"].reservation.active || rejected.histograms["default_seconds"].reservation.active {
		t.Fatal("rejected prefilled attachment mutated collector ownership")
	}
}

func TestHistogramReplacementReaccountsStorageTransactionally(t *testing.T) {
	limiter := newTestSeriesLimiter(1, 1<<20, 10, 1<<10, nil)
	collector := NewHistogramCollector("histogram", nil)
	if err := collector.setSeriesLimiter(limiter); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryRegisterHistogram("latency_seconds", []float64{1}); err != nil {
		t.Fatal(err)
	}
	oneBytes := testHistogramReservationBytes(t, limiter, "latency_seconds", 1)
	manyBytes := testHistogramReservationBytes(t, limiter, "latency_seconds", 8)
	if got := limiter.bytes.Load(); got != oneBytes {
		t.Fatalf("initial accounted bytes = %d, want %d", got, oneBytes)
	}
	collector.mutex.RLock()
	before := collector.histograms["latency_seconds"]
	collector.mutex.RUnlock()

	limiter.maxBytes = manyBytes - 1
	if err := collector.tryRegisterHistogram("latency_seconds", []float64{1, 2, 3, 4, 5, 6, 7, 8}); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("one-below replacement error = %v, want ErrSeriesLimit", err)
	}
	collector.mutex.RLock()
	afterReject := collector.histograms["latency_seconds"]
	collector.mutex.RUnlock()
	if afterReject != before || limiter.bytes.Load() != oneBytes {
		t.Fatalf("rejected replacement mutated storage: entry changed=%t bytes=%d want=%d", afterReject != before, limiter.bytes.Load(), oneBytes)
	}

	limiter.maxBytes = manyBytes
	if err := collector.tryRegisterHistogram("latency_seconds", []float64{1, 2, 3, 4, 5, 6, 7, 8}); err != nil {
		t.Fatalf("exact replacement rejected: %v", err)
	}
	if got := limiter.bytes.Load(); got != manyBytes {
		t.Fatalf("grown replacement bytes = %d, want %d", got, manyBytes)
	}
	emptyBytes := testHistogramReservationBytes(t, limiter, "latency_seconds", 0)
	if err := collector.tryRegisterHistogram("latency_seconds", nil); err != nil {
		t.Fatalf("smaller replacement rejected: %v", err)
	}
	if got := limiter.bytes.Load(); got != emptyBytes {
		t.Fatalf("shrunk replacement bytes = %d, want %d", got, emptyBytes)
	}
}

func TestHistogramStoreChargeIsReportedInExporterStatus(t *testing.T) {
	mgr, err := NewManager(limitedManagerConfig(&PrometheusExporterConfig{
		ListenAddress:          "127.0.0.1:0",
		MaxStoredSeries:        10,
		MaxEstimatedStoreBytes: 1 << 20,
	}))
	if err != nil {
		t.Fatal(err)
	}
	manager := mgr.(*managerImpl)
	t.Cleanup(manager.Stop)
	collector := NewHistogramCollector("histogram", nil)
	if err := manager.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryRegisterHistogram("latency_seconds", []float64{1, 2}); err != nil {
		t.Fatal(err)
	}
	wantBytes := testHistogramReservationBytes(t, manager.limiter, "latency_seconds", 2)
	status := make(map[string]interface{})
	manager.addExporterStatus(status)
	if got := status["estimated_store_bytes"]; got != wantBytes {
		t.Fatalf("status estimated_store_bytes = %v, want %d", got, wantBytes)
	}
}

func TestSeriesLimiterReleaseUsesReservationOwner(t *testing.T) {
	owner := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
	other := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
	reservation, err := owner.reserve("requests_total", nil)
	if err != nil {
		t.Fatal(err)
	}

	other.release(&reservation)
	assertLimiterEmpty(t, owner)
	assertLimiterEmpty(t, other)
}

func TestSeriesLimiterCommonLabelsCountAgainstPerSeriesLimits(t *testing.T) {
	common := []validatedLabel{
		{Name: "instance", Value: "node-a"},
		{Name: "region", Value: "west"},
	}

	t.Run("count", func(t *testing.T) {
		exact := newTestSeriesLimiter(10, 1<<20, 3, 1<<10, common)
		reservation, err := exact.reserve("requests_total", []string{"route", "/v1"})
		if err != nil {
			t.Fatalf("exact label-count limit rejected: %v", err)
		}
		exact.release(&reservation)
		assertLimiterEmpty(t, exact)

		over := newTestSeriesLimiter(10, 1<<20, 2, 1<<10, common)
		_, err = over.reserve("requests_total", []string{"route", "/v1"})
		if !errors.Is(err, ErrSeriesLimit) {
			t.Fatalf("reserve error = %v, want ErrSeriesLimit", err)
		}
		assertLimiterEmpty(t, over)
	})

	t.Run("bytes", func(t *testing.T) {
		commonBytes := len("instance") + len("node-a") + len("region") + len("west")
		exact := newTestSeriesLimiter(10, 1<<20, 10, commonBytes, common)
		reservation, err := exact.reserve("requests_total", nil)
		if err != nil {
			t.Fatalf("exact label-byte limit rejected: %v", err)
		}
		exact.release(&reservation)
		assertLimiterEmpty(t, exact)

		over := newTestSeriesLimiter(10, 1<<20, 10, commonBytes-1, common)
		_, err = over.reserve("requests_total", nil)
		if !errors.Is(err, ErrSeriesLimit) {
			t.Fatalf("reserve error = %v, want ErrSeriesLimit", err)
		}
		assertLimiterEmpty(t, over)
	})
}

func TestSeriesLimiterExactAndOneOverStoreLimits(t *testing.T) {
	t.Run("series", func(t *testing.T) {
		limiter := newTestSeriesLimiter(2, 1<<20, 10, 1<<10, nil)
		first, err := limiter.reserve("first_total", nil)
		if err != nil {
			t.Fatal(err)
		}
		second, err := limiter.reserve("second_total", nil)
		if err != nil {
			t.Fatalf("exact stored-series limit rejected: %v", err)
		}
		if _, err := limiter.reserve("third_total", nil); !errors.Is(err, ErrSeriesLimit) {
			t.Fatalf("one-over stored-series error = %v, want ErrSeriesLimit", err)
		}
		if got := limiter.series.Load(); got != 2 {
			t.Fatalf("series after one-over rejection = %d, want 2", got)
		}
		limiter.release(&first)
		limiter.release(&second)
		assertLimiterEmpty(t, limiter)
	})

	t.Run("bytes", func(t *testing.T) {
		probe := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
		charge, _, _ := probe.seriesCharge("requests_total", nil)
		exact := newTestSeriesLimiter(10, charge, 10, 1<<10, nil)
		reservation, err := exact.reserve("requests_total", nil)
		if err != nil {
			t.Fatalf("exact store-byte limit rejected: %v", err)
		}
		exact.release(&reservation)
		assertLimiterEmpty(t, exact)

		over := newTestSeriesLimiter(10, charge-1, 10, 1<<10, nil)
		if _, err := over.reserve("requests_total", nil); !errors.Is(err, ErrSeriesLimit) {
			t.Fatalf("one-over store-byte error = %v, want ErrSeriesLimit", err)
		}
		assertLimiterEmpty(t, over)
	})
}

func TestSeriesLimiterHardLimitCleansBeforeRejectingAndRetries(t *testing.T) {
	limiter := newTestSeriesLimiter(1, 1<<20, 10, 1<<10, nil)
	var first seriesReservation
	var cleanupCalls atomic.Int64
	limiter.cleanup = func() {
		cleanupCalls.Add(1)
		limiter.release(&first)
	}

	var err error
	first, err = limiter.reserve("first_total", nil)
	if err != nil {
		t.Fatal(err)
	}
	callsBeforeHardLimit := cleanupCalls.Load()

	second, err := limiter.reserve("second_total", nil)
	if err != nil {
		t.Fatalf("reserve after cleanup returned error: %v", err)
	}
	if got := cleanupCalls.Load(); got != callsBeforeHardLimit+1 {
		t.Fatalf("hard-limit cleanup calls = %d, want %d", got, callsBeforeHardLimit+1)
	}
	if first.active {
		t.Fatal("cleanup did not release first reservation")
	}
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series = %d, want 1", got)
	}
	limiter.release(&second)

	limiter.cleanup = func() { cleanupCalls.Add(1) }
	occupied, err := limiter.reserve("occupied_total", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = limiter.reserve("rejected_total", nil)
	if !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("reserve error = %v, want ErrSeriesLimit", err)
	}
	limiter.release(&occupied)
}

func TestSeriesLimiterPressureCleanupIsThrottled(t *testing.T) {
	now := time.Unix(1_000, 0)
	limiter := newTestSeriesLimiter(10, 1<<60, 10, 1<<10, nil)
	limiter.now = func() time.Time { return now }
	var cleanupCalls atomic.Int64
	limiter.cleanup = func() { cleanupCalls.Add(1) }

	reservations := make([]seriesReservation, 0, 10)
	for i := 0; i < 8; i++ {
		reservation, err := limiter.reserve("pressure_total", []string{"slot", string(rune('a' + i))})
		if err != nil {
			t.Fatal(err)
		}
		reservations = append(reservations, reservation)
	}
	if got := cleanupCalls.Load(); got != 1 {
		t.Fatalf("cleanup calls at 80%% = %d, want 1", got)
	}

	reservation, err := limiter.reserve("pressure_total", []string{"slot", "i"})
	if err != nil {
		t.Fatal(err)
	}
	reservations = append(reservations, reservation)
	if got := cleanupCalls.Load(); got != 1 {
		t.Fatalf("cleanup calls inside throttle window = %d, want 1", got)
	}

	now = now.Add(time.Minute)
	reservation, err = limiter.reserve("pressure_total", []string{"slot", "j"})
	if err != nil {
		t.Fatal(err)
	}
	reservations = append(reservations, reservation)
	if got := cleanupCalls.Load(); got != 2 {
		t.Fatalf("cleanup calls after throttle window = %d, want 2", got)
	}

	for i := range reservations {
		limiter.release(&reservations[i])
	}
}

func TestManagerLimiterAdmissionCleanupDoesNotInvokeLoggerWhileAdmissionLocked(t *testing.T) {
	core, _ := observer.New(zap.InfoLevel)
	hookEntered := make(chan struct{}, 1)
	var collector *LabeledCounterCollector
	logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message != "cleaned up metrics" {
			return nil
		}
		hookEntered <- struct{}{}
		return collector.tryInc("logger_reentry_total", "source", "hook")
	}))

	mgr, err := NewManager(limitedManagerConfig(&PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		MaxStoredSeries: 2,
	}))
	if err != nil {
		t.Fatal(err)
	}
	collector = NewLabeledCounterCollector("reentrant", logger)
	collector.SetTTL(time.Minute)
	mgr.RegisterCollector(collector)
	if err := collector.tryInc("requests_total", "route", "/expired"); err != nil {
		t.Fatal(err)
	}
	setLabeledLastUpdated(t, collector, "requests_total", []string{"route", "/expired"}, time.Unix(1, 0))

	result := make(chan error, 1)
	go func() {
		result <- collector.tryInc("requests_total", "route", "/new")
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("admission returned error: %v", err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("admission deadlocked in cleanup logger reentry")
	}
	select {
	case <-hookEntered:
		t.Fatal("admission cleanup invoked the collector logger")
	default:
	}
}

func TestManagerLimiterAdmissionCleanupDoesNotInvokeCustomForceCleanup(t *testing.T) {
	mgr, err := NewManager(limitedManagerConfig(&PrometheusExporterConfig{
		ListenAddress: "127.0.0.1:0",
	}))
	if err != nil {
		t.Fatal(err)
	}
	collector := &forceCleanupOnlyCollector{}
	mgr.RegisterCollector(collector)
	mgr.(*managerImpl).limiter.runCleanup()
	if got := collector.calls.Load(); got != 0 {
		t.Fatalf("custom ForceCleanup calls = %d, want 0", got)
	}
}

func TestCounterExistingSeriesContinuesAtLimit(t *testing.T) {
	limiter := newTestSeriesLimiter(1, 1<<20, 10, 1<<10, nil)
	collector := NewCounterCollector("counter", nil)
	collector.setSeriesLimiter(limiter)

	if err := collector.tryAdd("accepted_total", 1); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryAdd("rejected_total", 1); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("new series error = %v, want ErrSeriesLimit", err)
	}
	if err := collector.tryAdd("accepted_total", 2); err != nil {
		t.Fatalf("existing update returned error: %v", err)
	}
	if got := collector.Get("accepted_total"); got != 3 {
		t.Fatalf("existing value = %d, want 3", got)
	}
}

func TestLabeledCounterLimitDeleteReleasesReservation(t *testing.T) {
	limiter := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
	collector := NewLabeledCounterCollector("labeled", nil)
	collector.setSeriesLimiter(limiter)

	if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series before delete = %d, want 1", got)
	}
	collector.Delete("requests_total", "route", "/v1")
	assertLimiterEmpty(t, limiter)
}

func TestLabeledCounterCleanupReleasesTTLAndLRUReservations(t *testing.T) {
	t.Run("ttl", func(t *testing.T) {
		limiter := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
		collector := NewLabeledCounterCollector("labeled", nil)
		collector.setSeriesLimiter(limiter)
		collector.SetTTL(time.Minute)
		if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
			t.Fatal(err)
		}
		setLabeledLastUpdated(t, collector, "requests_total", []string{"route", "/v1"}, time.Unix(1, 0))
		collector.ForceCleanup()
		assertLimiterEmpty(t, limiter)
	})

	t.Run("lru", func(t *testing.T) {
		limiter := newTestSeriesLimiter(10, 1<<20, 10, 1<<10, nil)
		collector := NewLabeledCounterCollector("labeled", nil)
		collector.setSeriesLimiter(limiter)
		collector.SetTTL(0)
		collector.SetMaxSeries(1)
		if err := collector.tryInc("requests_total", "route", "/old"); err != nil {
			t.Fatal(err)
		}
		if err := collector.tryInc("requests_total", "route", "/new"); err != nil {
			t.Fatal(err)
		}
		setLabeledLastUpdated(t, collector, "requests_total", []string{"route", "/old"}, time.Unix(1, 0))
		setLabeledLastUpdated(t, collector, "requests_total", []string{"route", "/new"}, time.Unix(2, 0))
		collector.ForceCleanup()
		if got := limiter.series.Load(); got != 1 {
			t.Fatalf("series after LRU cleanup = %d, want 1", got)
		}
		if got := len(collector.Collect()); got != 1 {
			t.Fatalf("stored series after LRU cleanup = %d, want 1", got)
		}
	})
}

func TestLabeledCounterCleanupLoggerCanReenter(t *testing.T) {
	core, _ := observer.New(zap.InfoLevel)
	var collector *LabeledCounterCollector
	logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message == "cleaned up metrics" {
			return collector.tryInc("logger_reentry_total", "source", "hook")
		}
		return nil
	}))
	collector = NewLabeledCounterCollector("reentrant", logger)
	collector.SetTTL(time.Minute)
	if err := collector.tryInc("requests_total", "route", "/expired"); err != nil {
		t.Fatal(err)
	}
	setLabeledLastUpdated(t, collector, "requests_total", []string{"route", "/expired"}, time.Unix(1, 0))

	done := make(chan struct{})
	go func() {
		collector.ForceCleanup()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("ForceCleanup deadlocked in logger reentry")
	}
	if got := collector.Get("logger_reentry_total", "source", "hook"); got != 1 {
		t.Fatalf("logger reentry value = %d, want 1", got)
	}
}

func TestCounterLimitConcurrentFirstInsertionReservesOnce(t *testing.T) {
	limiter := newTestSeriesLimiter(100, 1<<20, 10, 1<<10, nil)
	collector := NewCounterCollector("counter", nil)
	collector.setSeriesLimiter(limiter)
	runConcurrent(t, func() error { return collector.tryAdd("requests_total", 1) })
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series = %d, want 1", got)
	}
}

func TestLabeledCounterLimitConcurrentFirstInsertionReservesOnce(t *testing.T) {
	limiter := newTestSeriesLimiter(100, 1<<20, 10, 1<<10, nil)
	collector := NewLabeledCounterCollector("labeled", nil)
	collector.setSeriesLimiter(limiter)
	runConcurrent(t, func() error { return collector.tryInc("requests_total", "route", "/v1") })
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series = %d, want 1", got)
	}
}

func TestHistogramReservationConcurrentFirstInsertionReservesOnce(t *testing.T) {
	limiter := newTestSeriesLimiter(100, 1<<20, 10, 1<<10, nil)
	collector := NewHistogramCollector("histogram", nil)
	collector.setSeriesLimiter(limiter)
	runConcurrent(t, func() error { return collector.tryObserve("latency_seconds", 1) })
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series = %d, want 1", got)
	}
}

func TestHistogramReservationReplacementReusesReservation(t *testing.T) {
	limiter := newTestSeriesLimiter(1, 1<<20, 10, 1<<10, nil)
	collector := NewHistogramCollector("histogram", nil)
	collector.setSeriesLimiter(limiter)

	if err := collector.tryRegisterHistogram("latency_seconds", []float64{1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryObserve("latency_seconds", 1); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryRegisterHistogram("latency_seconds", []float64{5, 10}); err != nil {
		t.Fatalf("replacement returned error at capacity: %v", err)
	}
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series after replacement = %d, want 1", got)
	}
	collector.mutex.RLock()
	hist := collector.histograms["latency_seconds"]
	collector.mutex.RUnlock()
	metric, err := writePrometheusHistogram("latency_seconds", hist)
	if err != nil {
		t.Fatal(err)
	}
	if got := metric.GetSampleCount(); got != 0 {
		t.Fatalf("replacement count = %d, want reset to 0", got)
	}
	if got := histogramBounds(metric); !reflect.DeepEqual(got, []float64{5, 10}) {
		t.Fatalf("replacement buckets = %v, want [5 10]", got)
	}
	if err := collector.tryRegisterHistogram("other_seconds", []float64{1}); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("new histogram error = %v, want ErrSeriesLimit", err)
	}
}

func TestManagerLimiterDisabledPreservesPushOnlyStorage(t *testing.T) {
	mgr, err := NewManager(Config{
		Namespace:   "unit",
		Subsystem:   "test",
		ServiceName: "svc",
		InstanceIP:  "127.0.0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	impl := mgr.(*managerImpl)
	if impl.limiter != nil {
		t.Fatalf("limiter = %+v, want nil", impl.limiter)
	}
	collector := NewCounterCollector("counter", nil)
	mgr.RegisterCollector(collector)
	if collector.limiter != nil {
		t.Fatalf("collector limiter = %+v, want nil", collector.limiter)
	}
	for i := 0; i < 3; i++ {
		if err := collector.tryAdd(string(rune('a'+i))+"_total", 1); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(collector.Collect()); got != 3 {
		t.Fatalf("stored push-only series = %d, want 3", got)
	}
}

func TestManagerLimiterUsesNormalizedConfiguration(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		mgr, err := NewManager(limitedManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"}))
		if err != nil {
			t.Fatal(err)
		}
		limiter := mgr.(*managerImpl).limiter
		if limiter == nil {
			t.Fatal("limiter is nil")
		}
		if limiter.maxSeries != 1_000_000 || limiter.maxBytes != 256<<20 ||
			limiter.maxLabels != 32 || limiter.maxLabelBytes != 16<<10 {
			t.Fatalf("unexpected normalized limiter: %+v", limiter)
		}
	})

	t.Run("explicit and immutable labels", func(t *testing.T) {
		cfg := limitedManagerConfig(&PrometheusExporterConfig{
			ListenAddress:          "127.0.0.1:0",
			MaxStoredSeries:        17,
			MaxEstimatedStoreBytes: 4096,
			MaxLabelsPerSeries:     7,
			MaxLabelBytesPerSeries: 512,
		})
		cfg.CustomLabels = map[string]string{"region": "west"}
		mgr, err := NewManager(cfg)
		if err != nil {
			t.Fatal(err)
		}
		impl := mgr.(*managerImpl)
		limiter := impl.limiter
		if limiter.namespace != cfg.Namespace || limiter.subsystem != cfg.Subsystem ||
			limiter.maxSeries != 17 || limiter.maxBytes != 4096 ||
			limiter.maxLabels != 7 || limiter.maxLabelBytes != 512 {
			t.Fatalf("unexpected explicit limiter: %+v", limiter)
		}
		if !reflect.DeepEqual(limiter.commonLabels, []validatedLabel(impl.commonLabels)) {
			t.Fatalf("limiter labels = %#v, manager labels = %#v", limiter.commonLabels, impl.commonLabels)
		}
		cfg.CustomLabels["region"] = "east"
		for _, label := range limiter.commonLabels {
			if label.Name == "region" && label.Value != "west" {
				t.Fatalf("limiter common labels changed after caller mutation: %#v", limiter.commonLabels)
			}
		}
	})
}

func TestManagerLimiterAttachesToBuiltinsApplicationAndRegisteredCollectors(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	cfg := limitedManagerConfig(&PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		MaxStoredSeries: 100,
	})
	if err := Init(cfg); err != nil {
		t.Fatal(err)
	}
	limiter := getGlobalManager().(*managerImpl).limiter
	if getGlobalCounters().limiter != limiter || getGlobalHistograms().limiter != limiter ||
		getGlobalLabeledCounters().limiter != limiter {
		t.Fatal("Init built-in collectors did not receive the manager limiter")
	}
	application := NewApplicationCollector("application", nil)
	if application.limiter != limiter {
		t.Fatal("application collector did not receive the manager limiter")
	}
	sdkCounter := NewCounterCollector("sdk", nil)
	if err := sdkCounter.tryAdd("before_registration_total", 1); err != nil {
		t.Fatal(err)
	}
	if err := RegisterCollector(sdkCounter); err != nil {
		t.Fatal(err)
	}
	if sdkCounter.limiter != limiter {
		t.Fatal("registered SDK collector did not receive the manager limiter")
	}
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("accounted registered SDK series = %d, want 1", got)
	}
}

func TestManagerRegistrationPreflightRejectsPrefilledCollectorsTransactionally(t *testing.T) {
	tests := []struct {
		name      string
		collector func(t *testing.T) Collector
	}{
		{name: "counter", collector: func(t *testing.T) Collector {
			collector := NewCounterCollector("counter", nil)
			if err := collector.tryAdd("counter_one_total", 1); err != nil {
				t.Fatal(err)
			}
			if err := collector.tryAdd("counter_two_total", 2); err != nil {
				t.Fatal(err)
			}
			return collector
		}},
		{name: "labeled", collector: func(t *testing.T) Collector {
			collector := NewLabeledCounterCollector("labeled", nil)
			collector.SetTTL(0)
			if err := collector.tryInc("requests_total", "route", "/one"); err != nil {
				t.Fatal(err)
			}
			if err := collector.tryInc("requests_total", "route", "/two"); err != nil {
				t.Fatal(err)
			}
			return collector
		}},
		{name: "histogram", collector: func(t *testing.T) Collector {
			collector := NewHistogramCollector("histogram", nil)
			if err := collector.tryRegisterHistogram("latency_one_seconds", []float64{1}); err != nil {
				t.Fatal(err)
			}
			if err := collector.tryRegisterHistogram("latency_two_seconds", []float64{1}); err != nil {
				t.Fatal(err)
			}
			return collector
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mgr, err := NewManager(limitedManagerConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", MaxStoredSeries: 1}))
			if err != nil {
				t.Fatal(err)
			}
			manager := mgr.(*managerImpl)
			t.Cleanup(manager.Stop)
			collector := test.collector(t)

			if err := manager.RegisterCollectorChecked(collector); !errors.Is(err, ErrSeriesLimit) {
				t.Fatalf("checked registration error = %v, want ErrSeriesLimit", err)
			}
			assertRejectedCollectorRegistrationUnchanged(t, manager, collector)

			manager.RegisterCollector(collector)
			if got := manager.internal.collectorRegistrationErrors.Load(); got != 1 {
				t.Fatalf("void registration errors = %d, want 1", got)
			}
			assertRejectedCollectorRegistrationUnchanged(t, manager, collector)
		})
	}
}

func TestManagerRegistrationPreflightRejectsExistingLabeledSchemaAndLimits(t *testing.T) {
	tests := []struct {
		name   string
		config func(*Config, *PrometheusExporterConfig)
		labels []string
		want   error
	}{
		{name: "store bytes", config: func(_ *Config, exporter *PrometheusExporterConfig) { exporter.MaxEstimatedStoreBytes = 1 }, labels: []string{"route", "/v1"}, want: ErrSeriesLimit},
		{name: "label count", config: func(_ *Config, exporter *PrometheusExporterConfig) { exporter.MaxLabelsPerSeries = 4 }, labels: []string{"route", "/v1", "status", "200"}, want: ErrSeriesLimit},
		{name: "label bytes", config: func(_ *Config, exporter *PrometheusExporterConfig) { exporter.MaxLabelBytesPerSeries = 1 }, labels: []string{"route", "/v1"}, want: ErrSeriesLimit},
		{name: "manager custom label", config: func(config *Config, _ *PrometheusExporterConfig) {
			config.CustomLabels = map[string]string{"route": "manager"}
		}, labels: []string{"route", "/v1"}, want: ErrLabelConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			exporter := &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", MaxStoredSeries: 100}
			config := limitedManagerConfig(exporter)
			test.config(&config, exporter)
			mgr, err := NewManager(config)
			if err != nil {
				t.Fatal(err)
			}
			manager := mgr.(*managerImpl)
			t.Cleanup(manager.Stop)
			collector := NewLabeledCounterCollector("labeled", nil)
			collector.SetTTL(0)
			if err := collector.tryInc("requests_total", test.labels...); err != nil {
				t.Fatal(err)
			}

			if err := manager.RegisterCollectorChecked(collector); !errors.Is(err, test.want) {
				t.Fatalf("registration error = %v, want %v", err, test.want)
			}
			assertRejectedCollectorRegistrationUnchanged(t, manager, collector)
		})
	}
}

func TestPushManagerRegistrationsUnionAndReleaseLabelSchemas(t *testing.T) {
	newPush := func(t *testing.T, labels map[string]string) *managerImpl {
		t.Helper()
		config := limitedManagerConfig(nil)
		config.CustomLabels = labels
		manager, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		return manager.(*managerImpl)
	}
	first := newPush(t, map[string]string{"first_manager": "one"})
	second := newPush(t, map[string]string{"second_manager": "two"})
	collector := NewLabeledCounterCollector("shared", nil)
	collector.SetTTL(0)
	if err := first.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	if err := second.RegisterCollectorChecked(collector); err != nil {
		t.Fatal(err)
	}
	if err := collector.tryInc("first_conflict_total", "first_manager", "business"); !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("first manager label error = %v, want ErrLabelConflict", err)
	}
	if err := collector.tryInc("second_conflict_total", "second_manager", "business"); !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("second manager label error = %v, want ErrLabelConflict", err)
	}

	first.Stop()
	if err := collector.tryInc("first_released_total", "first_manager", "business"); err != nil {
		t.Fatalf("released first manager label rejected: %v", err)
	}
	if err := collector.tryInc("second_still_owned_total", "second_manager", "business"); !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("remaining second manager label error = %v, want ErrLabelConflict", err)
	}

	second.Stop()
	if err := collector.tryInc("second_released_total", "second_manager", "business"); err != nil {
		t.Fatalf("released second manager label rejected: %v", err)
	}
}

func TestPushManagerRegistrationPreflightRejectsExistingLabelSchema(t *testing.T) {
	config := limitedManagerConfig(nil)
	config.CustomLabels = map[string]string{"route": "manager"}
	mgr, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	manager := mgr.(*managerImpl)
	t.Cleanup(manager.Stop)
	collector := NewLabeledCounterCollector("labeled", nil)
	collector.SetTTL(0)
	if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}

	if err := manager.RegisterCollectorChecked(collector); !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("registration error = %v, want ErrLabelConflict", err)
	}
	assertRejectedCollectorRegistrationUnchanged(t, manager, collector)
}

func TestPushManagerRegistrationReleaseDropsTokenAndLabelSchemaReferences(t *testing.T) {
	collector := NewLabeledCounterCollector("shared", nil)
	collector.SetTTL(0)
	token := func() weak.Pointer[collectorRegistrationToken] {
		config := limitedManagerConfig(nil)
		config.CustomLabels = map[string]string{"manager_schema": "owned"}
		mgr, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		manager := mgr.(*managerImpl)
		if err := manager.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
		tracked := weak.Make(manager.registrationToken)
		manager.Stop()
		return tracked
	}()

	collector.admissionMu.Lock()
	if collectorHasRegistrations(&collector.registrations) || collector.registrations.labelRefs != nil {
		collector.admissionMu.Unlock()
		t.Fatal("stopped manager registration schema remains attached")
	}
	collector.admissionMu.Unlock()
	if err := collector.tryInc("released_total", "manager_schema", "business"); err != nil {
		t.Fatalf("released manager label rejected: %v", err)
	}
	for i := 0; i < 10 && token.Value() != nil; i++ {
		runtime.GC()
		runtime.Gosched()
	}
	if token.Value() != nil {
		t.Fatal("collector retained stopped manager registration token")
	}
	runtime.KeepAlive(collector)
}

func TestGlobalLabeledCollectorReleasesManagerCustomLabelOnShutdown(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	config := limitedManagerConfig(nil)
	config.CustomLabels = map[string]string{"region": "manager"}
	if err := Init(config); err != nil {
		t.Fatal(err)
	}
	collector := getGlobalLabeledCounters()
	if collector == nil {
		t.Fatal("global labeled collector is nil")
	}
	collector.SetTTL(0)
	if err := collector.tryInc("active_conflict_total", "region", "business"); !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("active manager label error = %v, want ErrLabelConflict", err)
	}

	Shutdown()
	assertLabeledCollectorRegistrationReleased(t, collector)
	if err := collector.tryInc("released_total", "region", "business"); err != nil {
		t.Fatalf("released manager label rejected: %v", err)
	}

	mgr, err := NewManager(limitedManagerConfig(nil))
	if err != nil {
		t.Fatal(err)
	}
	manager := mgr.(*managerImpl)
	t.Cleanup(manager.Stop)
	if err := manager.RegisterCollectorChecked(collector); err != nil {
		t.Fatalf("reattach to no-region manager: %v", err)
	}
	if err := collector.tryInc("reattached_total", "region", "business"); err != nil {
		t.Fatalf("region label rejected after no-region reattach: %v", err)
	}
}

func TestApplicationCollectorReleasesManagerCustomLabelOnStop(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	config := limitedManagerConfig(nil)
	config.CustomLabels = map[string]string{"region": "manager"}
	if err := Init(config); err != nil {
		t.Fatal(err)
	}
	application := NewApplicationCollector("application", nil)
	application.SetTTL(0)
	if err := application.tryInc("active_conflict_total", "region", "business"); !errors.Is(err, ErrLabelConflict) {
		t.Fatalf("active manager label error = %v, want ErrLabelConflict", err)
	}

	getGlobalManager().Stop()
	assertLabeledCollectorRegistrationReleased(t, application)
	if err := application.tryInc("released_total", "region", "business"); err != nil {
		t.Fatalf("released manager label rejected: %v", err)
	}
	Shutdown()

	mgr, err := NewManager(limitedManagerConfig(nil))
	if err != nil {
		t.Fatal(err)
	}
	manager := mgr.(*managerImpl)
	t.Cleanup(manager.Stop)
	if err := manager.RegisterCollectorChecked(application); err != nil {
		t.Fatalf("reattach to no-region manager: %v", err)
	}
	if err := application.tryInc("reattached_total", "region", "business"); err != nil {
		t.Fatalf("region label rejected after no-region reattach: %v", err)
	}
}

func TestActiveManagerLabelsApplyToMissingLabeledOperationsUntilDetach(t *testing.T) {
	t.Run("global tryDec", func(t *testing.T) {
		Shutdown()
		t.Cleanup(Shutdown)
		config := limitedManagerConfig(nil)
		config.CustomLabels = map[string]string{"region": "manager"}
		if err := Init(config); err != nil {
			t.Fatal(err)
		}
		collector := getGlobalLabeledCounters()
		if err := collector.tryDec("missing_total", "region", "business"); !errors.Is(err, ErrLabelConflict) {
			t.Fatalf("active tryDec error = %v, want ErrLabelConflict", err)
		}
		Shutdown()
		if err := collector.tryDec("missing_total", "region", "business"); !errors.Is(err, ErrNonMonotonicCounter) {
			t.Fatalf("detached tryDec error = %v, want ErrNonMonotonicCounter", err)
		}
	})

	t.Run("application dec", func(t *testing.T) {
		Shutdown()
		t.Cleanup(Shutdown)
		config := limitedManagerConfig(nil)
		config.CustomLabels = map[string]string{"region": "manager"}
		if err := Init(config); err != nil {
			t.Fatal(err)
		}
		collector := NewApplicationCollector("application", nil)
		if err := collector.dec("missing_total", []string{"region", "business"}); !errors.Is(err, ErrLabelConflict) {
			t.Fatalf("active dec error = %v, want ErrLabelConflict", err)
		}
		getGlobalManager().Stop()
		if err := collector.dec("missing_total", []string{"region", "business"}); err != nil {
			t.Fatalf("detached dec error = %v, want nil", err)
		}
		Shutdown()
	})

	t.Run("registered tryDelete", func(t *testing.T) {
		config := limitedManagerConfig(nil)
		config.CustomLabels = map[string]string{"region": "manager"}
		mgr, err := NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
		manager := mgr.(*managerImpl)
		collector := NewLabeledCounterCollector("registered", nil)
		if err := manager.RegisterCollectorChecked(collector); err != nil {
			t.Fatal(err)
		}
		if err := collector.tryDelete("missing_total", []string{"region", "business"}); !errors.Is(err, ErrLabelConflict) {
			t.Fatalf("active tryDelete error = %v, want ErrLabelConflict", err)
		}
		manager.Stop()
		if err := collector.tryDelete("missing_total", []string{"region", "business"}); err != nil {
			t.Fatalf("detached tryDelete error = %v, want nil", err)
		}
	})
}

func TestManagerLimiterRejectsLabeledCollectorReattachmentAndPreservesOwner(t *testing.T) {
	managerOne := newTestLimitedManager(t, nil)
	managerTwo := newTestLimitedManager(t, nil)
	first := managerOne.limiter
	second := managerTwo.limiter
	collector := NewLabeledCounterCollector("shared", nil)
	if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}
	if err := managerOne.registerCollector(collector); err != nil {
		t.Fatal(err)
	}

	if err := managerTwo.registerCollector(collector); !errors.Is(err, ErrCollectorLimiterConflict) {
		t.Fatalf("reattachment error = %v, want ErrCollectorLimiterConflict", err)
	}
	if got := len(managerTwo.collectors); got != 0 {
		t.Fatalf("manager two collectors = %d, want 0", got)
	}
	if got := first.series.Load(); got != 1 {
		t.Fatalf("first limiter series = %d, want 1", got)
	}
	assertLimiterEmpty(t, second)
	managerTwo.Stop()
	if collector.limiter != first {
		t.Fatal("stopping rejected manager detached the owning limiter")
	}
	if got := first.series.Load(); got != 1 {
		t.Fatalf("first limiter series after rejected manager Stop = %d, want 1", got)
	}
	assertLimiterEmpty(t, second)

	collector.Delete("requests_total", "route", "/v1")
	assertLimiterEmpty(t, first)
	assertLimiterEmpty(t, second)
}

func TestManagerLimiterRejectsMixedLimitedAndPushRegistration(t *testing.T) {
	t.Run("limited to push", func(t *testing.T) {
		limited := newTestLimitedManager(t, nil)
		push := newTestPushManager(t, nil)
		collector := NewLabeledCounterCollector("shared", nil)
		if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
			t.Fatal(err)
		}
		if err := limited.registerCollector(collector); err != nil {
			t.Fatal(err)
		}

		if err := push.registerCollector(collector); !errors.Is(err, ErrCollectorLimiterConflict) {
			t.Fatalf("mixed registration error = %v, want ErrCollectorLimiterConflict", err)
		}
		if got := len(push.collectors); got != 0 {
			t.Fatalf("push manager collectors = %d, want 0", got)
		}
		if collector.limiter != limited.limiter {
			t.Fatal("rejected push registration changed the collector limiter")
		}
		if got := limited.limiter.series.Load(); got != 1 {
			t.Fatalf("limited manager series = %d, want 1", got)
		}
		collector.Delete("requests_total", "route", "/v1")
		assertLimiterEmpty(t, limited.limiter)
	})

	t.Run("push to limited", func(t *testing.T) {
		push := newTestPushManager(t, nil)
		limited := newTestLimitedManager(t, nil)
		collector := NewLabeledCounterCollector("shared", nil)
		if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
			t.Fatal(err)
		}
		if err := push.registerCollector(collector); err != nil {
			t.Fatal(err)
		}

		if err := limited.registerCollector(collector); !errors.Is(err, ErrCollectorLimiterConflict) {
			t.Fatalf("mixed registration error = %v, want ErrCollectorLimiterConflict", err)
		}
		if got := len(limited.collectors); got != 0 {
			t.Fatalf("limited manager collectors = %d, want 0", got)
		}
		if collector.limiter != nil {
			t.Fatal("rejected limited registration constrained the push collector")
		}
		assertLimiterEmpty(t, limited.limiter)
		if err := collector.tryInc("requests_total", "route", "/v2"); err != nil {
			t.Fatalf("push-only collector update after rejection: %v", err)
		}
		if got := len(collector.Collect()); got != 2 {
			t.Fatalf("push-only series = %d, want 2", got)
		}
	})
}

func TestManagerLimiterSameManagerRegistrationIsIdempotent(t *testing.T) {
	tests := []struct {
		name    string
		manager func(t *testing.T) *managerImpl
	}{
		{name: "limited", manager: func(t *testing.T) *managerImpl { return newTestLimitedManager(t, nil) }},
		{name: "push", manager: func(t *testing.T) *managerImpl { return newTestPushManager(t, nil) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := test.manager(t)
			collector := NewLabeledCounterCollector("shared", nil)
			if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
				t.Fatal(err)
			}
			if err := manager.registerCollector(collector); err != nil {
				t.Fatal(err)
			}
			if err := manager.registerCollector(collector); err != nil {
				t.Fatal(err)
			}
			if got := len(manager.collectors); got != 1 {
				t.Fatalf("registered collectors = %d, want 1", got)
			}
			if manager.limiter != nil {
				if got := manager.limiter.series.Load(); got != 1 {
					t.Fatalf("accounted series = %d, want 1", got)
				}
			}
		})
	}
}

func TestManagerLimiterAllowsSharingBetweenPushManagers(t *testing.T) {
	first := newTestPushManager(t, nil)
	second := newTestPushManager(t, nil)
	collector := NewLabeledCounterCollector("shared", nil)
	if err := first.registerCollector(collector); err != nil {
		t.Fatal(err)
	}
	if err := second.registerCollector(collector); err != nil {
		t.Fatalf("second push registration returned error: %v", err)
	}
	if len(first.collectors) != 1 || len(second.collectors) != 1 {
		t.Fatalf("push collector counts = %d, %d; want 1, 1", len(first.collectors), len(second.collectors))
	}
	if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}
	if collector.limiter != nil {
		t.Fatal("push sharing attached a limiter")
	}

	first.Stop()
	limited := newTestLimitedManager(t, nil)
	if err := limited.registerCollector(collector); !errors.Is(err, ErrCollectorLimiterConflict) {
		t.Fatalf("limited registration with one push owner error = %v, want ErrCollectorLimiterConflict", err)
	}
	second.Stop()
	if err := limited.registerCollector(collector); err != nil {
		t.Fatalf("limited registration after push detach returned error: %v", err)
	}
	if got := limited.limiter.series.Load(); got != 1 {
		t.Fatalf("limited series after push detach = %d, want 1", got)
	}
	limited.Stop()
	assertLimiterEmpty(t, limited.limiter)
}

func TestManagerLimiterStopDetachesCollectorForReuse(t *testing.T) {
	first := newTestLimitedManager(t, nil)
	collector := NewLabeledCounterCollector("shared", nil)
	if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}
	if err := first.registerCollector(collector); err != nil {
		t.Fatal(err)
	}
	oldLimiter := first.limiter

	first.Stop()
	first.Stop()
	assertLimiterEmpty(t, oldLimiter)
	if collector.limiter != nil {
		t.Fatal("stopped manager limiter remains attached")
	}
	if got := collector.Get("requests_total", "route", "/v1"); got != 1 {
		t.Fatalf("retained collector value = %d, want 1", got)
	}
	if err := collector.tryInc("requests_total", "route", "/v2"); err != nil {
		t.Fatalf("retained collector update after Stop: %v", err)
	}

	second := newTestLimitedManager(t, nil)
	if err := second.registerCollector(collector); err != nil {
		t.Fatalf("registration after detach returned error: %v", err)
	}
	if got := second.limiter.series.Load(); got != 2 {
		t.Fatalf("reattached series = %d, want 2", got)
	}
	assertLimiterEmpty(t, oldLimiter)
	collector.Delete("requests_total", "route", "/v1")
	collector.Delete("requests_total", "route", "/v2")
	assertLimiterEmpty(t, second.limiter)
}

func TestManagerLimiterStopDetachesAllSDKCollectorTypes(t *testing.T) {
	tests := []struct {
		name      string
		collector func(t *testing.T) Collector
	}{
		{name: "counter", collector: func(t *testing.T) Collector {
			collector := NewCounterCollector("counter", nil)
			if err := collector.tryAdd("requests_total", 1); err != nil {
				t.Fatal(err)
			}
			return collector
		}},
		{name: "histogram", collector: func(t *testing.T) Collector {
			collector := NewHistogramCollector("histogram", nil)
			if err := collector.tryRegisterHistogram("latency_seconds", []float64{1}); err != nil {
				t.Fatal(err)
			}
			return collector
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first := newTestLimitedManager(t, nil)
			collector := test.collector(t)
			if err := first.registerCollector(collector); err != nil {
				t.Fatal(err)
			}
			oldLimiter := first.limiter
			first.Stop()
			assertLimiterEmpty(t, oldLimiter)

			second := newTestLimitedManager(t, nil)
			if err := second.registerCollector(collector); err != nil {
				t.Fatalf("registration after Stop returned error: %v", err)
			}
			if got := second.limiter.series.Load(); got != 1 {
				t.Fatalf("reattached series = %d, want 1", got)
			}
			second.Stop()
			assertLimiterEmpty(t, second.limiter)
		})
	}
}

func TestManagerLimiterConcurrentRegisterStopAndMutation(t *testing.T) {
	for iteration := 0; iteration < 20; iteration++ {
		manager := newTestLimitedManager(t, nil)
		collector := NewLabeledCounterCollector("shared", nil)
		if err := collector.tryInc("requests_total", "route", "/existing"); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			_ = manager.registerCollector(collector)
		}()
		go func() {
			defer wg.Done()
			<-start
			manager.Stop()
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = collector.tryInc("requests_total", "route", "/new")
		}()
		close(start)
		wg.Wait()
		manager.Stop()
		assertLimiterEmpty(t, manager.limiter)
		if collector.limiter != nil {
			t.Fatal("collector retained stopped manager limiter")
		}
	}
}

func TestManagerLimiterVoidRegistrationDoesNotInvokeUnsafeErrorHandler(t *testing.T) {
	first := newTestLimitedManager(t, nil)
	second := newTestLimitedManager(t, func(error) { panic("unsafe error handler invoked") })
	core, _ := observer.New(zap.WarnLevel)
	second.config.Logger = zap.New(core, zap.Hooks(func(zapcore.Entry) error {
		panic("unsafe logger hook invoked")
	}))
	collector := NewLabeledCounterCollector("shared", nil)
	if err := first.registerCollector(collector); err != nil {
		t.Fatal(err)
	}

	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Fatalf("void registration propagated ErrorHandler panic: %v", recovered)
			}
		}()
		second.RegisterCollector(collector)
	}()
	if got := len(second.collectors); got != 0 {
		t.Fatalf("second manager collectors = %d, want 0", got)
	}
	if got := second.internal.collectorRegistrationErrors.Load(); got != 1 {
		t.Fatalf("collector registration errors = %d, want 1", got)
	}
}

func TestManagerLimiterRejectsCounterAndHistogramReattachment(t *testing.T) {
	tests := []struct {
		name      string
		collector func(t *testing.T) Collector
	}{
		{
			name: "counter",
			collector: func(t *testing.T) Collector {
				collector := NewCounterCollector("counter", nil)
				if err := collector.tryAdd("requests_total", 1); err != nil {
					t.Fatal(err)
				}
				return collector
			},
		},
		{
			name: "histogram",
			collector: func(t *testing.T) Collector {
				collector := NewHistogramCollector("histogram", nil)
				if err := collector.tryRegisterHistogram("latency_seconds", []float64{1}); err != nil {
					t.Fatal(err)
				}
				return collector
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			managerOne := newTestLimitedManager(t, nil)
			managerTwo := newTestLimitedManager(t, nil)
			collector := test.collector(t)
			if err := managerOne.registerCollector(collector); err != nil {
				t.Fatal(err)
			}
			if err := managerTwo.registerCollector(collector); !errors.Is(err, ErrCollectorLimiterConflict) {
				t.Fatalf("reattachment error = %v, want ErrCollectorLimiterConflict", err)
			}
			if got := managerOne.limiter.series.Load(); got != 1 {
				t.Fatalf("first limiter series = %d, want 1", got)
			}
			assertLimiterEmpty(t, managerTwo.limiter)
			if got := len(managerTwo.collectors); got != 0 {
				t.Fatalf("manager two collectors = %d, want 0", got)
			}
		})
	}
}

func TestManagerLimiterRegistrationReportsConflictThroughCheckedAndVoidAPIs(t *testing.T) {
	managerOne := newTestLimitedManager(t, nil)
	reported := make(chan error, 1)
	managerTwo := newTestLimitedManager(t, func(err error) { reported <- err })
	collector := NewLabeledCounterCollector("shared", nil)
	if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}
	if err := managerOne.registerCollector(collector); err != nil {
		t.Fatal(err)
	}

	Shutdown()
	globalMu.Lock()
	globalManager = managerTwo
	globalMu.Unlock()
	t.Cleanup(Shutdown)
	if err := RegisterCollector(collector); !errors.Is(err, ErrCollectorLimiterConflict) {
		t.Fatalf("global registration error = %v, want ErrCollectorLimiterConflict", err)
	}
	select {
	case err := <-reported:
		t.Fatalf("checked registration invoked ErrorHandler with %v", err)
	default:
	}

	managerTwo.RegisterCollector(collector)
	if got := managerTwo.internal.collectorRegistrationErrors.Load(); got != 1 {
		t.Fatalf("collector registration errors = %d, want 1", got)
	}
	select {
	case err := <-reported:
		t.Fatalf("void registration invoked ErrorHandler with %v", err)
	default:
	}
	if got := len(managerTwo.collectors); got != 0 {
		t.Fatalf("manager two collectors = %d, want 0", got)
	}
}

func TestManagerLimiterCheckedRegistrationIsAvailableThroughPublicManager(t *testing.T) {
	first := newTestLimitedManager(t, nil)
	collector := NewLabeledCounterCollector("shared", nil)
	if err := first.registerCollector(collector); err != nil {
		t.Fatal(err)
	}

	var public Manager = newTestLimitedManager(t, nil)
	registrar, ok := public.(CheckedCollectorRegistrar)
	if !ok {
		t.Fatal("Manager does not implement CheckedCollectorRegistrar")
	}
	own := NewLabeledCounterCollector("own", nil)
	if err := own.tryInc("own_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}
	if err := registrar.RegisterCollectorChecked(own); err != nil {
		t.Fatal(err)
	}
	if err := registrar.RegisterCollectorChecked(own); err != nil {
		t.Fatal(err)
	}
	if got := len(public.(*managerImpl).collectors); got != 1 {
		t.Fatalf("collectors after repeated checked registration = %d, want 1", got)
	}
	if got := public.(*managerImpl).limiter.series.Load(); got != 1 {
		t.Fatalf("series after repeated checked registration = %d, want 1", got)
	}
	if err := registrar.RegisterCollectorChecked(collector); !errors.Is(err, ErrCollectorLimiterConflict) {
		t.Fatalf("checked registration error = %v, want ErrCollectorLimiterConflict", err)
	}
	if got := len(public.(*managerImpl).collectors); got != 1 {
		t.Fatalf("second manager collectors = %d, want 1", got)
	}
}

func TestManagerLimiterConcurrentSameLimiterAttachmentIsIdempotent(t *testing.T) {
	limiter := newTestSeriesLimiter(100, 1<<20, 10, 1<<10, nil)
	collector := NewLabeledCounterCollector("shared", nil)
	if err := collector.tryInc("requests_total", "route", "/v1"); err != nil {
		t.Fatal(err)
	}
	runConcurrent(t, func() error { return collector.setSeriesLimiter(limiter) })
	if got := limiter.series.Load(); got != 1 {
		t.Fatalf("series after repeated attachment = %d, want 1", got)
	}
	collector.Delete("requests_total", "route", "/v1")
	assertLimiterEmpty(t, limiter)
}

func TestDroppedSeriesErrorUsesDedicatedCounterAndLogGate(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	core, logs := observer.New(zap.WarnLevel)
	cfg := limitedManagerConfig(&PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		MaxStoredSeries: 1,
	})
	cfg.Logger = zap.New(core)
	if err := Init(cfg); err != nil {
		t.Fatal(err)
	}

	if err := TryAddCounter("accepted_total", 1); err != nil {
		t.Fatal(err)
	}
	if err := TryAddCounter("checked_rejected_total", 1); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("checked API error = %v, want ErrSeriesLimit", err)
	}
	IncrementCounter("void_rejected_one_total")
	IncrementCounter("void_rejected_two_total")

	impl := getGlobalManager().(*managerImpl)
	if got := impl.internal.droppedSeries.Load(); got != 2 {
		t.Fatalf("dropped series = %d, want 2", got)
	}
	if got := impl.internal.metricErrors[errorInvalidLabels].Load(); got != 0 {
		t.Fatalf("invalid-label errors = %d, want 0", got)
	}
	if got := logs.FilterMessage("monitor series dropped").Len(); got != 1 {
		t.Fatalf("dropped-series log count = %d, want 1", got)
	}
	if _, exists := getGlobalCounters().counters["void_rejected_one_total"]; exists {
		t.Fatal("rejected metric name entered collector cardinality")
	}
}

func newTestSeriesLimiter(maxSeries, maxBytes int64, maxLabels, maxLabelBytes int, common []validatedLabel) *seriesLimiter {
	return &seriesLimiter{
		namespace:     "unit",
		subsystem:     "test",
		commonLabels:  append([]validatedLabel(nil), common...),
		maxSeries:     maxSeries,
		maxBytes:      maxBytes,
		maxLabels:     maxLabels,
		maxLabelBytes: maxLabelBytes,
		cleanup:       func() {},
		now:           time.Now,
	}
}

func testHistogramReservationBytes(t *testing.T, limiter *seriesLimiter, name string, finiteBuckets int) int64 {
	t.Helper()
	base, _, _ := limiter.seriesCharge(name, nil)
	extra, err := histogramStoreExtraBytes(int64(finiteBuckets))
	if err != nil {
		t.Fatal(err)
	}
	return base + extra
}

func assertLimiterEmpty(t *testing.T, limiter *seriesLimiter) {
	t.Helper()
	if got := limiter.series.Load(); got != 0 {
		t.Fatalf("series = %d, want 0", got)
	}
	if got := limiter.bytes.Load(); got != 0 {
		t.Fatalf("bytes = %d, want 0", got)
	}
}

func runConcurrent(t *testing.T, operation func() error) {
	t.Helper()
	const workers = 32
	start := make(chan struct{})
	errorsCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errorsCh <- operation()
		}()
	}
	close(start)
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func assertRejectedCollectorRegistrationUnchanged(t *testing.T, manager *managerImpl, collector Collector) {
	t.Helper()
	if got := len(manager.collectors); got != 0 {
		t.Fatalf("manager collectors after rejected registration = %d, want 0", got)
	}
	if manager.limiter != nil {
		assertLimiterEmpty(t, manager.limiter)
	}
	assertReservation := func(reservation seriesReservation) {
		t.Helper()
		if reservation.active || reservation.owner != nil || reservation.bytes != 0 {
			t.Fatalf("reservation changed after rejected registration: %+v", reservation)
		}
	}
	switch collector := collector.(type) {
	case *CounterCollector:
		collector.mutex.RLock()
		defer collector.mutex.RUnlock()
		if collector.limiter != nil || collectorHasRegistrations(&collector.registrations) {
			t.Fatal("counter ownership changed after rejected registration")
		}
		for _, counter := range collector.counters {
			assertReservation(counter.reservation)
		}
	case *LabeledCounterCollector:
		collector.mutex.RLock()
		defer collector.mutex.RUnlock()
		if collector.limiter != nil || collectorHasRegistrations(&collector.registrations) {
			t.Fatal("labeled ownership changed after rejected registration")
		}
		for _, entries := range collector.values {
			for _, bucket := range entries {
				for _, value := range bucket {
					assertReservation(value.reservation)
				}
			}
		}
	case *HistogramCollector:
		collector.mutex.RLock()
		defer collector.mutex.RUnlock()
		if collector.limiter != nil || collectorHasRegistrations(&collector.registrations) {
			t.Fatal("histogram ownership changed after rejected registration")
		}
		for _, histogram := range collector.histograms {
			assertReservation(histogram.reservation)
		}
	default:
		t.Fatalf("unsupported collector type %T", collector)
	}
}

func assertLabeledCollectorRegistrationReleased(t *testing.T, collector *LabeledCounterCollector) {
	t.Helper()
	collector.admissionMu.Lock()
	defer collector.admissionMu.Unlock()
	if collectorHasRegistrations(&collector.registrations) || collector.registrations.labelRefs != nil {
		t.Fatalf("collector registration remains after manager detach: %+v", &collector.registrations)
	}
}

func limitedManagerConfig(exporter *PrometheusExporterConfig) Config {
	return Config{
		Namespace:          "unit",
		Subsystem:          "test",
		ServiceName:        "svc",
		InstanceIP:         "127.0.0.1",
		PrometheusExporter: exporter,
	}
}

func newTestLimitedManager(t *testing.T, errorHandler func(error)) *managerImpl {
	t.Helper()
	cfg := limitedManagerConfig(&PrometheusExporterConfig{
		ListenAddress:   "127.0.0.1:0",
		MaxStoredSeries: 100,
	})
	cfg.ErrorHandler = errorHandler
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return manager.(*managerImpl)
}

func newTestPushManager(t *testing.T, errorHandler func(error)) *managerImpl {
	t.Helper()
	cfg := limitedManagerConfig(nil)
	cfg.ErrorHandler = errorHandler
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return manager.(*managerImpl)
}

type forceCleanupOnlyCollector struct {
	calls atomic.Int64
}

func (*forceCleanupOnlyCollector) Name() string      { return "custom_cleanup" }
func (*forceCleanupOnlyCollector) Collect() []Metric { return nil }
func (c *forceCleanupOnlyCollector) ForceCleanup()   { c.calls.Add(1) }

func setLabeledLastUpdated(t *testing.T, collector *LabeledCounterCollector, metricName string, labels []string, updated time.Time) {
	t.Helper()
	hash := hashLabels(labels)
	collector.mutex.RLock()
	entry, exists := collector.getValueEntryLocked(metricName, hash, labels)
	collector.mutex.RUnlock()
	if !exists {
		t.Fatalf("series %q %v not found", metricName, labels)
	}
	entry.lastUpdated.Store(updated.UnixNano())
}
