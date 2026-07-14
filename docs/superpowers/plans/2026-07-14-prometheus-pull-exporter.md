# Prometheus Pull Exporter Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在不改变合法 push-only 使用方式的前提下，为 Monitor SDK 增加默认关闭、标签一致、10 万序列可用且内存有界的 Prometheus HTTP pull exporter。

**Architecture:** 所有 Collector 通过统一的 `SnapshotBuilder` 生成不可变规范快照，Remote Write 与 HTTP exposition 只做不同协议编码。Pull 或 push+pull 模式使用 1 秒单飞缓存，push-only 不保留快照；存储 admission、快照字节预算、HTTP 并发和 retired payload 代际共同限制内存放大。

**Tech Stack:** Go 1.26, `prometheus/client_golang` official Histogram, `prometheus/client_model`, `prometheus/common/expfmt`, `golang.org/x/sync/singleflight`, `net/http`, existing `promwrite`, Go race detector and benchmarks.

---

## 0. Execution Rules and Current Worktree

The approved design is
`docs/superpowers/specs/2026-07-14-prometheus-pull-exporter-design.md`.
Read it before Task 1 and keep it open while reviewing every task.

The checkout currently contains user-owned, unstaged `go.mod` and `go.sum`
version updates. Do not revert them. When dependency tasks touch those files,
save the starting diff with
`git diff --binary -- go.mod go.sum > /tmp/monitor-user-deps.patch`, review the
dependency diff before and after every module command, and keep both files out
of intermediate commits. Task 12 gives a non-interactive, index-only procedure
for staging the feature dependency delta while leaving the starting user delta
unstaged. Do not push any commit unless separately requested.

At implementation start, invoke `superpowers:test-driven-development`. If an
isolated worktree is chosen, invoke `superpowers:using-git-worktrees` and carry
the approved dependency baseline into it without discarding the current dirty
files.

Before Task 1 changes code, record the hot-path baseline on the same host:

```bash
GOMAXPROCS=8 GOCACHE=/tmp/monitor-gocache-baseline go test -run '^$' -bench 'Benchmark(GlobalIncrementCounter|LabeledCounterIncExistingSeries|LabeledCounterSetExistingSeries|HistogramObserveExisting)$' -benchmem -count=5 > /tmp/monitor-prometheus-exporter-baseline.txt
cat /tmp/monitor-prometheus-exporter-baseline.txt
```

Keep the output for Task 12's median regression comparison; never compare
numbers from a different machine or Go toolchain as if they were equivalent.

## 1. File Map

| File | Responsibility |
|---|---|
| `metrics.go` | Existing manager, shared interfaces, DNS and start/stop coordination |
| `factory.go` | Existing global API plus checked API variants and status delegation |
| `collectors.go` | Counter and labeled-counter storage; legacy `Collect()` compatibility |
| `system_metrics.go` | Existing system samples plus snapshot fast path |
| `exporter_config.go` | Pull configuration defaults and validation |
| `validation.go` | Metric/label grammar, reserved labels and collision errors |
| `internal_metrics.go` | Fixed-cardinality SDK health/error counters |
| `limits.go` | Stored-series admission accounting and cleanup callback |
| `snapshot.go` | Compact canonical snapshot, builder, legacy collector adapter |
| `snapshot_cache.go` | Singleflight cache, expiry and payload generation retention |
| `histogram_collector.go` | Unregistered official Prometheus Histogram wrapper |
| `exposition.go` | Prometheus text/gzip encoding and byte-budget writer |
| `exporter.go` | HTTP handler, listener, server lifecycle and health state |
| `remote_write.go` | Snapshot-to-Remote-Write conversion, batching and partial failure |
| `*_test.go` files below | Focused behavior, race, protocol and lifecycle tests |
| `benchmark_test.go` | 1K/10K/100K series and concurrent Histogram benchmarks |
| `README.md`, `doc.go` | User configuration, scrape example and operational warnings |

Do not add exporter, snapshot, or limiter logic to `metrics.go` when one of the
focused files above owns it.

### Task 1: Add Optional Exporter Configuration

**Files:**
- Create: `exporter_config.go`
- Create: `exporter_config_test.go`
- Modify: `metrics.go:20-49`

- [ ] **Step 1: Write failing default and validation tests**

```go
package monitor

import (
	"testing"
	"time"
)

func TestPrometheusExporterConfigDefaults(t *testing.T) {
	cfg, err := normalizeExporterConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Path != "/metrics" || cfg.SnapshotCacheTTL != time.Second {
		t.Fatalf("unexpected path/ttl: %q %s", cfg.Path, cfg.SnapshotCacheTTL)
	}
	if cfg.MaxConcurrentScrapes != 4 || cfg.MaxStoredSeries != 1_000_000 {
		t.Fatalf("unexpected concurrency/series: %d %d", cfg.MaxConcurrentScrapes, cfg.MaxStoredSeries)
	}
	if cfg.MaxEstimatedStoreBytes != 256<<20 || cfg.MaxSnapshotBytes != 128<<20 {
		t.Fatalf("unexpected byte limits: %d %d", cfg.MaxEstimatedStoreBytes, cfg.MaxSnapshotBytes)
	}
	if cfg.MaxLabelsPerSeries != 32 || cfg.MaxLabelBytesPerSeries != 16<<10 {
		t.Fatalf("unexpected label limits: %d %d", cfg.MaxLabelsPerSeries, cfg.MaxLabelBytesPerSeries)
	}
	if cfg.RemoteWriteBatchSeries != 10_000 {
		t.Fatalf("batch size = %d", cfg.RemoteWriteBatchSeries)
	}
}

func TestPrometheusExporterConfigRejectsMissingAddressAndNegativeLimit(t *testing.T) {
	for _, cfg := range []*PrometheusExporterConfig{
		{},
		{ListenAddress: "127.0.0.1:0", MaxConcurrentScrapes: -1},
		{ListenAddress: "127.0.0.1:0", MaxSnapshotBytes: -1},
	} {
		if _, err := normalizeExporterConfig(cfg); err == nil {
			t.Fatalf("normalizeExporterConfig(%+v) succeeded", cfg)
		}
	}
}
```

- [ ] **Step 2: Run the focused test and verify the red state**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^TestPrometheusExporterConfig'`

Expected: FAIL because `PrometheusExporterConfig` and
`normalizeExporterConfig` do not exist.

- [ ] **Step 3: Add the public config type and exact defaults**

Add these fields to `Config` in `metrics.go`:

```go
PrometheusExporter *PrometheusExporterConfig
ErrorHandler       func(error)
```

Create `exporter_config.go` with:

```go
package monitor

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

type PrometheusExporterConfig struct {
	ListenAddress          string
	Path                   string
	SnapshotCacheTTL       time.Duration
	MaxConcurrentScrapes   int
	MaxStoredSeries        int
	MaxEstimatedStoreBytes int64
	MaxSnapshotBytes       int64
	MaxLabelsPerSeries     int
	MaxLabelBytesPerSeries int
	RemoteWriteBatchSeries int
	ReadHeaderTimeout      time.Duration
	WriteTimeout           time.Duration
	IdleTimeout            time.Duration
	ShutdownTimeout        time.Duration
}

func normalizeExporterConfig(in *PrometheusExporterConfig) (PrometheusExporterConfig, error) {
	if in == nil {
		return PrometheusExporterConfig{}, fmt.Errorf("nil prometheus exporter config")
	}
	cfg := *in
	if strings.TrimSpace(cfg.ListenAddress) == "" {
		return cfg, fmt.Errorf("prometheus exporter listen address is required")
	}
	if cfg.Path == "" {
		cfg.Path = "/metrics"
	}
	if !strings.HasPrefix(cfg.Path, "/") || path.Clean(cfg.Path) != cfg.Path {
		return cfg, fmt.Errorf("invalid prometheus exporter path %q", cfg.Path)
	}
	if err := rejectNegativeExporterValues(cfg); err != nil {
		return cfg, err
	}
	defaultDuration(&cfg.SnapshotCacheTTL, time.Second)
	defaultInt(&cfg.MaxConcurrentScrapes, 4)
	defaultInt(&cfg.MaxStoredSeries, 1_000_000)
	defaultInt64(&cfg.MaxEstimatedStoreBytes, 256<<20)
	defaultInt64(&cfg.MaxSnapshotBytes, 128<<20)
	defaultInt(&cfg.MaxLabelsPerSeries, 32)
	defaultInt(&cfg.MaxLabelBytesPerSeries, 16<<10)
	defaultInt(&cfg.RemoteWriteBatchSeries, 10_000)
	defaultDuration(&cfg.ReadHeaderTimeout, 5*time.Second)
	defaultDuration(&cfg.WriteTimeout, 10*time.Second)
	defaultDuration(&cfg.IdleTimeout, 60*time.Second)
	defaultDuration(&cfg.ShutdownTimeout, 10*time.Second)
	return cfg, nil
}

func rejectNegativeExporterValues(c PrometheusExporterConfig) error {
	if c.SnapshotCacheTTL < 0 || c.MaxConcurrentScrapes < 0 || c.MaxStoredSeries < 0 ||
		c.MaxEstimatedStoreBytes < 0 || c.MaxSnapshotBytes < 0 || c.MaxLabelsPerSeries < 0 ||
		c.MaxLabelBytesPerSeries < 0 || c.RemoteWriteBatchSeries < 0 ||
		c.ReadHeaderTimeout < 0 || c.WriteTimeout < 0 || c.IdleTimeout < 0 || c.ShutdownTimeout < 0 {
		return fmt.Errorf("prometheus exporter limits cannot be negative")
	}
	return nil
}

func defaultInt(v *int, d int) { if *v == 0 { *v = d } }
func defaultInt64(v *int64, d int64) { if *v == 0 { *v = d } }
func defaultDuration(v *time.Duration, d time.Duration) { if *v == 0 { *v = d } }
```

Format the one-line helpers with `gofmt`; do not expand the public config into
`metrics.go` beyond the two new fields.

Add `exporterConfig *PrometheusExporterConfig` to `managerImpl`. In
`NewManager`, leave it nil when `Config.PrometheusExporter` is nil; otherwise
call `normalizeExporterConfig`, return its error, and store a pointer to the
normalized copy. Never mutate the caller's nested config.

- [ ] **Step 4: Run tests and static formatting**

Run: `gofmt -w exporter_config.go exporter_config_test.go metrics.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^TestPrometheusExporterConfig'`

Expected: PASS.

- [ ] **Step 5: Commit the configuration boundary**

```bash
git add exporter_config.go exporter_config_test.go metrics.go
git commit -m "feat: add optional Prometheus exporter config"
```

### Task 2: Enforce Metric and Label Validation

**Files:**
- Create: `validation.go`
- Create: `validation_test.go`
- Create: `internal_metrics.go`
- Modify: `factory.go:65-169`
- Modify: `collectors.go:196-301`
- Modify: `metrics.go:132-174`

- [ ] **Step 1: Write failing collision tests**

```go
package monitor

import "testing"

func TestValidateLabelPairsRejectsOddDuplicateAndReservedKeys(t *testing.T) {
	custom := map[string]string{"region": "cn"}
	for _, labels := range [][]string{
		{"route"},
		{"route", "/a", "route", "/b"},
		{"instance", "fake"},
		{"region", "us"},
	} {
		if err := validateLabelPairs(labels, custom); err == nil {
			t.Fatalf("labels %#v passed", labels)
		}
	}
}

func TestNewManagerRejectsReservedCustomLabel(t *testing.T) {
	_, err := NewManager(Config{
		Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1",
		CustomLabels: map[string]string{"_target_": "override"},
	})
	if err == nil {
		t.Fatal("NewManager accepted reserved custom label")
	}
}

func TestTryIncrementLabeledCounterReturnsConflict(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	if err := Init(Config{
		Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1",
		CustomLabels: map[string]string{"region": "cn"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := TryIncrementLabeledCounter("requests_total", "region", "us"); err == nil {
		t.Fatal("expected region conflict")
	}
}
```

- [ ] **Step 2: Verify the tests fail for missing validation APIs**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^(TestValidateLabelPairs|TestNewManagerRejectsReserved|TestTryIncrementLabeled)'`

Expected: FAIL because the validation and checked APIs are undefined.

- [ ] **Step 3: Add strict grammar and collision validation**

Create `validation.go`:

```go
package monitor

import (
	"fmt"
	"regexp"
	"sort"
	"unicode/utf8"
)

var prometheusNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
var prometheusLabelRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

var ErrInvalidMetricName = errors.New("invalid prometheus metric name")
var ErrInvalidLabels = errors.New("invalid prometheus labels")
var ErrLabelConflict = errors.New("prometheus label conflict")
var ErrNonMonotonicCounter = errors.New("non-monotonic counter operation")

var reservedLabels = map[string]struct{}{
	"__name__": {}, "_instance_": {}, "instance": {}, "_target_": {},
	"le": {}, "quantile": {},
}

// SnapshotLabel is also reused internally so validation, admission accounting,
// snapshot construction, and both encoders share one label representation.
type SnapshotLabel struct { Name, Value string }
type validatedLabel = SnapshotLabel

func validateMetricName(name string) error {
	if !prometheusNameRE.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidMetricName, name)
	}
	return nil
}

func validateCustomLabels(labels map[string]string) error {
	for name, value := range labels {
		if _, reserved := reservedLabels[name]; reserved {
			return fmt.Errorf("%w: custom label %q is reserved", ErrLabelConflict, name)
		}
		if !prometheusLabelRE.MatchString(name) || !utf8.ValidString(value) {
			return fmt.Errorf("%w: custom label %q", ErrInvalidLabels, name)
		}
	}
	return nil
}

func validateLabelPairs(pairs []string, custom map[string]string) error {
	if len(pairs)%2 != 0 {
		return fmt.Errorf("%w: labels must be key/value pairs", ErrInvalidLabels)
	}
	for i := 0; i < len(pairs); i += 2 {
		name, value := pairs[i], pairs[i+1]
		if !prometheusLabelRE.MatchString(name) || !utf8.ValidString(value) {
			return fmt.Errorf("%w: %q", ErrInvalidLabels, name)
		}
		for previous := 0; previous < i; previous += 2 {
			if pairs[previous] == name { return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, name) }
		}
		if _, reserved := reservedLabels[name]; reserved {
			return fmt.Errorf("%w: label %q is reserved", ErrLabelConflict, name)
		}
		if _, exists := custom[name]; exists {
			return fmt.Errorf("%w: label %q conflicts with custom label", ErrLabelConflict, name)
		}
	}
	return nil
}

func exportedCommonLabels(config Config) ([]SnapshotLabel, error) {
	if err := validateCustomLabels(config.CustomLabels); err != nil { return nil, err }
	labels := []SnapshotLabel{
		{Name: "_instance_", Value: config.InstanceIP},
		{Name: "instance", Value: config.InstanceIP},
		{Name: "_target_", Value: config.ServiceName},
	}
	keys := make([]string, 0, len(config.CustomLabels))
	for key := range config.CustomLabels { keys = append(keys, key) }
	sort.Strings(keys)
	for _, key := range keys { labels = append(labels, SnapshotLabel{Name: key, Value: config.CustomLabels[key]}) }
	sort.Slice(labels, func(i, j int) bool { return labels[i].Name < labels[j].Name })
	return labels, nil
}
```

Metric names supplied to the public API do not include namespace/subsystem.
Validate the raw name on each metric call and validate the final fully qualified
name in `snapshotBuilder`; `NewManager` separately rejects a namespace/subsystem
combination that cannot form a valid prefix. Call `exportedCommonLabels` before constructing `managerImpl`, store its result
as `managerImpl.commonLabels`, and pass that same immutable slice to the limiter
and every `snapshotBuildConfig`. This is the single source for SDK system and
custom labels; neither encoder reconstructs it independently.

- [ ] **Step 4: Add fixed-cardinality error reporting**

Create `internal_metrics.go` with fixed reason slots and no dynamic map growth:

```go
package monitor

import "sync/atomic"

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
	metricErrors [metricErrorReasonCount]atomic.Uint64
	lastErrorLog [metricErrorReasonCount]atomic.Int64
	droppedSeries atomic.Uint64
	lastDroppedSeriesLog atomic.Int64
}

func (m *internalMetrics) recordMetricError(reason metricErrorReason) {
	if reason < metricErrorReasonCount { m.metricErrors[reason].Add(1) }
}

func classifyMetricError(err error) metricErrorReason {
	switch {
	case errors.Is(err, ErrInvalidMetricName): return errorInvalidName
	case errors.Is(err, ErrLabelConflict): return errorLabelConflict
	case errors.Is(err, ErrNonMonotonicCounter): return errorNonMonotonicCounter
	default: return errorInvalidLabels
	}
}

func reportGlobalMetricError(err error) {
	mgr := getGlobalManager()
	impl, ok := mgr.(*managerImpl)
	if !ok || impl.internal == nil { return }
	reason := classifyMetricError(err)
	impl.internal.recordMetricError(reason)
	if impl.config.Logger == nil { return }
	now := time.Now().UnixNano()
	last := impl.internal.lastErrorLog[reason].Load()
	if now-last < int64(time.Minute) || !impl.internal.lastErrorLog[reason].CompareAndSwap(last, now) { return }
	impl.config.Logger.Warn("monitor metric rejected", zap.Error(err), zap.Uint8("reason", uint8(reason)))
}
```

Store `commonLabels []SnapshotLabel` and one `internalMetrics` pointer on
`managerImpl`. Logging from void APIs must
use a rate limiter keyed by the fixed reason enum, not metric name or labels.
Import `errors`, `time`, and `zap` in `internal_metrics.go`.

- [ ] **Step 5: Add checked APIs without changing existing signatures**

Add these public functions to `factory.go` and matching unexported collector
methods returning errors:

```go
func TryIncrementLabeledCounter(name string, labels ...string) error
func TryDecrementLabeledCounter(name string, labels ...string) error
func TrySetLabeledCounter(name string, value float64, labels ...string) error
func TryAddCounter(name string, delta int64) error
```

`TryAddCounter` returns `ErrNonMonotonicCounter` for negative delta. Legacy
`AddCounter`, `DecrementCounter`, and `DecrementLabeledCounter` still apply
negative values, then call `reportGlobalMetricError(ErrNonMonotonicCounter)`.
Existing labeled void APIs reject invalid label sets
but otherwise preserve current values and types.

Use this exact wrapper shape:

```go
func TryIncrementLabeledCounter(name string, labels ...string) error {
	c := getGlobalLabeledCounters()
	if c == nil { return fmt.Errorf("monitor system not initialized") }
	return c.tryInc(name, labels...)
}

func IncrementLabeledCounter(name string, labels ...string) {
	if err := TryIncrementLabeledCounter(name, labels...); err != nil {
		reportGlobalMetricError(err)
	}
}
```

Pass `Config.CustomLabels` into built-in collectors during `Init` so their
`tryInc`, `trySet`, and `tryDec` methods first hash and perform the exact normal
read lookup. An existing entry was validated at admission and updates without
validation or allocation. Only after a miss and the collector's `admissionMu`
recheck still proves this is a new series do they call `validateMetricName`,
zero-allocation `validateLabelPairs`, then pass the original key/value slice
directly to the limiter. The limiter only reads it during the call and stores no
reference. This ordering preserves strict validation while keeping established
Counter/Gauge update paths at zero allocations and avoiding an admission-only
allocation for new series.

- [ ] **Step 6: Run focused and existing compatibility tests**

Run: `gofmt -w validation.go validation_test.go internal_metrics.go factory.go collectors.go metrics.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(Validate|NewManagerRejects|TryIncrement|LabeledCounter)'`

Expected: PASS, including the existing labeled counter tests.

- [ ] **Step 7: Commit strict validation**

```bash
git add validation.go validation_test.go internal_metrics.go factory.go collectors.go metrics.go
git commit -m "feat: validate metric names and labels"
```

### Task 3: Add Stored-Series Admission Accounting

**Files:**
- Create: `limits.go`
- Create: `limits_test.go`
- Modify: `metrics.go:97-174`
- Modify: `collectors.go:35-431`
- Modify: `factory.go:264-270`

- [ ] **Step 1: Write failing charge, cleanup, and reject-new tests**

```go
package monitor

import (
	"errors"
	"testing"
)

func TestSeriesLimiterChargesAndReleasesExactReservation(t *testing.T) {
	common := []validatedLabel{
		{Name: "_instance_", Value: "10.0.0.1"},
		{Name: "instance", Value: "10.0.0.1"},
		{Name: "_target_", Value: "svc"},
		{Name: "region", Value: "cn"},
	}
	l := newSeriesLimiter("app", "prod", common, 10, 4096, 32, 16<<10, nil)
	r, err := l.reserve("requests_total", []string{"route", "/v1"})
	if err != nil { t.Fatal(err) }
	want := int64(256 + len("app_prod_requests_total"))
	for _, label := range append(append([]validatedLabel(nil), common...), validatedLabel{Name: "route", Value: "/v1"}) {
		want += int64(32 + len(label.Name) + len(label.Value))
	}
	if r.bytes != want || l.bytes.Load() != want || l.series.Load() != 1 {
		t.Fatalf("reservation=%+v series=%d bytes=%d", r, l.series.Load(), l.bytes.Load())
	}
	l.release(r)
	if l.series.Load() != 0 || l.bytes.Load() != 0 { t.Fatal("reservation not released") }
}

func TestSeriesLimiterCleansExpiredBeforeRejectingNew(t *testing.T) {
	cleaned := false
	l := newSeriesLimiter("app", "prod", nil, 1, 4096, 32, 16<<10, func() { cleaned = true })
	first, err := l.reserve("a", nil)
	if err != nil { t.Fatal(err) }
	_, err = l.reserve("b", nil)
	if !cleaned || !errors.Is(err, ErrSeriesLimit) { t.Fatalf("cleaned=%v err=%v", cleaned, err) }
	l.release(first)
	if _, err := l.reserve("b", nil); err != nil { t.Fatal(err) }
}

func TestSeriesLimiterPressureCleanupIsThrottled(t *testing.T) {
	var cleanups int
	now := time.Unix(100, 0)
	l := newSeriesLimiter("app", "prod", nil, 10, 1<<20, 32, 16<<10, func() { cleanups++ })
	l.now = func() time.Time { return now }
	for i := 0; i < 8; i++ {
		if _, err := l.reserve(strconv.Itoa(i), nil); err != nil { t.Fatal(err) }
	}
	if cleanups != 1 { t.Fatalf("cleanups=%d", cleanups) }
	if _, err := l.reserve("eight", nil); err != nil { t.Fatal(err) }
	if cleanups != 1 { t.Fatalf("cleanup was not throttled: %d", cleanups) }
	now = now.Add(time.Minute)
	if _, err := l.reserve("nine", nil); err != nil { t.Fatal(err) }
	if cleanups != 2 { t.Fatalf("cleanup did not run after throttle: %d", cleanups) }
}

func TestSeriesLimiterCountsCommonLabelsAgainstLimits(t *testing.T) {
	common := []validatedLabel{{Name: "instance", Value: "10.0.0.1"}, {Name: "_target_", Value: "svc"}}
	l := newSeriesLimiter("app", "prod", common, 10, 1<<20, 2, 16<<10, nil)
	if _, err := l.reserve("value", []string{"route", "/v1"}); !errors.Is(err, ErrSeriesLimit) {
		t.Fatalf("err=%v", err)
	}
}
```

- [ ] **Step 2: Run tests and verify missing limiter failures**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^TestSeriesLimiter'`

Expected: FAIL because the limiter types are undefined.

- [ ] **Step 3: Implement new-series-only serialized admission**

Create `limits.go`:

```go
package monitor

import (
	"errors"
	"sync"
	"sync/atomic"
)

var ErrSeriesLimit = errors.New("monitor series limit reached")

type seriesReservation struct { bytes int64; active bool }

type seriesLimiter struct {
	mu sync.Mutex
	namespace string
	subsystem string
	commonLabels []validatedLabel
	maxSeries int64
	maxBytes int64
	maxLabels int
	maxLabelBytes int
	cleanup func()
	series atomic.Int64
	bytes atomic.Int64
	now func() time.Time
	lastPressureCleanup time.Time
}

func newSeriesLimiter(namespace, subsystem string, commonLabels []validatedLabel, maxSeries int, maxBytes int64, maxLabels, maxLabelBytes int, cleanup func()) *seriesLimiter {
	return &seriesLimiter{
		namespace: namespace, subsystem: subsystem,
		commonLabels: append([]validatedLabel(nil), commonLabels...),
		maxSeries: int64(maxSeries), maxBytes: maxBytes,
		maxLabels: maxLabels, maxLabelBytes: maxLabelBytes,
		cleanup: cleanup, now: time.Now,
	}
}

func fullyQualifiedMetricName(namespace, subsystem, name string) string {
	return namespace + "_" + subsystem + "_" + name
}

func seriesCharge(namespace, subsystem, name string, common []validatedLabel, businessPairs []string) (int64, int, int) {
	labelBytes := 0
	// Two underscores account for the exact final {namespace}_{subsystem}_{name}.
	charge := int64(256 + len(namespace) + len(subsystem) + len(name) + 2)
	add := func(label validatedLabel) {
		labelBytes += len(label.Name) + len(label.Value)
		charge += int64(32 + len(label.Name) + len(label.Value))
	}
	for _, label := range common { add(label) }
	for i := 0; i < len(businessPairs); i += 2 { add(validatedLabel{Name: businessPairs[i], Value: businessPairs[i+1]}) }
	return charge, len(common) + len(businessPairs)/2, labelBytes
}

func (l *seriesLimiter) reserve(name string, labelPairs []string) (seriesReservation, error) {
	charge, labelCount, labelBytes := seriesCharge(l.namespace, l.subsystem, name, l.commonLabels, labelPairs)
	if labelCount > l.maxLabels || labelBytes > l.maxLabelBytes { return seriesReservation{}, ErrSeriesLimit }

	cleaned := false
	l.mu.Lock()
	pressure := (l.series.Load()+1)*100 >= l.maxSeries*80 || (l.bytes.Load()+charge)*100 >= l.maxBytes*80
	now := l.now()
	if pressure && l.cleanup != nil && now.Sub(l.lastPressureCleanup) >= time.Minute {
		l.lastPressureCleanup = now
		l.mu.Unlock()
		l.cleanup()
		cleaned = true
		l.mu.Lock()
	}
	fits := l.series.Load()+1 <= l.maxSeries && l.bytes.Load()+charge <= l.maxBytes
	if !fits && !cleaned && l.cleanup != nil {
		l.mu.Unlock()
		l.cleanup()
		l.mu.Lock()
		fits = l.series.Load()+1 <= l.maxSeries && l.bytes.Load()+charge <= l.maxBytes
	}
	if !fits { l.mu.Unlock(); return seriesReservation{}, ErrSeriesLimit }
	l.series.Add(1); l.bytes.Add(charge); l.mu.Unlock()
	return seriesReservation{bytes: charge, active: true}, nil
}

func (l *seriesLimiter) release(r seriesReservation) {
	if !r.active { return }
	l.series.Add(-1); l.bytes.Add(-r.bytes)
}
```

Import `strconv` and `time` in `limits_test.go`, and `time` in `limits.go`.
The 80% cleanup is required and throttled to once per minute. The hard-limit
path performs one synchronous cleanup retry unless the same reservation already
ran the 80% cleanup. Never invoke `cleanup` while holding `seriesLimiter.mu`.

- [ ] **Step 4: Attach reservations to built-in stored entries**

Replace `CounterCollector.counters map[string]*atomic.Int64` with
`map[string]*counterValue` and define:

```go
type counterValue struct {
	value atomic.Int64
	reservation seriesReservation
}
```

Update every simple-counter load/add/store to use `entry.value`. Add
`reservation seriesReservation` to `labeledCounterValue` and Histogram entries.
Add `admissionMu sync.Mutex` to each built-in collector that creates series;
this lock is used only on the missing-series slow path. Existing-series updates
remain atomic and do not take it. The missing-series sequence is exact:

```go
// Fast read lookup has already missed.
c.admissionMu.Lock()
defer c.admissionMu.Unlock()
// Recheck under the normal read lock because another creator may have won.
// If still absent, validate the name/labels and call limiter.reserve without
// holding the collector map lock.
// Then take the collector write lock, insert the entry with its reservation,
// and release the write lock. Release the reservation if insertion aborts.
```

This avoids transient `ErrSeriesLimit` results for concurrent creators of the
same series and avoids calling the limiter cleanup callback while holding a
collector map lock.
Add an unexported interface:

```go
type seriesLimitedCollector interface { setSeriesLimiter(*seriesLimiter) }
type expiringCollector interface { ForceCleanup() }
```

`managerImpl.RegisterCollector` attaches its limiter when the exporter safety
profile is enabled. The limiter cleanup callback copies registered collectors
under the manager read lock, releases that lock, and then calls `ForceCleanup`
on each expiring collector. Never call collector cleanup while holding the
manager or another collector's write lock.

Add `limiter *seriesLimiter` to `managerImpl`. Construct it only when
`exporterConfig != nil`, using `m.commonLabels` and the normalized limits;
push-only managers keep it nil and therefore retain the previous unlimited
storage behavior.

At the start of `reportGlobalMetricError`, handle limiter errors separately:

```go
if errors.Is(err, ErrSeriesLimit) {
	impl.internal.droppedSeries.Add(1)
	if impl.config.Logger != nil {
		now := time.Now().UnixNano()
		last := impl.internal.lastDroppedSeriesLog.Load()
		if now-last >= int64(time.Minute) && impl.internal.lastDroppedSeriesLog.CompareAndSwap(last, now) {
			impl.config.Logger.Warn("monitor series rejected", zap.Error(err))
		}
	}
	return
}
```

Do not classify a capacity rejection as invalid labels, and never use a metric
name or label value as an internal metric label or rate-limiter key.

On `Delete` and TTL cleanup, collect removed reservations while holding the map
lock, remove all map references, unlock, and then release the reservations.
Keep the existing explicit `SetMaxSeries` LRU behavior.

- [ ] **Step 5: Test collector-level release and rejection behavior**

Append these tests to `limits_test.go`:

```go
func TestLabeledCounterLimitKeepsExistingSeriesAndReleasesOnDelete(t *testing.T) {
	l := newSeriesLimiter("app", "prod", nil, 1, 1<<20, 32, 16<<10, nil)
	c := NewLabeledCounterCollector("limited", nil)
	c.SetTTL(0)
	c.setSeriesLimiter(l)
	if err := c.tryInc("requests", "id", "one"); err != nil { t.Fatal(err) }
	if err := c.tryInc("requests", "id", "one"); err != nil { t.Fatal(err) }
	if got := c.Get("requests", "id", "one"); got != 2 { t.Fatalf("existing=%d", got) }
	if err := c.tryInc("requests", "id", "two"); !errors.Is(err, ErrSeriesLimit) { t.Fatalf("err=%v", err) }
	c.Delete("requests", "id", "one")
	if l.series.Load() != 0 || l.bytes.Load() != 0 { t.Fatal("delete did not release reservation") }
	if err := c.tryInc("requests", "id", "two"); err != nil { t.Fatal(err) }
}

func TestLabeledCounterCleanupReleasesReservation(t *testing.T) {
	l := newSeriesLimiter("app", "prod", nil, 1, 1<<20, 32, 16<<10, nil)
	c := NewLabeledCounterCollector("limited", nil)
	c.SetTTL(time.Nanosecond)
	c.setSeriesLimiter(l)
	if err := c.tryInc("requests", "id", "expired"); err != nil { t.Fatal(err) }
	time.Sleep(time.Millisecond)
	c.ForceCleanup()
	if l.series.Load() != 0 || l.bytes.Load() != 0 { t.Fatal("cleanup did not release reservation") }
	if err := c.tryInc("requests", "id", "new"); err != nil { t.Fatal(err) }
}

func TestCounterCollectorReservationIsReleasedOnInsertionRace(t *testing.T) {
	l := newSeriesLimiter("app", "prod", nil, 1, 1<<20, 32, 16<<10, nil)
	c := NewCounterCollector("limited", nil)
	c.setSeriesLimiter(l)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); if err := c.tryAdd("requests", 1); err != nil { t.Error(err) } }()
	}
	wg.Wait()
	if l.series.Load() != 1 { t.Fatalf("reservations=%d", l.series.Load()) }
	if got := c.Get("requests"); got != 16 { t.Fatalf("value=%d", got) }
}
```

Import `sync` in `limits_test.go`. `tryAdd` and `tryInc` are the checked
unexported methods introduced in Task 2; void wrappers call them and report the
same returned errors.

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(SeriesLimiter|LabeledCounter.*Limit|LabeledCounter.*Cleanup)'`

Expected: PASS.

- [ ] **Step 6: Run the race detector for limiter insertion races**

Run: `GOCACHE=/tmp/monitor-gocache-race go test -race ./... -run 'Test(SeriesLimiter|LabeledCounterCollectorConcurrentUse)'`

Expected: PASS with no race reports.

- [ ] **Step 7: Commit bounded admission**

```bash
git add limits.go limits_test.go metrics.go collectors.go factory.go
git commit -m "feat: bound stored metric series"
```

### Task 4: Build the Canonical Snapshot and Legacy Adapter

**Files:**
- Create: `snapshot.go`
- Create: `snapshot_test.go`
- Modify: `metrics.go:64-85,261-272`

- [ ] **Step 1: Write failing canonical ordering and duplicate tests**

```go
package monitor

import (
	"errors"
	"testing"
	"time"
)

func TestSnapshotBuilderSortsFamiliesLabelsAndRejectsDuplicateSeries(t *testing.T) {
	b := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(100, 0), namespace: "app", subsystem: "prod",
		commonLabels: []snapshotLabel{{Name: "instance", Value: "10.0.0.1"}},
		maxBytes: 1 << 20,
	})
	if err := b.AppendScalar("z_total", Counter, 1, []snapshotLabel{{Name: "route", Value: "/z"}}); err != nil { t.Fatal(err) }
	if err := b.AppendScalar("a", Gauge, 2, []snapshotLabel{{Name: "route", Value: "/a"}}); err != nil { t.Fatal(err) }
	if err := b.AppendScalar("a", Gauge, 3, []snapshotLabel{{Name: "route", Value: "/a"}}); !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("duplicate error = %v", err)
	}
	s, err := b.Finish()
	if err != nil { t.Fatal(err) }
	if s.Families[0].Name != "app_prod_a" || s.Families[1].Name != "app_prod_z_total" {
		t.Fatalf("families = %#v", s.Families)
	}
}

func TestSnapshotBuilderRejectsSummaryAndMixedFamilyType(t *testing.T) {
	b := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Now(), namespace: "app", subsystem: "prod", maxBytes: 1 << 20})
	if err := b.AppendScalar("latency", Summary, 1, nil); !errors.Is(err, ErrUnsupportedSummary) { t.Fatal(err) }
	if err := b.AppendScalar("value", Counter, 1, nil); err != nil { t.Fatal(err) }
	if err := b.AppendScalar("value", Gauge, 1, []snapshotLabel{{Name: "kind", Value: "other"}}); !errors.Is(err, ErrMetricTypeConflict) { t.Fatal(err) }
}
```

- [ ] **Step 2: Run tests and verify the snapshot types are missing**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^TestSnapshotBuilder'`

Expected: FAIL with undefined snapshot builder symbols.

- [ ] **Step 3: Add compact snapshot types and append contract**

Create `snapshot.go` with these core types:

```go
package monitor

import (
	"errors"
	"sort"
	"time"

	dto "github.com/prometheus/client_model/go"
)

var ErrDuplicateSeries = errors.New("duplicate metric series")
var ErrMetricTypeConflict = errors.New("metric family type conflict")
var ErrUnsupportedSummary = errors.New("summary requires structured collector")
var ErrSnapshotLimit = errors.New("snapshot byte limit reached")

// SnapshotLabel is declared in validation.go. Keep internal call sites compact
// without leaking an unexported type through the public interface.
type snapshotLabel = SnapshotLabel

type snapshotSample struct {
	Value float64
	LabelStart uint32
	LabelCount uint16
	Histogram *dto.Histogram
}
type snapshotFamily struct {
	Name string
	MetricType MetricType
	SampleStart uint32
	SampleCount uint32
}
type snapshot struct {
	CapturedAt time.Time
	CommonLabels []snapshotLabel
	Families []snapshotFamily
	Samples []snapshotSample
	Labels []snapshotLabel
	EstimatedBytes int64
	textPayload []byte
	gzipPayload []byte
}

type snapshotBuildConfig struct {
	capturedAt time.Time
	namespace string
	subsystem string
	commonLabels []SnapshotLabel
	maxBytes int64
}

type SnapshotAppender interface {
	AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error
	AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error
}

type SnapshotCollector interface {
	Name() string
	CollectTo(SnapshotAppender) error
}

// Package built-ins use this only when the appender is the SDK snapshotBuilder.
// It avoids one temporary []SnapshotLabel allocation per labeled series.
type snapshotPairAppender interface {
	appendScalarPairs(name string, metricType MetricType, value float64, labelPairs []string) error
}
```

Implement `snapshotBuilder` with:

- one family map keyed by fully qualified name;
- immutable copied labels;
- a deep copy of structured Histogram DTO input before publication, so a custom
  `SnapshotCollector` cannot mutate a published snapshot through a retained
  pointer;
- sorted labels before hashing;
- a fixed set of common-label names copied from `snapshotBuildConfig`, used to
  reject any business/custom-collector label collision before append;
- metric and label grammar validation on every legacy/custom append;
- rejection of `__name__`, `_instance_`, `instance`, `_target_`, `le`, and
  `quantile` as ordinary sample labels (`le` is added only by Histogram
  encoders);
- `map[uint64]seriesRef` for the common one-entry-per-hash case plus a lazily
  allocated `map[uint64][]seriesRef` only for genuine hash collisions; exact
  label comparison is mandatory in both paths, avoiding one tiny slice
  allocation per normal series;
- family-type conflict detection;
- incremental `EstimatedBytes` checks before every slice growth;
- deterministic family and sample sorting in `Finish`.

The duplicate hash must include final metric name plus common and per-sample
labels. Exact label comparison is mandatory before returning
`ErrDuplicateSeries`.

`newSnapshotBuilder` copies `snapshotBuildConfig.commonLabels`, validates the
final name with `fullyQualifiedMetricName`, and implements the interface using
the exported `[]SnapshotLabel` signatures exactly. `Finish` returns
`(*snapshot, error)` and refuses further appends after its first call.
`appendScalarPairs` validates the already even key/value slice, appends label
headers directly into the builder's flat label storage, sorts only that appended
range in place, and stores no reference to the collector slice.

- [ ] **Step 4: Add manager snapshot collection and legacy adaptation**

Add:

```go
func (m *managerImpl) buildSnapshot(ctx context.Context) (*snapshot, error)
```

It copies the collector slice under `m.mutex.RLock`, releases the lock, captures
one `time.Now()`, and visits collectors sequentially. Use `CollectTo` when
implemented; otherwise call `Collect()`, convert each map to sorted
`[]snapshotLabel`, append, then drop the temporary slice before the next
collector.

Legacy Histogram output is accepted only after grouping a complete `_sum`,
`_count`, and cumulative `_bucket{le=...}` family whose `+Inf` equals `_count`.
Legacy `Summary` returns `ErrUnsupportedSummary`.

Keep `Manager.GetMetrics()` and the existing `Collector` interface unchanged.
Do not make external custom collectors implement the fast path.

- [ ] **Step 5: Add legacy static collector tests**

Append this table-driven coverage to `snapshot_test.go`:

```go
type staticCollector struct { name string; metrics []Metric }
func (c staticCollector) Name() string { return c.name }
func (c staticCollector) Collect() []Metric { return append([]Metric(nil), c.metrics...) }

func newSnapshotOnlyManager(t *testing.T, collectors ...Collector) *managerImpl {
	t.Helper()
	mgr, err := NewManager(Config{Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1"})
	if err != nil { t.Fatal(err) }
	for _, collector := range collectors { mgr.RegisterCollector(collector) }
	return mgr.(*managerImpl)
}

func TestBuildSnapshotAdaptsLegacyScalars(t *testing.T) {
	m := newSnapshotOnlyManager(t, staticCollector{name: "legacy", metrics: []Metric{
		{Name: "requests_total", Value: 3, Labels: map[string]string{"route": "/v1"}, MetricType: Counter},
		{Name: "temperature", Value: 21.5, Labels: map[string]string{"room": "lab"}, MetricType: Gauge},
	}})
	s, err := m.buildSnapshot(context.Background())
	if err != nil { t.Fatal(err) }
	if len(s.Families) != 2 || len(s.Samples) != 2 { t.Fatalf("snapshot=%+v", s) }
}

func TestBuildSnapshotAdaptsCompleteLegacyHistogram(t *testing.T) {
	labels := map[string]string{"route": "/v1"}
	m := newSnapshotOnlyManager(t, staticCollector{name: "legacy", metrics: []Metric{
		{Name: "latency_sum", Value: 3.5, Labels: maps.Clone(labels), MetricType: Histogram},
		{Name: "latency_count", Value: 2, Labels: maps.Clone(labels), MetricType: Histogram},
		{Name: "latency_bucket", Value: 1, Labels: map[string]string{"route": "/v1", "le": "1"}, MetricType: Histogram},
		{Name: "latency_bucket", Value: 1, Labels: map[string]string{"route": "/v1", "le": "2"}, MetricType: Histogram},
		{Name: "latency_bucket", Value: 2, Labels: map[string]string{"route": "/v1", "le": "+Inf"}, MetricType: Histogram},
	}})
	s, err := m.buildSnapshot(context.Background())
	if err != nil { t.Fatal(err) }
	if len(s.Families) != 1 || s.Samples[0].Histogram.GetSampleCount() != 2 { t.Fatalf("snapshot=%+v", s) }
}

func TestBuildSnapshotRejectsMalformedLegacyHistogram(t *testing.T) {
	m := newSnapshotOnlyManager(t, staticCollector{name: "legacy", metrics: []Metric{
		{Name: "latency_sum", Value: 1, MetricType: Histogram},
		{Name: "latency_count", Value: 1, MetricType: Histogram},
		{Name: "latency_bucket", Value: 1, Labels: map[string]string{"le": "1"}, MetricType: Histogram},
	}})
	if _, err := m.buildSnapshot(context.Background()); !errors.Is(err, ErrMalformedHistogram) { t.Fatalf("err=%v", err) }
}

func TestBuildSnapshotRejectsDuplicateCollectorsAndCancellation(t *testing.T) {
	metric := Metric{Name: "value", Value: 1, MetricType: Gauge}
	m := newSnapshotOnlyManager(t,
		staticCollector{name: "one", metrics: []Metric{metric}},
		staticCollector{name: "two", metrics: []Metric{metric}},
	)
	if _, err := m.buildSnapshot(context.Background()); !errors.Is(err, ErrDuplicateSeries) { t.Fatalf("err=%v", err) }
	ctx, cancel := context.WithCancel(context.Background()); cancel()
	if _, err := m.buildSnapshot(ctx); !errors.Is(err, context.Canceled) { t.Fatalf("err=%v", err) }
}
```

Define `ErrMalformedHistogram` alongside the other snapshot errors. Import
`context` and `maps` in `snapshot_test.go`. The adapter parses `le` with
`strconv.ParseFloat`, accepts only finite strictly increasing bounds plus one
`+Inf`, requires non-negative integer cumulative counts, and checks that the
final `+Inf` equals `_count` before appending one structured DTO Histogram.

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(SnapshotBuilder|BuildSnapshot|LegacyHistogram)'`

Expected: PASS.

- [ ] **Step 6: Commit canonical snapshots**

```bash
git add snapshot.go snapshot_test.go metrics.go
git commit -m "feat: add canonical metric snapshots"
```

### Task 5: Add Allocation-Efficient Built-in Collector Paths

**Files:**
- Create: `snapshot_collectors_test.go`
- Modify: `collectors.go:35-340`
- Modify: `system_metrics.go:13-136`
- Modify: `benchmark_test.go:1-43`

- [ ] **Step 1: Write failing fast-path equivalence tests**

```go
package monitor

import (
	"reflect"
	"testing"
	"time"
)

func TestLabeledCounterCollectToMatchesLegacyCollect(t *testing.T) {
	c := NewLabeledCounterCollector("test", nil)
	c.SetTTL(0)
	c.Inc("requests_total", "method", "GET", "status", "200")
	c.Set("temperature", 21.5, "room", "lab")
	b := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Unix(1, 0), namespace: "app", subsystem: "test", maxBytes: 1 << 20})
	if err := c.CollectTo(b); err != nil { t.Fatal(err) }
	s, err := b.Finish()
	if err != nil { t.Fatal(err) }
	got := snapshotToLegacyMetrics(s)
	want := c.Collect()
	normalizeMetricOrder(got)
	normalizeMetricOrder(want)
	if !reflect.DeepEqual(got, want) { t.Fatalf("got %#v want %#v", got, want) }
}

func TestCounterAndSystemCollectorsImplementSnapshotCollector(t *testing.T) {
	for _, c := range []Collector{NewCounterCollector("counter", nil), NewSystemMetricsCollector(nil)} {
		if _, ok := c.(SnapshotCollector); !ok { t.Fatalf("%T lacks SnapshotCollector", c) }
	}
}

func snapshotToLegacyMetrics(s *snapshot) []Metric {
	metrics := make([]Metric, 0, len(s.Samples))
	for _, family := range s.Families {
		for i := int(family.SampleStart); i < int(family.SampleStart+family.SampleCount); i++ {
			sample := s.Samples[i]
			labels := make(map[string]string, int(sample.LabelCount))
			start := int(sample.LabelStart)
			for _, label := range s.Labels[start:start+int(sample.LabelCount)] { labels[label.Name] = label.Value }
			metrics = append(metrics, Metric{Name: strings.TrimPrefix(family.Name, "app_test_"), Value: sample.Value, Labels: labels, MetricType: family.MetricType, Timestamp: s.CapturedAt})
		}
	}
	return metrics
}

func normalizeMetricOrder(metrics []Metric) {
	for i := range metrics { metrics[i].Timestamp = time.Time{} }
	sort.Slice(metrics, func(i, j int) bool {
		if metrics[i].Name != metrics[j].Name { return metrics[i].Name < metrics[j].Name }
		return fmt.Sprint(metrics[i].Labels) < fmt.Sprint(metrics[j].Labels)
	})
}
```

Add `fmt`, `sort`, and `strings` to `snapshot_collectors_test.go` imports.

- [ ] **Step 2: Run and verify missing `CollectTo` methods**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(LabeledCounterCollectTo|CounterAndSystemCollectors)'`

Expected: FAIL because built-in collectors do not implement `SnapshotCollector`.

- [ ] **Step 3: Implement direct scalar append for counter collectors**

Add to `CounterCollector`:

```go
func (c *CounterCollector) CollectTo(app SnapshotAppender) error {
	c.mutex.RLock()
	for name, entry := range c.counters {
		if err := app.AppendScalar(name, c.types[name], float64(entry.value.Load()), nil); err != nil {
			c.mutex.RUnlock(); return err
		}
	}
	c.mutex.RUnlock()
	return nil
}
```

Add to `LabeledCounterCollector` without calling `labelsToMap`:

```go
func (c *LabeledCounterCollector) CollectTo(app SnapshotAppender) error {
	c.mutex.RLock()
	valueCount := c.seriesCount
	fast, hasPairFastPath := app.(snapshotPairAppender)
	for _, hashes := range c.values {
		for _, bucket := range hashes {
			for _, entry := range bucket {
				var err error
				if hasPairFastPath {
					err = fast.appendScalarPairs(entry.metricName, MetricType(entry.metricType.Load()), entry.getValue(), entry.labelPairs)
				} else {
					labels := make([]SnapshotLabel, 0, len(entry.labelPairs)/2)
					for i := 0; i < len(entry.labelPairs); i += 2 { labels = append(labels, SnapshotLabel{Name: entry.labelPairs[i], Value: entry.labelPairs[i+1]}) }
					err = app.AppendScalar(entry.metricName, MetricType(entry.metricType.Load()), entry.getValue(), labels)
				}
				if err != nil { c.mutex.RUnlock(); return err }
			}
		}
	}
	c.mutex.RUnlock()
	c.maybeCleanup(time.Now(), valueCount)
	return nil
}
```

Extract the existing post-collection TTL/MaxSeries decision into
`maybeCleanup(now, valueCount)` so both `Collect` and `CollectTo` preserve the
same cleanup timing.

- [ ] **Step 4: Implement system collection through one append callback**

Refactor `SystemMetricsCollector` to one internal method:

```go
type systemSampleAppender func(name string, value float64, metricType MetricType) error

func (s *SystemMetricsCollector) collectTo(appendSample systemSampleAppender) error {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	for _, sample := range []struct{name string; value float64; metricType MetricType}{
		{"memory_alloc_bytes", float64(ms.Alloc), Gauge},
		{"memory_sys_bytes", float64(ms.Sys), Gauge},
		{"memory_heap_alloc_bytes", float64(ms.HeapAlloc), Gauge},
		{"memory_heap_inuse_bytes", float64(ms.HeapInuse), Gauge},
		{"memory_heap_sys_bytes", float64(ms.HeapSys), Gauge},
		{"memory_stack_inuse_bytes", float64(ms.StackInuse), Gauge},
		{"memory_stack_sys_bytes", float64(ms.StackSys), Gauge},
		{"goroutines_num", float64(runtime.NumGoroutine()), Gauge},
		{"gc_runs_total", float64(ms.NumGC), Counter},
		{"gc_pause_total_ns", float64(ms.PauseTotalNs), Counter},
	} {
		if err := appendSample(sample.name, sample.value, sample.metricType); err != nil { return err }
	}
	if rss := getProcessRSS(); rss > 0 { if err := appendSample("memory_rss_bytes", float64(rss), Gauge); err != nil { return err } }
	if fds := getOpenFileDescriptors(); fds > 0 { if err := appendSample("file_descriptors_num", float64(fds), Gauge); err != nil { return err } }
	return nil
}

func (s *SystemMetricsCollector) CollectTo(app SnapshotAppender) error {
	return s.collectTo(func(name string, value float64, metricType MetricType) error {
		return app.AppendScalar(name, metricType, value, nil)
	})
}
```

Rewrite legacy `Collect` to append `Metric` values through the same callback.

- [ ] **Step 5: Add a 100,000-series fast-path benchmark**

Append to `benchmark_test.go`:

```go
func BenchmarkLabeledCounterCollectTo100000Series(b *testing.B) {
	c := NewLabeledCounterCollector("bench", nil)
	c.SetTTL(0)
	for i := 0; i < 100_000; i++ { c.Inc("requests_total", "route", "/v1/"+strconv.Itoa(i), "status", "200") }
	b.ReportAllocs(); b.ResetTimer()
	for i := 0; i < b.N; i++ {
		builder := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Now(), namespace: "bench", subsystem: "test", maxBytes: 128 << 20})
		if err := c.CollectTo(builder); err != nil { b.Fatal(err) }
		if _, err := builder.Finish(); err != nil { b.Fatal(err) }
	}
}
```

- [ ] **Step 6: Run behavior tests and record the initial benchmark**

Run: `gofmt -w collectors.go system_metrics.go snapshot_collectors_test.go benchmark_test.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(LabeledCounterCollectTo|CounterAndSystemCollectors)'`

Run: `GOCACHE=/tmp/monitor-gocache-bench go test -run '^$' -bench 'BenchmarkLabeledCounter(Collect1000Series|CollectTo100000Series)' -benchmem -count=3`

Expected: tests PASS; benchmark output is saved in the task notes for final
before/after comparison.

- [ ] **Step 7: Commit the fast path**

```bash
git add collectors.go system_metrics.go snapshot_collectors_test.go benchmark_test.go
git commit -m "perf: add collector snapshot fast path"
```

### Task 6: Replace Histogram State with the Official Implementation

**Files:**
- Create: `histogram_collector.go`
- Create: `histogram_collector_test.go`
- Modify: `collectors.go:433-550,666-698`
- Modify: `benchmark_test.go:45-54`
- Modify: `go.mod`
- Modify: `go.sum`

- [ ] **Step 1: Write failing concurrency and registration-isolation tests**

```go
package monitor

import (
	"sync"
	"testing"
	"time"
)

func TestOfficialHistogramSnapshotIsConsistentDuringObserve(t *testing.T) {
	h := NewHistogramCollector("histograms", nil)
	h.RegisterHistogram("latency", []float64{1, 2, 5})
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() { defer wg.Done(); for i := 0; i < 10_000; i++ { h.Observe("latency", float64(i%10)) } }()
	}
	b := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Now(), namespace: "app", subsystem: "test", maxBytes: 8 << 20})
	if err := h.CollectTo(b); err != nil { t.Fatal(err) }
	wg.Wait()
	s, err := b.Finish()
	if err != nil { t.Fatal(err) }
	assertHistogramSnapshotValid(t, s, "app_test_latency")
}

func TestHistogramCollectorDoesNotRegisterGlobally(t *testing.T) {
	before, err := prometheus.DefaultGatherer.Gather()
	if err != nil { t.Fatal(err) }
	h := NewHistogramCollector("histograms", nil)
	h.Observe("sdk_private_histogram", 1)
	after, err := prometheus.DefaultGatherer.Gather()
	if err != nil { t.Fatal(err) }
	if metricFamilyNames(before)["sdk_private_histogram"] || metricFamilyNames(after)["sdk_private_histogram"] {
		t.Fatal("internal histogram leaked into default registry")
	}
}

func assertHistogramSnapshotValid(t *testing.T, s *snapshot, familyName string) {
	t.Helper()
	for _, family := range s.Families {
		if family.Name != familyName { continue }
		if family.SampleCount != 1 { t.Fatalf("sample count=%d", family.SampleCount) }
		histogram := s.Samples[family.SampleStart].Histogram
		if histogram == nil { t.Fatal("nil histogram") }
		infinityBucket := histogram.GetSampleCount() // Encoders use this exact value for +Inf.
		var previous uint64
		for _, bucket := range histogram.Bucket {
			if bucket.GetCumulativeCount() < previous || bucket.GetCumulativeCount() > infinityBucket {
				t.Fatalf("invalid cumulative bucket: %v", bucket)
			}
			previous = bucket.GetCumulativeCount()
		}
		return
	}
	t.Fatalf("family %q not found", familyName)
}

func metricFamilyNames(families []*dto.MetricFamily) map[string]bool {
	out := make(map[string]bool, len(families))
	for _, family := range families { out[family.GetName()] = true }
	return out
}
```

Import `client_model/go` as `dto` and `client_golang/prometheus` in
`histogram_collector_test.go`.

- [ ] **Step 2: Add the official Histogram dependency without discarding current version updates**

Run:

```bash
GOMODCACHE=/tmp/monitor-modcache go get github.com/prometheus/client_golang@v1.23.2
```

Expected: `client_golang` is available for the failing test. Do not run
`go mod tidy` yet and do not stage `go.mod` or `go.sum`; later tasks first add
the production imports for `client_model`, `common`, and `x/sync`. Review the
diff and preserve the existing user-owned dependency version bumps.

- [ ] **Step 3: Run the tests and verify they fail against the old Histogram**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^Test(OfficialHistogram|HistogramCollectorDoesNotRegister)'`

Expected: FAIL because `HistogramCollector` does not implement `CollectTo` and
does not use the official DTO implementation.

- [ ] **Step 4: Implement the unregistered official Histogram wrapper**

Move Histogram code out of `collectors.go` into `histogram_collector.go`:

```go
package monitor

import (
	"sort"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
)

type histogramEntry struct { metric prometheus.Histogram; reservation seriesReservation }

type HistogramCollector struct {
	BaseCollector
	histograms map[string]*histogramEntry
	mutex sync.RWMutex
	limiter *seriesLimiter
}

func (h *HistogramCollector) newEntry(name string, buckets []float64) (*histogramEntry, error) {
	if err := validateMetricName(name); err != nil { return nil, err }
	reservation := seriesReservation{}
	var err error
	if h.limiter != nil { reservation, err = h.limiter.reserve(name, nil); if err != nil { return nil, err } }
	metric := prometheus.NewHistogram(prometheus.HistogramOpts{Name: name, Help: name, Buckets: append([]float64(nil), buckets...)})
	return &histogramEntry{metric: metric, reservation: reservation}, nil
}

func (h *HistogramCollector) CollectTo(app SnapshotAppender) error {
	h.mutex.RLock()
	names := make([]string, 0, len(h.histograms))
	for name := range h.histograms { names = append(names, name) }
	sort.Strings(names)
	for _, name := range names {
		metric := &dto.Metric{}
		if err := h.histograms[name].metric.Write(metric); err != nil { h.mutex.RUnlock(); return err }
		if err := app.AppendHistogram(name, metric.Histogram, nil); err != nil { h.mutex.RUnlock(); return err }
	}
	h.mutex.RUnlock()
	return nil
}
```

`Observe` retains the double-checked map lookup. Default creation uses
`defaultHistogramBuckets`; `RegisterHistogram` validates strictly increasing
finite buckets, sorts a copy, replaces the entry, and releases the replaced
entry's reservation. Legacy `Collect()` calls `Write` and emits `_sum`, `_count`,
finite cumulative buckets, and an explicit `+Inf` bucket equal to SampleCount.

- [ ] **Step 5: Add true multi-writer benchmarks**

```go
func benchmarkHistogramObserveWriters(b *testing.B, writers int) {
	h := NewHistogramCollector("bench", nil)
	h.RegisterHistogram("latency", []float64{1, 2, 5, 10, 20, 50, 100})
	b.ReportAllocs(); b.ResetTimer()
	var wg sync.WaitGroup
	for worker := 0; worker < writers; worker++ {
		wg.Add(1)
		go func(offset int) { defer wg.Done(); for i := offset; i < b.N; i += writers { h.Observe("latency", float64(i%200)) } }(worker)
	}
	wg.Wait()
}

func BenchmarkHistogramObserveWriters1(b *testing.B) { benchmarkHistogramObserveWriters(b, 1) }
func BenchmarkHistogramObserveWriters2(b *testing.B) { benchmarkHistogramObserveWriters(b, 2) }
func BenchmarkHistogramObserveWriters4(b *testing.B) { benchmarkHistogramObserveWriters(b, 4) }
func BenchmarkHistogramObserveWriters8(b *testing.B) { benchmarkHistogramObserveWriters(b, 8) }
func BenchmarkHistogramObserveWriters16(b *testing.B) { benchmarkHistogramObserveWriters(b, 16) }
```

- [ ] **Step 6: Verify behavior, races, and zero allocations**

Run: `gofmt -w histogram_collector.go histogram_collector_test.go collectors.go benchmark_test.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(Histogram|OfficialHistogram)'`

Run: `GOCACHE=/tmp/monitor-gocache-race go test -race ./... -run 'TestOfficialHistogramSnapshotIsConsistentDuringObserve'`

Run: `GOCACHE=/tmp/monitor-gocache-bench go test -run '^$' -bench '^BenchmarkHistogramObserve(Writers(1|2|4|8|16)|Existing)$' -benchmem -count=3`

Expected: all tests PASS; every Observe benchmark reports `0 B/op` and
`0 allocs/op`.

- [ ] **Step 7: Commit Histogram replacement and only feature dependency hunks**

```bash
git add histogram_collector.go histogram_collector_test.go collectors.go benchmark_test.go
git commit -m "feat: use official Prometheus histograms"
```

Leave `go.mod` and `go.sum` unstaged for the index-only dependency commit in
Task 12. Review the staged diff before committing; it must contain no dependency
metadata.

### Task 7: Add the Singleflight Snapshot Cache and GC Lifecycle

**Files:**
- Create: `snapshot_cache.go`
- Create: `snapshot_cache_test.go`
- Modify: `metrics.go:97-115,156-174`

- [ ] **Step 1: Write failing cache hit, cancellation, expiry, and retirement tests**

```go
package monitor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSnapshotCacheCoalescesConcurrentBuilds(t *testing.T) {
	var builds atomic.Int64
	cache := newSnapshotCache(time.Second, func(context.Context) (*snapshot, error) {
		builds.Add(1); time.Sleep(10 * time.Millisecond)
		return &snapshot{CapturedAt: time.Now(), textPayload: []byte("ok")}, nil
	})
	defer cache.Close()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ { wg.Add(1); go func() { defer wg.Done(); if _, err := cache.Get(context.Background(), cachePull); err != nil { t.Error(err) } }() }
	wg.Wait()
	if builds.Load() != 1 { t.Fatalf("builds=%d", builds.Load()) }
}

func TestSnapshotCacheExpiryClearsPublishedSnapshot(t *testing.T) {
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) { return &snapshot{CapturedAt: time.Now()}, nil })
	defer cache.Close()
	s, err := cache.Get(context.Background(), cachePull)
	if err != nil { t.Fatal(err) }
	cache.expire(s.generation)
	if cache.current.Load() != nil { t.Fatal("expired snapshot retained") }
}

func TestSnapshotCacheUsesOneSecondFreshnessBoundary(t *testing.T) {
	now := time.Unix(100, 0)
	var builds atomic.Int64
	cache := newSnapshotCache(time.Second, func(context.Context) (*snapshot, error) {
		builds.Add(1); return &snapshot{CapturedAt: now}, nil
	})
	cache.now = func() time.Time { return now }
	defer cache.Close()
	first, err := cache.Get(context.Background(), cachePull); if err != nil { t.Fatal(err) }
	now = now.Add(time.Second - time.Nanosecond)
	second, err := cache.Get(context.Background(), cachePull); if err != nil { t.Fatal(err) }
	if first != second || builds.Load() != 1 { t.Fatalf("fresh cache missed: builds=%d", builds.Load()) }
	now = now.Add(time.Nanosecond)
	third, err := cache.Get(context.Background(), cachePull); if err != nil { t.Fatal(err) }
	if third == second || builds.Load() != 2 { t.Fatalf("expired cache hit: builds=%d", builds.Load()) }
}

func TestSnapshotCacheRejectsThirdRetainedPayloadGeneration(t *testing.T) {
	cache := newSnapshotCache(time.Second, nil)
	defer cache.Close()
	first, err := cache.publish(&snapshot{textPayload: []byte("first")})
	if err != nil { t.Fatal(err) }
	_, releaseFirst, err := cache.acquirePayload(first, false)
	if err != nil { t.Fatal(err) }
	second, err := cache.publish(&snapshot{textPayload: []byte("second")})
	if err != nil { t.Fatal(err) }
	_, releaseSecond, err := cache.acquirePayload(second, false)
	if err != nil { t.Fatal(err) }
	if _, err := cache.publish(&snapshot{textPayload: []byte("third")}); !errors.Is(err, ErrRetiredPayloadBusy) { t.Fatalf("err=%v", err) }
	releaseFirst()
	if _, err := cache.publish(&snapshot{textPayload: []byte("third")}); err != nil { t.Fatal(err) }
	releaseSecond()
}
```

- [ ] **Step 2: Verify the cache tests fail for undefined symbols**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^TestSnapshotCache'`

Expected: FAIL because the cache does not exist.

- [ ] **Step 3: Add the singleflight dependency**

Run:

```bash
GOMODCACHE=/tmp/monitor-modcache go get golang.org/x/sync@v0.22.0
```

Expected: `x/sync/singleflight` is available. Keep `go.mod` and `go.sum`
unstaged until Task 12.

- [ ] **Step 4: Implement singleflight publication and explicit expiry**

Create `snapshot_cache.go` with:

```go
package monitor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
)

var ErrRetiredPayloadBusy = errors.New("retired exporter payload is still in use")

type snapshotPublishError struct { snapshot *snapshot; cause error }
func (e *snapshotPublishError) Error() string { return e.cause.Error() }
func (e *snapshotPublishError) Unwrap() error { return e.cause }

type cacheConsumer uint8
const (cachePush cacheConsumer = iota; cachePull; cacheConsumerCount)
type cacheResult uint8
const (cacheHit cacheResult = iota; cacheMiss; cacheResultCount)

type cachedSnapshot struct {
	*snapshot
	generation uint64
	expiresAt time.Time
	activePayloads atomic.Int32
	retired bool // guarded by snapshotCache.mu
}

type snapshotCache struct {
	ttl time.Duration
	build func(context.Context) (*snapshot, error)
	group singleflight.Group
	current atomic.Pointer[cachedSnapshot]
	mu sync.Mutex
	retiredGenerations int
	timer *time.Timer
	nextGeneration atomic.Uint64
	ctx context.Context
	cancel context.CancelFunc
	now func() time.Time
	onRequest func(cacheConsumer, cacheResult)
	buildGate sync.RWMutex
	builds sync.WaitGroup
	closed bool // guarded by buildGate
}
```

Implement these exact signatures:

```go
func (c *snapshotCache) Get(ctx context.Context, consumer cacheConsumer) (*cachedSnapshot, error)
func (c *snapshotCache) publish(s *snapshot) (*cachedSnapshot, error)
func (c *snapshotCache) expire(generation uint64)
func (c *snapshotCache) AcquirePayload(ctx context.Context, gzip bool) ([]byte, func(), error)
func (c *snapshotCache) acquirePayload(s *cachedSnapshot, gzip bool) ([]byte, func(), error)
func (c *snapshotCache) Close()
```

`Get` treats a current entry as a hit only when
`c.now().Before(current.expiresAt)`. On miss, use
`singleflight.DoChan("snapshot", ...)` and select between the caller context and
the shared result. The shared build uses `cache.ctx`; after `build` returns it
calls `publish`. Publication assigns a monotonic generation and an explicit
`expiresAt`, then resets one expiry timer. `expire(generation)` uses
compare-and-swap so an old timer cannot clear a newer snapshot.

The function passed to `DoChan` takes `buildGate.RLock`, returns
`context.Canceled` if `closed`, otherwise calls `builds.Add(1)` before releasing
the gate and defers `builds.Done`. `Close` takes `buildGate.Lock`, sets `closed`,
cancels the cache context, releases the gate, and then waits on `builds`. This
prevents a `WaitGroup.Add` racing after shutdown has begun.

Invoke `onRequest(consumer, cacheHit)` exactly once for a fresh atomic-pointer
hit and `onRequest(consumer, cacheMiss)` exactly once before waiting on a build.
The callback must be fixed-cardinality and non-blocking; it is nil in Task 7
tests and wired to `internalMetrics` in Task 11.

If a completed build cannot publish only because of
`ErrRetiredPayloadBusy`, return `&snapshotPublishError{snapshot: built,
cause: ErrRetiredPayloadBusy}`. Pull observes it as a 503 through `errors.Is`.
Task 10 extracts the immutable snapshot and sends it through Remote Write
without caching, then drops all references after the write.

Both `publish` and `acquirePayload` hold `cache.mu`. Acquisition succeeds only
if the supplied entry is still `current` and unexpired, increments
`activePayloads`, returns the chosen byte slice plus an idempotent release
closure, and never copies the payload bytes. `AcquirePayload` calls
`Get(ctx, cachePull)`, then
`acquirePayload`; if expiry wins that race, it retries once through `Get`.

When publication or expiry removes a current entry with active responses, mark
that entry retired and increment `retiredGenerations`. The release closure
decrements the entry count and, on its final release, decrements
`retiredGenerations` under `cache.mu`. Before publication, calculate the number
of retained old generations as `retiredGenerations` plus one when the current
entry has active responses. Return `ErrRetiredPayloadBusy` if adding the new
current generation would make the total exceed two. The cache stores no pointer
to retired snapshots; only active release closures may retain them.

`Close` stops the timer, cancels shared builds, and clears the current pointer.
It waits only for cache-owned work; HTTP request shutdown is owned by the server
task. `Close` is idempotent and does not retain retired payload objects.

- [ ] **Step 5: Verify cancellation does not cancel a shared build**

Add a test where one caller cancels while a second caller waits; assert the
first gets `context.Canceled`, the second receives the snapshot, and the build
counter remains one.

```go
func TestSnapshotCacheCallerCancellationDoesNotCancelSharedBuild(t *testing.T) {
	release := make(chan struct{})
	cache := newSnapshotCache(time.Second, func(context.Context) (*snapshot, error) { <-release; return &snapshot{CapturedAt: time.Now()}, nil })
	defer cache.Close()
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := cache.Get(ctx, cachePull); first <- err }()
	second := make(chan error, 1)
	go func() { _, err := cache.Get(context.Background(), cachePush); second <- err }()
	cancel(); close(release)
	if !errors.Is(<-first, context.Canceled) { t.Fatal("first caller did not cancel") }
	if err := <-second; err != nil { t.Fatal(err) }
}
```

- [ ] **Step 6: Run tests and race detector**

Run: `gofmt -w snapshot_cache.go snapshot_cache_test.go metrics.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^TestSnapshotCache'`

Run: `GOCACHE=/tmp/monitor-gocache-race go test -race ./... -run '^TestSnapshotCache'`

Expected: PASS with no races.

- [ ] **Step 7: Commit cache coordination**

```bash
git add snapshot_cache.go snapshot_cache_test.go metrics.go
git commit -m "feat: cache shared metric snapshots"
```

### Task 8: Encode Standard Prometheus Text and Gzip Once Per Snapshot

**Files:**
- Create: `exposition.go`
- Create: `exposition_test.go`
- Modify: `go.mod`
- Modify: `go.sum`

- [ ] **Step 1: Write failing protocol, escaping, and byte-limit tests**

```go
package monitor

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
)

func TestEncodeExpositionParsesAndPreservesLabels(t *testing.T) {
	b := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(1, 0), namespace: "app", subsystem: "prod", maxBytes: 1 << 20,
		commonLabels: []snapshotLabel{{Name: "_instance_", Value: "10.0.0.1"}, {Name: "instance", Value: "10.0.0.1"}, {Name: "_target_", Value: "svc"}},
	})
	if err := b.AppendScalar("requests_total", Counter, 3, []snapshotLabel{{Name: "route", Value: "/v1\nquoted\""}}); err != nil { t.Fatal(err) }
	s, err := b.Finish()
	if err != nil { t.Fatal(err) }
	if err := encodeExposition(s, 1<<20); err != nil { t.Fatal(err) }
	parser := expfmt.TextParser{}
	families, err := parser.TextToMetricFamilies(bytes.NewReader(s.textPayload))
	if err != nil { t.Fatal(err) }
	mf := families["app_prod_requests_total"]
	if mf == nil || len(mf.Metric) != 1 || labelValue(mf.Metric[0], "route") != "/v1\nquoted\"" { t.Fatalf("family=%v", mf) }
	if strings.Contains(string(s.textPayload), "__name__=") { t.Fatal("__name__ emitted as ordinary label") }
	zr, err := gzip.NewReader(bytes.NewReader(s.gzipPayload))
	if err != nil { t.Fatal(err) }
	uncompressed, err := io.ReadAll(zr)
	if err != nil { t.Fatal(err) }
	if !bytes.Equal(uncompressed, s.textPayload) { t.Fatal("gzip payload mismatch") }
}

func TestEncodeExpositionRejectsActualPayloadOverBudget(t *testing.T) {
	s := &snapshot{Families: []snapshotFamily{{Name: "large", MetricType: Gauge, SampleCount: 1}}, Samples: []snapshotSample{{Value: 1, LabelCount: 1}}, Labels: []snapshotLabel{{Name: "value", Value: strings.Repeat("x", 4096)}}}
	if err := encodeExposition(s, 128); !errors.Is(err, ErrSnapshotLimit) { t.Fatalf("err=%v", err) }
	if s.textPayload != nil || s.gzipPayload != nil { t.Fatal("failed payload retained") }
}

func TestEncodeExpositionPreservesSpecialFloatValues(t *testing.T) {
	b := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Unix(1, 0), namespace: "app", subsystem: "prod", maxBytes: 1 << 20})
	for name, value := range map[string]float64{"nan": math.NaN(), "positive": math.Inf(1), "negative": math.Inf(-1)} {
		if err := b.AppendScalar(name, Gauge, value, nil); err != nil { t.Fatal(err) }
	}
	s, err := b.Finish(); if err != nil { t.Fatal(err) }
	if err := encodeExposition(s, 1<<20); err != nil { t.Fatal(err) }
	families, err := (&expfmt.TextParser{}).TextToMetricFamilies(bytes.NewReader(s.textPayload)); if err != nil { t.Fatal(err) }
	if !math.IsNaN(families["app_prod_nan"].Metric[0].GetGauge().GetValue()) ||
		!math.IsInf(families["app_prod_positive"].Metric[0].GetGauge().GetValue(), 1) ||
		!math.IsInf(families["app_prod_negative"].Metric[0].GetGauge().GetValue(), -1) { t.Fatal("special values changed") }
}

func labelValue(metric *dto.Metric, name string) string {
	for _, label := range metric.Label {
		if label.GetName() == name { return label.GetValue() }
	}
	return ""
}

func assertDTOHistogram(t *testing.T, histogram *dto.Histogram, wantCount uint64, wantSum float64, wantBuckets map[float64]uint64) {
	t.Helper()
	if histogram == nil { t.Fatal("nil histogram") }
	if histogram.GetSampleCount() != wantCount || histogram.GetSampleSum() != wantSum {
		t.Fatalf("count/sum=%d/%g want=%d/%g", histogram.GetSampleCount(), histogram.GetSampleSum(), wantCount, wantSum)
	}
	got := make(map[float64]uint64, len(histogram.Bucket))
	for _, bucket := range histogram.Bucket { got[bucket.GetUpperBound()] = bucket.GetCumulativeCount() }
	if !reflect.DeepEqual(got, wantBuckets) { t.Fatalf("buckets=%v want=%v", got, wantBuckets) }
}
```

Import `math`, `reflect`, and `client_model/go` as `dto` in
`exposition_test.go`.

- [ ] **Step 2: Run and verify the exposition encoder is missing**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^TestEncodeExposition'`

Expected: FAIL because `encodeExposition` is undefined.

- [ ] **Step 3: Add the standard exposition dependency**

Run:

```bash
GOMODCACHE=/tmp/monitor-modcache go get github.com/prometheus/common@v0.70.0
```

Expected: `prometheus/common/expfmt` is available. Keep `go.mod` and `go.sum`
unstaged until Task 12.

- [ ] **Step 4: Implement size-accounted standard encoding**

Create `exposition.go`:

```go
package monitor

import (
	"bytes"
	"compress/gzip"
	"fmt"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"google.golang.org/protobuf/proto"
)

type boundedBuffer struct { bytes.Buffer; max int64 }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if int64(b.Len()+len(p)) > b.max { return 0, ErrSnapshotLimit }
	return b.Buffer.Write(p)
}

func encodeExposition(s *snapshot, maxBytes int64) error {
	remaining := maxBytes - s.EstimatedBytes
	if remaining <= 0 { return ErrSnapshotLimit }
	text := &boundedBuffer{max: remaining}
	enc := expfmt.NewEncoder(text, expfmt.NewFormat(expfmt.TypeTextPlain))
	for i := range s.Families {
		family, err := snapshotFamilyDTO(s, i)
		if err != nil { return err }
		if err := enc.Encode(family); err != nil { return err }
	}
	if closer, ok := enc.(expfmt.Closer); ok { if err := closer.Close(); err != nil { return err } }
	remaining -= int64(text.Len())
	if remaining <= 0 { return ErrSnapshotLimit }
	compressed := &boundedBuffer{max: remaining}
	zw := gzip.NewWriter(compressed)
	if _, err := zw.Write(text.Bytes()); err != nil { return err }
	if err := zw.Close(); err != nil { return err }
	// Transfer buffer ownership to the immutable snapshot; do not duplicate the
	// potentially large payloads with append-to-nil copies.
	s.textPayload = text.Bytes()
	s.gzipPayload = compressed.Bytes()
	return nil
}

func snapshotFamilyDTO(s *snapshot, familyIndex int) (*dto.MetricFamily, error) {
	family := s.Families[familyIndex]
	metricType, err := dtoType(family.MetricType)
	if err != nil { return nil, err }
	out := &dto.MetricFamily{Name: proto.String(family.Name), Type: metricType.Enum(), Help: proto.String(family.Name)}
	for i := family.SampleStart; i < family.SampleStart+family.SampleCount; i++ {
		sample := s.Samples[i]
		metric := &dto.Metric{Label: dtoLabels(s, sample)}
		switch family.MetricType {
		case Counter: metric.Counter = &dto.Counter{Value: proto.Float64(sample.Value)}
		case Gauge: metric.Gauge = &dto.Gauge{Value: proto.Float64(sample.Value)}
		case Histogram: metric.Histogram = sample.Histogram
		default: return nil, fmt.Errorf("unsupported metric type %d", family.MetricType)
		}
		out.Metric = append(out.Metric, metric)
	}
	return out, nil
}

func dtoType(metricType MetricType) (dto.MetricType, error) {
	switch metricType {
	case Counter:
		return dto.MetricType_COUNTER, nil
	case Gauge:
		return dto.MetricType_GAUGE, nil
	case Histogram:
		return dto.MetricType_HISTOGRAM, nil
	default:
		return 0, fmt.Errorf("unsupported metric type %d", metricType)
	}
}

func dtoLabels(s *snapshot, sample snapshotSample) []*dto.LabelPair {
	labels := make([]*dto.LabelPair, 0, len(s.CommonLabels)+int(sample.LabelCount))
	appendLabel := func(label SnapshotLabel) {
		if label.Name == "__name__" { return }
		labels = append(labels, &dto.LabelPair{Name: proto.String(label.Name), Value: proto.String(label.Value)})
	}
	for _, label := range s.CommonLabels { appendLabel(label) }
	start := int(sample.LabelStart)
	for _, label := range s.Labels[start:start+int(sample.LabelCount)] { appendLabel(label) }
	sort.Slice(labels, func(i, j int) bool { return labels[i].GetName() < labels[j].GetName() })
	return labels
}
```

Add `sort` to the imports. Clear both payload fields before encoding and on
every error path. Do not pool buffers larger than 1 MiB.

- [ ] **Step 5: Verify scalar and official Histogram round trips**

Add a test that observes an official Histogram, builds a snapshot, encodes it,
parses text, and asserts `_count`, `_sum`, finite buckets, and `+Inf` values.

```go
func TestEncodeOfficialHistogramRoundTrip(t *testing.T) {
	h := NewHistogramCollector("histograms", nil)
	h.RegisterHistogram("latency", []float64{1, 2})
	h.Observe("latency", .5); h.Observe("latency", 3)
	b := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Now(), namespace: "app", subsystem: "prod", maxBytes: 1 << 20})
	if err := h.CollectTo(b); err != nil { t.Fatal(err) }
	s, err := b.Finish(); if err != nil { t.Fatal(err) }
	if err := encodeExposition(s, 1<<20); err != nil { t.Fatal(err) }
	families, err := (&expfmt.TextParser{}).TextToMetricFamilies(bytes.NewReader(s.textPayload)); if err != nil { t.Fatal(err) }
	assertDTOHistogram(t, families["app_prod_latency"].Metric[0].Histogram, 2, 3.5, map[float64]uint64{1: 1, 2: 1})
}
```

- [ ] **Step 6: Run protocol tests**

Run: `gofmt -w exposition.go exposition_test.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'TestEncode(Exposition|OfficialHistogram)'`

Expected: PASS.

- [ ] **Step 7: Commit exposition encoding**

```bash
git add exposition.go exposition_test.go
git commit -m "feat: encode Prometheus exposition snapshots"
```

Leave `go.mod` and `go.sum` unstaged for Task 12.

### Task 9: Serve and Stop the Optional HTTP Exporter

**Files:**
- Create: `exporter.go`
- Create: `exporter_test.go`
- Modify: `metrics.go:97-259`
- Modify: `factory.go:171-260`

- [ ] **Step 1: Write failing default-off, live-server, concurrency, and bind tests**

```go
package monitor

import (
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestManagerWithoutExporterStartsNoHTTPServer(t *testing.T) {
	mgr, err := NewManager(Config{Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1"})
	if err != nil { t.Fatal(err) }
	impl := mgr.(*managerImpl)
	if err := mgr.Start(); err != nil { t.Fatal(err) }
	defer mgr.Stop()
	if impl.exporter != nil { t.Fatal("exporter started by default") }
}

func TestExporterServesMetricsAndRejectsFifthConcurrentRequest(t *testing.T) {
	mgr := newStartedExporterManager(t, PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", MaxConcurrentScrapes: 4})
	defer mgr.Stop()
	impl := mgr.(*managerImpl)
	block := make(chan struct{})
	impl.exporter.beforeWrite = func() { <-block }
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ { wg.Add(1); go func() { defer wg.Done(); resp, err := http.Get(impl.exporter.URL()); if err == nil { resp.Body.Close() } }() }
	waitForInFlight(t, impl.exporter, 4)
	resp, err := http.Get(impl.exporter.URL())
	if err != nil { t.Fatal(err) }
	if resp.StatusCode != http.StatusServiceUnavailable { t.Fatalf("status=%d", resp.StatusCode) }
	resp.Body.Close(); close(block); wg.Wait()
}

func TestExporterBindFailureMakesStartFail(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0"); if err != nil { t.Fatal(err) }
	defer listener.Close()
	mgr, err := NewManager(Config{Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1", PrometheusExporter: &PrometheusExporterConfig{ListenAddress: listener.Addr().String()}})
	if err != nil { t.Fatal(err) }
	if err := mgr.Start(); err == nil { t.Fatal("Start accepted occupied port") }
}

func TestExporterBindFailureMakesInitFailAndAllowsRetry(t *testing.T) {
	Shutdown(); t.Cleanup(Shutdown)
	listener, err := net.Listen("tcp", "127.0.0.1:0"); if err != nil { t.Fatal(err) }
	address := listener.Addr().String()
	cfg := Config{Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1", PrometheusExporter: &PrometheusExporterConfig{ListenAddress: address}}
	if err := Init(cfg); err == nil { t.Fatal("Init accepted occupied port") }
	listener.Close()
	if err := Init(cfg); err != nil { t.Fatalf("retry after bind release: %v", err) }
}

func newStartedExporterManager(t *testing.T, cfg PrometheusExporterConfig) Manager {
	t.Helper()
	mgr, err := NewManager(Config{
		Namespace: "app", Subsystem: "test", ServiceName: "svc",
		InstanceIP: "127.0.0.1", PrometheusExporter: &cfg,
	})
	if err != nil { t.Fatal(err) }
	if err := mgr.Start(); err != nil { t.Fatal(err) }
	return mgr
}

func waitForInFlight(t *testing.T, exporter *exporterServer, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if exporter.inFlight.Load() == want { return }
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("in-flight=%d want=%d", exporter.inFlight.Load(), want)
}
```

- [ ] **Step 2: Run tests and verify exporter fields are missing**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^Test(ManagerWithoutExporter|Exporter)'`

Expected: FAIL because the manager has no exporter lifecycle.

- [ ] **Step 3: Implement the dedicated handler and server state**

Create `exporter.go`:

```go
package monitor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
)

type exporterServer struct {
	config PrometheusExporterConfig
	server *http.Server
	listener net.Listener
	cache *snapshotCache
	semaphore chan struct{}
	listening atomic.Bool
	inFlight atomic.Int64
	lastErr atomic.Pointer[exporterError]
	beforeWrite func()
	onError func(error)
}

type exporterError struct {
	message string
	at time.Time
}

func (e *exporterServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != e.config.Path { http.NotFound(w, r); return }
	if r.Method != http.MethodGet && r.Method != http.MethodHead { w.WriteHeader(http.StatusMethodNotAllowed); return }
	select { case e.semaphore <- struct{}{}: defer func(){ <-e.semaphore }(); default: http.Error(w, "too many concurrent scrapes", http.StatusServiceUnavailable); return }
	e.inFlight.Add(1); defer e.inFlight.Add(-1)
	useGzip := acceptsGzip(r.Header)
	payload, release, err := e.cache.AcquirePayload(r.Context(), useGzip)
	if err != nil { status := http.StatusInternalServerError; if errors.Is(err, ErrSnapshotLimit) || errors.Is(err, ErrRetiredPayloadBusy) { status = http.StatusServiceUnavailable }; http.Error(w, err.Error(), status); return }
	defer release()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if useGzip { w.Header().Set("Content-Encoding", "gzip") }
	if r.Method == http.MethodHead { w.Header().Set("Content-Length", strconv.Itoa(len(payload))); return }
	if e.beforeWrite != nil { e.beforeWrite() }
	_, _ = w.Write(payload)
}

func (e *exporterServer) URL() string {
	return "http://" + e.listener.Addr().String() + e.config.Path
}

func (e *exporterServer) recordFailure(err error) {
	if err == nil { return }
	e.listening.Store(false)
	e.lastErr.Store(&exporterError{message: err.Error(), at: time.Now()})
	if e.onError != nil { e.onError(err) }
}

func acceptsGzip(header http.Header) bool {
	value := header.Get("Accept-Encoding")
	wildcard := false
	for _, item := range strings.Split(value, ",") {
		parts := strings.Split(strings.TrimSpace(item), ";")
		encoding := strings.TrimSpace(parts[0])
		q := 1.0
		for _, parameter := range parts[1:] {
			key, raw, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(key, "q") {
				parsed, err := strconv.ParseFloat(raw, 64)
				if err != nil { q = 0 } else { q = parsed }
			}
		}
		if strings.EqualFold(encoding, "gzip") { return q > 0 }
		if encoding == "*" && q > 0 { wildcard = true }
	}
	return wildcard
}
```

Add `strconv`, `strings`, and `time` to `exporter.go` imports. Unit-test
`acceptsGzip` with `gzip`, `gzip;q=0`, `br, *;q=0.5`, and an invalid q-value.

Add these lifecycle fields to `managerImpl`:

```go
exporter *exporterServer
snapshotCache *snapshotCache
stopOnce sync.Once
```

`snapshotCache` and `exporter` remain nil when `exporterConfig` is nil.

Implement `startExporter` with its own `ServeMux`, synchronous `net.Listen`,
the configured HTTP timeouts, and a goroutine that calls `recordFailure` for an
unexpected Serve error. Its cache build callback calls `buildSnapshot`, then
`encodeExposition` with `MaxSnapshotBytes`, returning no partially encoded
snapshot on error. `stopExporter` calls `Shutdown` with `ShutdownTimeout`, then
`Close`, clears cache references, and treats `http.ErrServerClosed` as normal.

- [ ] **Step 4: Restructure manager Start/Stop without changing default behavior**

Remove the early return at `metrics.go:202`. Split startup into independent
helpers:

```go
func (m *managerImpl) Start() error {
	if m.exporterConfig != nil { if err := m.startExporter(); err != nil { return err } }
	if m.getClient() != nil { m.startRemoteWriteLoop() }
	if m.dnsCfg.enabled && m.targetHost != "" && net.ParseIP(m.targetHost) == nil { m.startDNSLoop() }
	return nil
}

func (m *managerImpl) Stop() {
	m.stopOnce.Do(func() {
		m.stopExporter()
		m.cancel()
		m.wg.Wait()
	})
}
```

If exporter startup fails after listener creation, close the listener and cache
before returning. `Init` already calls `Stop` on Start failure.

- [ ] **Step 5: Extend HealthCheck and GetStatus**

Add manager helpers returning:

```go
map[string]interface{}{
	"exporter_enabled": true,
	"exporter_listening": e.listening.Load(),
	"exporter_address": e.listener.Addr().String(),
	"exporter_path": e.config.Path,
	"snapshot_cached": e.cache.current.Load() != nil,
	"stored_series": m.limiter.series.Load(),
	"estimated_store_bytes": m.limiter.bytes.Load(),
}
```

`HealthCheck` returns an error when exporter configuration exists but
`listening` is false. Runtime Serve failure does not cancel manager context or
Remote Write.

- [ ] **Step 6: Run handler, real socket, race, and shutdown tests**

Run: `gofmt -w exporter.go exporter_test.go metrics.go factory.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(ManagerWithoutExporter|Exporter|HealthCheck)'`

Run: `GOCACHE=/tmp/monitor-gocache-race go test -race ./... -run 'Test(Exporter|SnapshotCache)'`

Expected: PASS. If the managed sandbox blocks loopback listeners, rerun the
same commands with approved network permission; do not replace the socket test
with a handler-only assertion.

- [ ] **Step 7: Commit the optional server**

```bash
git add exporter.go exporter_test.go metrics.go factory.go
git commit -m "feat: serve Prometheus metrics over HTTP"
```

### Task 10: Route Remote Write Through Snapshots and Bound Batches

**Files:**
- Create: `remote_write.go`
- Create: `remote_write_test.go`
- Modify: `metrics.go:274-313,682-724`
- Modify: `monitor_test.go:240-333`

- [ ] **Step 1: Write failing batch and label-parity tests**

```go
package monitor

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemoteWriteBatchesSnapshotDeterministically(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	mgr := newSnapshotManagerForTest(t, Config{Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1", RemoteWriteURL: server.URL, PrometheusExporter: &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", RemoteWriteBatchSeries: 2}})
	for i := 0; i < 5; i++ { mgr.collector.Set("value", float64(i), "id", strconv.Itoa(i)) }
	if err := mgr.impl.writeMetrics(); err != nil { t.Fatal(err) }
	if requests.Load() != 3 { t.Fatalf("requests=%d", requests.Load()) }
}

func TestPushOnlyKeepsSingleRequestAndNoSnapshotCache(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1); w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	mgr := newSnapshotManagerForTest(t, Config{
		Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1",
		RemoteWriteURL: server.URL,
	})
	for i := 0; i < 20_001; i++ { mgr.collector.Set("value", float64(i), "id", strconv.Itoa(i)) }
	if mgr.impl.snapshotCache != nil { t.Fatal("push-only created snapshot cache") }
	if err := mgr.impl.writeMetrics(); err != nil { t.Fatal(err) }
	if requests.Load() != 1 { t.Fatalf("push-only requests=%d", requests.Load()) }
}

func TestRemoteWriteAndPullUseIdenticalSDKLabels(t *testing.T) {
	s := buildParitySnapshot(t)
	remote := collectRemoteSeriesForTest(t, s)
	pull := parseTextSeries(t, mustEncodeText(t, s))
	assertNormalizedSeriesEqual(t, normalizeRemoteSeries(remote), pull)
}

func TestRemoteWriteBatchLimitCountsExpandedHistogramSeries(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1); w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	mgr := newRemoteBatchManager(t, server.URL, 2, 0)
	s := buildHistogramSnapshot(t, []float64{1, 2}, []float64{.5, 3})
	if err := mgr.writeSnapshot(context.Background(), s); err != nil { t.Fatal(err) }
	// Two finite buckets + +Inf + sum + count = five Remote Write series.
	if requests.Load() != 3 { t.Fatalf("requests=%d", requests.Load()) }
}

func TestRemoteWriteUsesUncachedSnapshotWhenPullGenerationsAreBusy(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1); w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	mgr := newRemoteBatchManager(t, server.URL, 10, 1)
	cache := mgr.snapshotCache
	first, err := cache.publish(&snapshot{textPayload: []byte("first")}); if err != nil { t.Fatal(err) }
	_, releaseFirst, err := cache.acquirePayload(first, false); if err != nil { t.Fatal(err) }
	second, err := cache.publish(&snapshot{textPayload: []byte("second")}); if err != nil { t.Fatal(err) }
	_, releaseSecond, err := cache.acquirePayload(second, false); if err != nil { t.Fatal(err) }
	cache.expire(second.generation)
	defer releaseFirst(); defer releaseSecond()
	if err := mgr.writeMetrics(); err != nil { t.Fatal(err) }
	if requests.Load() != 1 { t.Fatalf("requests=%d", requests.Load()) }
}
```

Add these test helpers in `remote_write_test.go` so every identifier above is
defined in the same task:

```go
type snapshotTestManager struct {
	impl *managerImpl
	collector *LabeledCounterCollector
}

func newSnapshotManagerForTest(t *testing.T, cfg Config) *snapshotTestManager {
	t.Helper()
	mgr, err := NewManager(cfg)
	if err != nil { t.Fatal(err) }
	collector := NewLabeledCounterCollector("test", nil)
	collector.SetTTL(0)
	mgr.RegisterCollector(collector)
	if err := mgr.Start(); err != nil { t.Fatal(err) }
	t.Cleanup(mgr.Stop)
	return &snapshotTestManager{impl: mgr.(*managerImpl), collector: collector}
}

func newRemoteBatchManager(t *testing.T, url string, batchSize, scalarSeries int) *managerImpl {
	t.Helper()
	mgr := newSnapshotManagerForTest(t, Config{
		Namespace: "app", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1",
		RemoteWriteURL: url,
		PrometheusExporter: &PrometheusExporterConfig{
			ListenAddress: "127.0.0.1:0", RemoteWriteBatchSeries: batchSize,
		},
	})
	for i := 0; i < scalarSeries; i++ {
		mgr.collector.Set("value", float64(i), "id", strconv.Itoa(i))
	}
	return mgr.impl
}

func buildParitySnapshot(t *testing.T) *snapshot {
	t.Helper()
	b := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt: time.Unix(100, 0), namespace: "app", subsystem: "test", maxBytes: 8 << 20,
		commonLabels: []SnapshotLabel{
			{Name: "_instance_", Value: "127.0.0.1"}, {Name: "instance", Value: "127.0.0.1"},
			{Name: "_target_", Value: "svc"}, {Name: "region", Value: "cn"},
		},
	})
	if err := b.AppendScalar("requests_total", Counter, 7, []SnapshotLabel{{Name: "route", Value: "/v1"}}); err != nil { t.Fatal(err) }
	h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "latency", Help: "latency", Buckets: []float64{1, 2}})
	h.Observe(.5); h.Observe(3)
	metric := &dto.Metric{}
	if err := h.Write(metric); err != nil { t.Fatal(err) }
	if err := b.AppendHistogram("latency", metric.Histogram, []SnapshotLabel{{Name: "route", Value: "/v1"}}); err != nil { t.Fatal(err) }
	s, err := b.Finish()
	if err != nil { t.Fatal(err) }
	return s
}

func buildHistogramSnapshot(t *testing.T, buckets, observations []float64) *snapshot {
	t.Helper()
	h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "latency", Help: "latency", Buckets: buckets})
	for _, observation := range observations { h.Observe(observation) }
	metric := &dto.Metric{}
	if err := h.Write(metric); err != nil { t.Fatal(err) }
	b := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Unix(100, 0), namespace: "app", subsystem: "test", maxBytes: 8 << 20})
	if err := b.AppendHistogram("latency", metric.Histogram, nil); err != nil { t.Fatal(err) }
	s, err := b.Finish()
	if err != nil { t.Fatal(err) }
	return s
}

func collectRemoteSeriesForTest(t *testing.T, s *snapshot) []promwrite.TimeSeries {
	t.Helper()
	var out []promwrite.TimeSeries
	if err := rangeRemoteSeries(s, func(series promwrite.TimeSeries) error { out = append(out, series); return nil }); err != nil { t.Fatal(err) }
	return out
}

func mustEncodeText(t *testing.T, s *snapshot) []byte {
	t.Helper()
	if err := encodeExposition(s, 128<<20); err != nil { t.Fatal(err) }
	return s.textPayload
}

func normalizedSeriesKey(name string, labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for key := range labels { keys = append(keys, key) }
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	for _, key := range keys { b.WriteByte(0); b.WriteString(key); b.WriteByte('='); b.WriteString(labels[key]) }
	return b.String()
}

func normalizeRemoteSeries(series []promwrite.TimeSeries) map[string]float64 {
	out := make(map[string]float64, len(series))
	for _, item := range series {
		labels := make(map[string]string, len(item.Labels)-1)
		name := ""
		for _, label := range item.Labels {
			if label.Name == "__name__" { name = label.Value } else { labels[label.Name] = label.Value }
		}
		out[normalizedSeriesKey(name, labels)] = item.Sample.Value
	}
	return out
}

func parseTextSeries(t *testing.T, payload []byte) map[string]float64 {
	t.Helper()
	families, err := (&expfmt.TextParser{}).TextToMetricFamilies(bytes.NewReader(payload))
	if err != nil { t.Fatal(err) }
	out := make(map[string]float64)
	for name, family := range families {
		for _, metric := range family.Metric {
			labels := make(map[string]string, len(metric.Label))
			for _, label := range metric.Label { labels[label.GetName()] = label.GetValue() }
			switch family.GetType() {
			case dto.MetricType_COUNTER:
				out[normalizedSeriesKey(name, labels)] = metric.GetCounter().GetValue()
			case dto.MetricType_GAUGE:
				out[normalizedSeriesKey(name, labels)] = metric.GetGauge().GetValue()
			case dto.MetricType_HISTOGRAM:
				histogram := metric.GetHistogram()
				for _, bucket := range histogram.Bucket {
					bucketLabels := maps.Clone(labels)
					bucketLabels["le"] = strconv.FormatFloat(bucket.GetUpperBound(), 'g', -1, 64)
					out[normalizedSeriesKey(name+"_bucket", bucketLabels)] = float64(bucket.GetCumulativeCount())
				}
				infLabels := maps.Clone(labels); infLabels["le"] = "+Inf"
				out[normalizedSeriesKey(name+"_bucket", infLabels)] = float64(histogram.GetSampleCount())
				out[normalizedSeriesKey(name+"_sum", labels)] = histogram.GetSampleSum()
				out[normalizedSeriesKey(name+"_count", labels)] = float64(histogram.GetSampleCount())
			default:
				t.Fatalf("unexpected family type %s", family.GetType())
			}
		}
	}
	return out
}

func assertNormalizedSeriesEqual(t *testing.T, remote, pull map[string]float64) {
	t.Helper()
	if !reflect.DeepEqual(remote, pull) { t.Fatalf("remote=%#v pull=%#v", remote, pull) }
}
```

Import `bytes`, `context`, `errors`, `maps`, `reflect`, `sort`, `strconv`,
`strings`, `promwrite`, `client_model/go` as `dto`, `client_golang/prometheus`,
and `prometheus/common/expfmt` in addition to the imports shown in the first
test block.

- [ ] **Step 2: Run tests and verify the snapshot write path is missing**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^TestRemoteWrite(Batches|AndPull)'`

Expected: FAIL because Remote Write still calls `GetMetrics` and sends one
request.

- [ ] **Step 3: Implement deterministic snapshot batches**

Create `remote_write.go`:

```go
package monitor

import (
	"context"
	"fmt"

	"github.com/eryajf/promwrite"
)

type remoteWritePartialError struct { Accepted, Total, FailedBatch, FailedStart, FailedEnd int; Err error }
func (e *remoteWritePartialError) Error() string { return fmt.Sprintf("remote write accepted %d/%d series before batch %d range [%d,%d) failed: %v", e.Accepted, e.Total, e.FailedBatch, e.FailedStart, e.FailedEnd, e.Err) }
func (e *remoteWritePartialError) Unwrap() error { return e.Err }

func (m *managerImpl) writeSnapshot(ctx context.Context, s *snapshot) error {
	total := remoteSeriesCount(s)
	if total == 0 { return nil }
	batchSize := total
	if m.exporterConfig != nil { batchSize = m.exporterConfig.RemoteWriteBatchSeries }
	batch := make([]promwrite.TimeSeries, 0, min(batchSize, total))
	accepted, batchIndex := 0, 0
	flush := func() error {
		if len(batch) == 0 { return nil }
		if err := m.sendRemoteWriteBatch(ctx, batch); err != nil {
			return &remoteWritePartialError{Accepted: accepted, Total: total, FailedBatch: batchIndex, FailedStart: accepted, FailedEnd: accepted + len(batch), Err: err}
		}
		accepted += len(batch)
		batchIndex++
		batch = batch[:0]
		return nil
	}
	if err := rangeRemoteSeries(s, func(series promwrite.TimeSeries) error {
		batch = append(batch, series)
		if len(batch) == batchSize { return flush() }
		return nil
	}); err != nil { return err }
	return flush()
}

func (m *managerImpl) sendRemoteWriteBatch(ctx context.Context, series []promwrite.TimeSeries) error {
	client := m.getClient()
	if client == nil { return fmt.Errorf("no remote write client configured") }
	_, err := client.Write(ctx, &promwrite.WriteRequest{TimeSeries: series})
	if err == nil { return nil }
	if !m.refreshDNS(true) { return err }
	client = m.getClient()
	if client == nil { return fmt.Errorf("remote write client unavailable after DNS refresh") }
	_, retryErr := client.Write(ctx, &promwrite.WriteRequest{TimeSeries: series})
	return retryErr
}

func remoteSeriesCount(s *snapshot) int {
	total := 0
	for _, family := range s.Families {
		for i := int(family.SampleStart); i < int(family.SampleStart+family.SampleCount); i++ {
			if family.MetricType == Histogram {
				total += len(s.Samples[i].Histogram.GetBucket()) + 3
			} else {
				total++
			}
		}
	}
	return total
}

func rangeRemoteSeries(s *snapshot, yield func(promwrite.TimeSeries) error) error {
	for _, family := range s.Families {
		for i := int(family.SampleStart); i < int(family.SampleStart+family.SampleCount); i++ {
			sample := s.Samples[i]
			emit := func(name string, value float64, extra *SnapshotLabel) error {
				return yield(promwrite.TimeSeries{
					Labels: remoteLabels(s, sample, name, extra),
					Sample: promwrite.Sample{Time: s.CapturedAt, Value: value},
				})
			}
			switch family.MetricType {
			case Counter, Gauge:
				if err := emit(family.Name, sample.Value, nil); err != nil { return err }
			case Histogram:
				if sample.Histogram == nil { return fmt.Errorf("nil histogram for %s", family.Name) }
				for _, bucket := range sample.Histogram.Bucket {
					le := SnapshotLabel{Name: "le", Value: strconv.FormatFloat(bucket.GetUpperBound(), 'g', -1, 64)}
					if err := emit(family.Name+"_bucket", float64(bucket.GetCumulativeCount()), &le); err != nil { return err }
				}
				inf := SnapshotLabel{Name: "le", Value: "+Inf"}
				if err := emit(family.Name+"_bucket", float64(sample.Histogram.GetSampleCount()), &inf); err != nil { return err }
				if err := emit(family.Name+"_sum", sample.Histogram.GetSampleSum(), nil); err != nil { return err }
				if err := emit(family.Name+"_count", float64(sample.Histogram.GetSampleCount()), nil); err != nil { return err }
			default:
				return fmt.Errorf("unsupported metric type %d", family.MetricType)
			}
		}
	}
	return nil
}

func remoteLabels(s *snapshot, sample snapshotSample, name string, extra *SnapshotLabel) []promwrite.Label {
	labels := make([]promwrite.Label, 0, 1+len(s.CommonLabels)+int(sample.LabelCount)+boolInt(extra != nil))
	labels = append(labels, promwrite.Label{Name: "__name__", Value: name})
	for _, label := range s.CommonLabels { labels = append(labels, promwrite.Label{Name: label.Name, Value: label.Value}) }
	start := int(sample.LabelStart)
	for _, label := range s.Labels[start:start+int(sample.LabelCount)] { labels = append(labels, promwrite.Label{Name: label.Name, Value: label.Value}) }
	if extra != nil { labels = append(labels, promwrite.Label{Name: extra.Name, Value: extra.Value}) }
	sort.Slice(labels, func(i, j int) bool { return labels[i].Name < labels[j].Name })
	return labels
}

func boolInt(value bool) int { if value { return 1 }; return 0 }
```

Add `sort` and `strconv` to the imports. The batch slice is the only flattened
batch retained at once; the complete expanded Remote Write request is never
materialized.

- [ ] **Step 4: Make `writeMetrics` use cache only when exporter is enabled**

```go
func (m *managerImpl) writeMetrics() error {
	if m.getClient() == nil { return fmt.Errorf("no remote write client configured") }
	var s *snapshot
	var err error
	if m.snapshotCache != nil {
		cached, cacheErr := m.snapshotCache.Get(m.ctx, cachePush)
		if cacheErr == nil {
			s = cached.snapshot
		} else {
			var publishErr *snapshotPublishError
			if !errors.As(cacheErr, &publishErr) { return cacheErr }
			s = publishErr.snapshot
		}
	} else { s, err = m.buildSnapshot(m.ctx) }
	if err != nil { return err }
	ctx, cancel := context.WithTimeout(m.ctx, 15*time.Second)
	defer cancel()
	return m.writeSnapshot(ctx, s)
}
```

Delete `convertToTimeSeries` after all callers and its benchmark have migrated.
Keep the existing custom DNS retry semantics inside `sendRemoteWriteBatch`.

- [ ] **Step 5: Test partial failure stops subsequent batches**

```go
func TestRemoteWriteStopsAfterFailedBatch(t *testing.T) {
	var request atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := request.Add(1)
		if n == 2 || n == 3 { http.Error(w, "fail", http.StatusInternalServerError); return }
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	mgr := newRemoteBatchManager(t, server.URL, 2, 5)
	err := mgr.writeMetrics()
	var partial *remoteWritePartialError
	// Request 2 is the failed batch and request 3 is its existing DNS-refresh retry.
	if !errors.As(err, &partial) || partial.Accepted != 2 || partial.FailedStart != 2 || partial.FailedEnd != 4 || request.Load() != 3 {
		t.Fatalf("err=%v requests=%d", err, request.Load())
	}
}
```

- [ ] **Step 6: Run Remote Write and DNS regression tests**

Run: `gofmt -w remote_write.go remote_write_test.go metrics.go monitor_test.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(RemoteWrite|ForceWriteUsesCustomDNSResolver|ConvertToTimeSeries)'`

Expected: new snapshot tests and existing DNS test PASS; obsolete conversion
tests are replaced by label-parity tests.

- [ ] **Step 7: Commit bounded Remote Write**

```bash
git add remote_write.go remote_write_test.go metrics.go monitor_test.go
git commit -m "feat: batch remote write snapshots"
```

### Task 11: Complete Internal Observability and Error Health

**Files:**
- Modify: `internal_metrics.go`
- Create: `internal_metrics_test.go`
- Modify: `snapshot.go`
- Modify: `snapshot_cache.go`
- Modify: `exporter.go`
- Modify: `remote_write.go`
- Modify: `factory.go:186-260`

- [ ] **Step 1: Write failing fixed-cardinality self-metric tests**

```go
package monitor

import (
	"testing"
	"time"
)

func TestInternalMetricsUseOnlyFixedReasonValues(t *testing.T) {
	m := &internalMetrics{}
	m.recordMetricError(errorLabelConflict)
	m.recordMetricError(errorLabelConflict)
	m.recordSnapshotResult(snapshotSuccess, 10*time.Millisecond, 100, 4096)
	b := newSnapshotBuilder(snapshotBuildConfig{capturedAt: time.Now(), namespace: "app", subsystem: "test", maxBytes: 1 << 20})
	if err := m.CollectTo(b); err != nil { t.Fatal(err) }
	s, err := b.Finish(); if err != nil { t.Fatal(err) }
	assertSeriesValue(t, s, "app_test_monitor_metric_errors_total", map[string]string{"reason": "label_conflict"}, 2)
	assertNoUnexpectedInternalLabelValues(t, s)
}

func TestGetStatusReportsExporterFailureWithoutStoppingRemoteWrite(t *testing.T) {
	mgr := newStartedExporterManager(t, PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	defer mgr.Stop()
	impl := mgr.(*managerImpl)
	impl.exporter.recordFailure(errors.New("serve failed"))
	status := impl.status()
	if status["exporter_listening"] != false || status["last_exporter_error"] != "serve failed" { t.Fatalf("status=%v", status) }
	if impl.ctx.Err() != nil { t.Fatal("runtime exporter failure cancelled manager") }
}

func assertSeriesValue(t *testing.T, s *snapshot, familyName string, wantLabels map[string]string, want float64) {
	t.Helper()
	for _, family := range s.Families {
		if family.Name != familyName { continue }
		for i := int(family.SampleStart); i < int(family.SampleStart+family.SampleCount); i++ {
			sample := s.Samples[i]
			gotLabels := make(map[string]string, int(sample.LabelCount))
			start := int(sample.LabelStart)
			for _, label := range s.Labels[start:start+int(sample.LabelCount)] { gotLabels[label.Name] = label.Value }
			if reflect.DeepEqual(gotLabels, wantLabels) {
				if sample.Value != want { t.Fatalf("value=%g want=%g", sample.Value, want) }
				return
			}
		}
	}
	t.Fatalf("series %s%v not found", familyName, wantLabels)
}

func assertNoUnexpectedInternalLabelValues(t *testing.T, s *snapshot) {
	t.Helper()
	allowed := map[string]map[string]bool{
		"reason": {"invalid_name": true, "invalid_labels": true, "label_conflict": true, "non_monotonic_counter": true, "snapshot": true, "series_limit": true},
		"result": {"success": true, "validation_failure": true, "limit_failure": true, "hit": true, "miss": true, "failure": true},
		"consumer": {"push": true, "pull": true},
		"kind": {"canonical": true, "text": true, "gzip": true},
		"code": {"200": true, "404": true, "405": true, "500": true, "503": true},
	}
	for _, label := range s.Labels {
		values, constrained := allowed[label.Name]
		if constrained && !values[label.Value] { t.Fatalf("unexpected %s=%q", label.Name, label.Value) }
	}
}
```

Import `errors` and `reflect` in `internal_metrics_test.go`.

- [ ] **Step 2: Run tests and verify collection/status methods are missing**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run '^Test(InternalMetrics|GetStatusReports)'`

Expected: FAIL because the full internal metrics collector and status delegation
are not implemented.

- [ ] **Step 3: Implement fixed enum self-metrics**

Extend `internalMetrics` with atomic counters/gauges for:

```go
type snapshotResult uint8
const (snapshotSuccess snapshotResult = iota; snapshotValidationFailure; snapshotLimitFailure; snapshotResultCount)
type snapshotByteKind uint8
const (snapshotCanonical snapshotByteKind = iota; snapshotText; snapshotGzip; snapshotByteKindCount)
type exporterCode uint8
const (exporter200 exporterCode = iota; exporter404; exporter405; exporter500; exporter503; exporterCodeCount)
type remoteWriteResult uint8
const (remoteWriteSuccess remoteWriteResult = iota; remoteWriteFailure; remoteWriteResultCount)

type internalMetrics struct {
	metricErrors [metricErrorReasonCount]atomic.Uint64
	droppedSeries atomic.Uint64
	snapshotBuilds [snapshotResultCount]atomic.Uint64
	snapshotDurationNanos atomic.Uint64
	snapshotSeries atomic.Int64
	snapshotBytes [snapshotByteKindCount]atomic.Int64
	cacheRequests [cacheConsumerCount][cacheResultCount]atomic.Uint64
	exporterRequests [exporterCodeCount]atomic.Uint64
	exporterInFlight atomic.Int64
	remoteWriteBatches [remoteWriteResultCount]atomic.Uint64
	remoteWriteBatchSeries atomic.Int64
}

func (m *internalMetrics) recordSnapshotResult(result snapshotResult, duration time.Duration, series int, canonicalBytes int64) {
	if result < snapshotResultCount { m.snapshotBuilds[result].Add(1) }
	m.snapshotDurationNanos.Store(uint64(duration))
	m.snapshotSeries.Store(int64(series))
	m.snapshotBytes[snapshotCanonical].Store(canonicalBytes)
}

func (m *internalMetrics) recordCacheRequest(consumer cacheConsumer, result cacheResult) {
	if consumer < cacheConsumerCount && result < cacheResultCount { m.cacheRequests[consumer][result].Add(1) }
}

func classifySnapshotError(err error) snapshotResult {
	if err == nil { return snapshotSuccess }
	if errors.Is(err, ErrSnapshotLimit) || errors.Is(err, ErrRetiredPayloadBusy) { return snapshotLimitFailure }
	return snapshotValidationFailure
}

func snapshotSeries(s *snapshot) int {
	if s == nil { return 0 }
	return len(s.Samples)
}

func snapshotBytes(s *snapshot) int64 {
	if s == nil { return 0 }
	return s.EstimatedBytes
}
```

Add fixed arrays for snapshot builds, cache requests, exporter status codes, and
Remote Write batch results. Store durations and byte gauges as atomic integer
nanoseconds/bytes. `CollectTo` appends the exact self-metric names from the
design and only fixed label strings returned by enum switch functions.

Register `internalMetrics` as the first collector and exempt its pre-created
series from normal admission. Values changed during a build appear in the next
snapshot.

- [ ] **Step 4: Wire success and error recording once per operation**

Add one recording call at each ownership boundary:

```go
start := time.Now()
s, err := m.buildSnapshot(ctx)
m.internal.recordSnapshotResult(classifySnapshotError(err), time.Since(start), snapshotSeries(s), snapshotBytes(s))
```

After creating the cache, wire
`m.snapshotCache.onRequest = m.internal.recordCacheRequest`. In `ServeHTTP`,
increment/decrement `exporterInFlight` with the request lifetime and record one
fixed `exporterCode` on every return path. In `writeSnapshot`, record one
`remoteWriteSuccess` per accepted batch or one `remoteWriteFailure` after its
terminal retry. Encoding stores actual text/gzip byte lengths through the fixed
`snapshotByteKind` slots.

Do not add per-series logging inside snapshot loops. Existing void API error
logs remain rate-limited. Wrap `ErrorHandler` calls for lifecycle/snapshot
failures with panic recovery and execute them on the control/output path, not
the metric hot path.

- [ ] **Step 5: Delegate global status and health to manager state**

`factory.go` uses:

```go
func HealthCheck() error {
	m := getGlobalManager()
	if m == nil { return fmt.Errorf("monitor system not initialized") }
	if impl, ok := m.(*managerImpl); ok { return impl.healthCheck() }
	return nil
}

func GetStatus() map[string]interface{} {
	m := getGlobalManager()
	if m == nil { return map[string]interface{}{"initialized": false, "error": "monitor system not initialized"} }
	if impl, ok := m.(*managerImpl); ok { return impl.status() }
	return map[string]interface{}{"initialized": true}
}
```

Status copies last error text/time under a lock or immutable atomic pointer; it
does not expose mutable internal pointers.

- [ ] **Step 6: Run observability and regression tests**

Run: `gofmt -w internal_metrics.go internal_metrics_test.go snapshot.go snapshot_cache.go exporter.go remote_write.go factory.go`

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -run 'Test(InternalMetrics|GetStatus|HealthCheck|InitCanRetry)'`

Run: `GOCACHE=/tmp/monitor-gocache-race go test -race ./... -run 'Test(InternalMetrics|GetStatusReports)'`

Expected: PASS with no unbounded reason labels and no races.

- [ ] **Step 7: Commit internal observability**

```bash
git add internal_metrics.go internal_metrics_test.go snapshot.go snapshot_cache.go exporter.go remote_write.go factory.go
git commit -m "feat: expose monitor exporter health"
```

### Task 12: Prove 100K Behavior, Document Usage, and Run Full Verification

**Files:**
- Modify: `benchmark_test.go`
- Create: `exporter_memory_test.go`
- Modify: `README.md`
- Modify: `doc.go`
- Modify: `go.mod`
- Modify: `go.sum`

- [ ] **Step 1: Add final 100K cold/cached/GC benchmarks and tests**

```go
func BenchmarkSnapshot100000Series(b *testing.B) {
	mgr := newBenchmarkManager(b, 100_000)
	b.ReportAllocs(); b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s, err := mgr.buildSnapshot(context.Background()); if err != nil { b.Fatal(err) }
		if err := encodeExposition(s, 128<<20); err != nil { b.Fatal(err) }
	}
}

func BenchmarkCachedExporter100000Series(b *testing.B) {
	h := newBenchmarkExporterHandler(b, 100_000)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	warm := httptest.NewRecorder(); h.ServeHTTP(warm, req)
	b.ReportAllocs(); b.ResetTimer()
	for i := 0; i < b.N; i++ { rr := httptest.NewRecorder(); h.ServeHTTP(rr, req); if rr.Code != http.StatusOK { b.Fatal(rr.Code) } }
}

func TestExpiredSnapshotBecomesUnreachable(t *testing.T) {
	finalized, cache := installExpiredSnapshotFinalizer(t)
	defer cache.Close()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC(); debug.FreeOSMemory(); runtime.Gosched()
		select { case <-finalized: return; default: }
	}
	t.Fatal("expired snapshot remained reachable after repeated forced GC")
}

//go:noinline
func installExpiredSnapshotFinalizer(t *testing.T) (<-chan struct{}, *snapshotCache) {
	t.Helper()
	cache := newSnapshotCache(time.Hour, func(context.Context) (*snapshot, error) { return newLargeTestSnapshot(100_000), nil })
	cached, err := cache.Get(context.Background(), cachePull)
	if err != nil { t.Fatal(err) }
	finalized := make(chan struct{}, 1)
	runtime.SetFinalizer(cached.snapshot, func(*snapshot) { finalized <- struct{}{} })
	cache.expire(cached.generation)
	if cache.current.Load() != nil || cache.retiredGenerations != 0 { t.Fatal("cache retained expired generation") }
	return finalized, cache
}

func TestSnapshotCacheBoundsSlowResponseGenerations(t *testing.T) {
	cache := newSnapshotCache(time.Hour, nil)
	defer cache.Close()
	first, err := cache.publish(&snapshot{textPayload: []byte("first")}); if err != nil { t.Fatal(err) }
	_, releaseFirst, err := cache.acquirePayload(first, false); if err != nil { t.Fatal(err) }
	second, err := cache.publish(&snapshot{textPayload: []byte("second")}); if err != nil { t.Fatal(err) }
	_, releaseSecond, err := cache.acquirePayload(second, false); if err != nil { t.Fatal(err) }
	cache.expire(second.generation)
	if cache.retiredGenerations != 2 { t.Fatalf("retired=%d", cache.retiredGenerations) }
	if _, err := cache.publish(&snapshot{textPayload: []byte("third")}); !errors.Is(err, ErrRetiredPayloadBusy) { t.Fatalf("err=%v", err) }
	releaseFirst()
	if _, err := cache.publish(&snapshot{textPayload: []byte("third")}); err != nil { t.Fatal(err) }
	releaseSecond()
}

func newBenchmarkManager(tb testing.TB, series int) *managerImpl {
	tb.Helper()
	mgr, err := NewManager(Config{Namespace: "bench", Subsystem: "test", ServiceName: "svc", InstanceIP: "127.0.0.1"})
	if err != nil { tb.Fatal(err) }
	collector := NewLabeledCounterCollector("bench", nil)
	collector.SetTTL(0)
	for i := 0; i < series; i++ { collector.Set("requests", float64(i), "id", strconv.Itoa(i)) }
	mgr.RegisterCollector(collector)
	return mgr.(*managerImpl)
}

func newBenchmarkExporterHandler(b *testing.B, series int) http.Handler {
	b.Helper()
	mgr := newBenchmarkManager(b, series)
	cache := newSnapshotCache(time.Second, func(ctx context.Context) (*snapshot, error) {
		s, err := mgr.buildSnapshot(ctx)
		if err != nil { return nil, err }
		if err := encodeExposition(s, 128<<20); err != nil { return nil, err }
		return s, nil
	})
	b.Cleanup(cache.Close)
	return &exporterServer{
		config: PrometheusExporterConfig{Path: "/metrics"}, cache: cache,
		semaphore: make(chan struct{}, 4),
	}
}

func newLargeTestSnapshot(series int) *snapshot {
	s := &snapshot{
		CapturedAt: time.Unix(1, 0),
		Families: []snapshotFamily{{Name: "app_test_value", MetricType: Gauge, SampleCount: uint32(series)}},
		Samples: make([]snapshotSample, series), Labels: make([]SnapshotLabel, series),
	}
	for i := 0; i < series; i++ {
		s.Samples[i] = snapshotSample{Value: float64(i), LabelStart: uint32(i), LabelCount: 1}
		s.Labels[i] = SnapshotLabel{Name: "id", Value: strconv.Itoa(i)}
	}
	return s
}
```

Import `errors`, `runtime/debug`, and `strconv` where needed. Use finalizers only
in the isolated test helper as a reachability probe; production code must not
use finalizers. The structural assertions fail deterministically, while the
five-second repeated-GC loop avoids relying on finalizer scheduling after only
one or two cycles.

- [ ] **Step 2: Add README configuration and scrape examples**

Document this exact SDK configuration:

```go
cfg := monitor.Config{
	Namespace: "myapp", Subsystem: "prod", ServiceName: "api",
	RemoteWriteURL: "http://prometheus:9090/api/v1/write",
	RemoteWriteInterval: 15 * time.Second,
	PrometheusExporter: &monitor.PrometheusExporterConfig{
		ListenAddress: ":9091",
		Path: "/metrics",
	},
}
```

Document this scrape configuration when preserving the SDK `instance` key:

```yaml
scrape_configs:
  - job_name: myapp
    scrape_interval: 15s
    honor_labels: true
    static_configs:
      - targets: ["myapp:9091"]
```

State prominently that Remote Write and scrape must not feed the same logical
backend at the same time. Include effective defaults, 1-second freshness rule,
limits, 503 behavior, checked APIs, status fields, and custom collector fast
path.

- [ ] **Step 3: Update package documentation and dependency metadata**

Add a pull example to `doc.go` while keeping the existing push example. Run:

```bash
GOMODCACHE=/tmp/monitor-modcache go mod tidy
gofmt -w *.go
```

Review `git diff -- go.mod go.sum`; retain current dependency upgrades and ensure
`client_golang`, `client_model`, `common`, and `x/sync` are direct requirements
because production code imports them. `google.golang.org/protobuf` must also be
direct while `exposition.go` imports `proto`. Keep both dependency files
unstaged at this point.

- [ ] **Step 4: Run the full functional and race suite**

Run: `GOCACHE=/tmp/monitor-gocache go test ./... -count=1`

Expected: PASS.

Run: `GOCACHE=/tmp/monitor-gocache-race go test -race ./... -count=1`

Expected: PASS with no race reports.

- [ ] **Step 5: Run performance evidence and enforce the agreed budgets**

Run:

```bash
GOMAXPROCS=8 GOCACHE=/tmp/monitor-gocache-bench go test -run '^$' -bench 'Benchmark(Snapshot100000Series|CachedExporter100000Series|GlobalIncrementCounter|LabeledCounterIncExistingSeries|HistogramObserveWriters)' -benchmem -count=5
```

Record CPU, Go version, median `ns/op`, `B/op`, and `allocs/op` in the commit
message notes or implementation handoff. Required results:

- Counter and labeled Counter existing-series paths: `0 allocs/op` and no more
  than 10% median regression from the recorded baseline.
- Official Histogram Observe: `0 allocs/op` for all writer counts.
- 100K cold snapshot: less than 128 MiB total budget, target no more than
  64 MiB allocations and 200 ms on the recorded host.
- Cached scrape: zero collector calls and zero protocol re-encodes, proven by
  test counters in addition to benchmark timing.

If a target is missed, do not relax it silently. Capture a CPU/heap profile,
identify the allocation or contention site, and revise implementation or design
with the user.

- [ ] **Step 6: Run protocol and source hygiene checks**

Run:

```bash
go vet ./...
git diff --check
git status --short
```

Expected: `go vet` and `git diff --check` exit 0. `git status --short` lists only
intentional feature changes plus any explicitly preserved user-owned dependency
diff that was not staged.

- [ ] **Step 7: Commit documentation and benchmarks**

```bash
git add README.md doc.go benchmark_test.go exporter_memory_test.go
git commit -m "docs: document Prometheus pull exporter"
```

- [ ] **Step 8: Build and stage a feature-only dependency index non-interactively**

Create an alternate module file from the committed baseline, then let `tidy`
evaluate the implemented source tree without modifying the user's working-tree
dependency files:

```bash
git show HEAD:go.mod > /tmp/monitor-feature.mod
git show HEAD:go.sum > /tmp/monitor-feature.sum
GOMODCACHE=/tmp/monitor-modcache go mod tidy -modfile=/tmp/monitor-feature.mod
mod_blob=$(git hash-object -w /tmp/monitor-feature.mod)
sum_blob=$(git hash-object -w /tmp/monitor-feature.sum)
git update-index --cacheinfo 100644,$mod_blob,go.mod
git update-index --cacheinfo 100644,$sum_blob,go.sum
git diff --cached -- go.mod go.sum
```

Expected: the cached diff adds the dependencies required by production imports
and contains none of the version-only changes saved in
`/tmp/monitor-user-deps.patch`. The ordinary `git diff -- go.mod go.sum` still
shows the user's pre-existing version upgrades relative to the staged feature
baseline. If `tidy` upgrades a module solely because the new direct dependency
requires a higher minimum version, that upgrade is feature-owned and remains in
the staged alternate module.

Commit only after that comparison is clean:

```bash
git commit -m "build: add Prometheus exporter dependencies"
```

- [ ] **Step 9: Verify the complete commit range**

Run:

```bash
git log --oneline 070e95f..HEAD
git diff --check 070e95f..HEAD
GOCACHE=/tmp/monitor-gocache go test ./... -count=1
```

Expected: the log shows the focused commits from Tasks 1-12, diff check exits 0,
and the final test run passes. Do not push without an explicit user request.
