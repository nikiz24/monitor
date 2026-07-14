# Prometheus Pull Exporter Design

**Date:** 2026-07-14
**Status:** Ready for user review
**Scope:** `github.com/nikiz24/monitor`

## 1. Context

The SDK currently records metrics in process and periodically sends them through
Prometheus Remote Write. It must additionally support a standard Prometheus HTTP
scrape endpoint while preserving the existing push-only behavior.

The design has four non-negotiable constraints:

1. Existing callers do not enable an HTTP listener by default and keep their
   current API and numeric behavior.
2. Push and pull consume the same canonical snapshot. Business labels, custom
   labels, and SDK-provided labels must not diverge between outputs.
3. The design must remain practical at 100,000 active series and must not create
   unbounded snapshot caches, response caches, request concurrency, or pools.
4. Expired and replaced data must lose all SDK references so the Go garbage
   collector can reclaim it. Active-series cardinality is controlled separately
   because GC cannot reclaim data that is still referenced by the metric store.

## 2. Goals

- Support push-only, pull-only, and push+pull modes through one collection path.
- Keep the HTTP exporter disabled unless explicitly configured.
- Expose Prometheus text format on a configurable address and path.
- Preserve the current metric name prefix and SDK label values in both outputs.
- Coalesce near-simultaneous push and pull collection with a one-second cache.
- Limit HTTP response concurrency while allowing normal Prometheus HA scraping.
- Bound stored-series growth and snapshot memory when the exporter is enabled.
- Preserve existing custom collectors and provide an allocation-efficient fast
  path for high-cardinality collectors.
- Use the official Prometheus Histogram implementation for consistent,
  concurrent histogram snapshots.
- Make configuration, label, custom-collector, and lifecycle errors observable.

## 3. Non-goals

- Hosting TLS, authentication, authorization, or a public internet endpoint.
- Creating Kubernetes Services, ServiceMonitors, PodMonitors, or NetworkPolicies.
- Deduplicating push and pull after they reach a Prometheus-compatible backend.
- Providing a WAL or guaranteed delivery for Remote Write.
- Supporting unlimited cardinality while claiming a deterministic memory bound.
- Changing existing counter values or rejecting legacy decrement operations.
- Adding native histograms, exemplars, or a built-in Summary API in this change.

Push and pull may be enabled together, but operators must not send both paths to
the same logical Prometheus or remote-storage backend. The two ingestion paths
cannot be made transactional or deduplicated inside the SDK.

## 4. Current State and Motivation

`managerImpl.GetMetrics()` already aggregates all registered collectors and is
used by `writeMetrics()`. This provides the correct ownership boundary for a
shared snapshot, but the current representation is expensive at scale:

- The labeled collector allocates one label map per collected series.
- Remote Write creates a second label slice for every series.
- A 1,000-series collection currently allocates about 392 KiB and 2,001 objects.
- Converting 1,000 metrics to Remote Write allocates about 470 KiB and 7,004
  objects.
- Linear extrapolation to 100,000 series is roughly 40 MiB for collection plus
  48 MiB for conversion before protobuf, text, and compression buffers.

Independent push and pull collection could therefore approach 176 MiB of
transient allocation per aligned output cycle. The design removes duplicate
collection and replaces per-series maps in built-in collectors with a compact
append path.

The current Histogram collector also reads `sum`, `count`, and buckets through
independent operations. An Observe concurrent with collection can temporarily
produce `_count != _bucket{le="+Inf"}`. Standard scrape support requires a
consistent histogram snapshot.

## 5. Public Configuration

The existing `Config` receives an optional nested exporter configuration:

```go
type Config struct {
    // Existing fields remain unchanged.

    PrometheusExporter *PrometheusExporterConfig
    ErrorHandler       func(error)
}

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
```

`PrometheusExporter == nil` disables all exporter runtime and resource-profile
behavior:

- no listener;
- no HTTP goroutine;
- no snapshot cache or expiry timer;
- no new safety-profile limits;
- no Remote Write batching change;
- no change to existing push-only collection retention.

Name and label collision validation applies to every mode because duplicate
labels already form invalid Remote Write input. This changes only previously
ambiguous or invalid calls; valid push-only names, labels, values, timing, and
retention remain unchanged.

When `PrometheusExporter` is non-nil, `ListenAddress` is required. Zero values in
the remaining fields select these defaults:

| Setting | Default | Reason |
|---|---:|---|
| `Path` | `/metrics` | Prometheus convention |
| `SnapshotCacheTTL` | `1s` | Bound staleness while coalescing nearby outputs |
| `MaxConcurrentScrapes` | `4` | Prometheus HA plus rollout/manual overlap |
| `MaxStoredSeries` | `1,000,000` | Large emergency CPU/cardinality ceiling |
| `MaxEstimatedStoreBytes` | `256 MiB` | Primary stored-series memory guard |
| `MaxSnapshotBytes` | `128 MiB` | Canonical plus encoded snapshot guard |
| `MaxLabelsPerSeries` | `32` | Prevent pathological label sets |
| `MaxLabelBytesPerSeries` | `16 KiB` | Prevent a few labels bypassing series limits |
| `RemoteWriteBatchSeries` | `10,000` | Bound protobuf/snappy batch memory |
| `ReadHeaderTimeout` | `5s` | Bound slow headers |
| `WriteTimeout` | `10s` | Match common scrape timeout expectations |
| `IdleTimeout` | `60s` | Allow keep-alive without indefinite idle state |
| `ShutdownTimeout` | `10s` | Bound graceful shutdown |

Positive limits may be increased explicitly. Negative values are invalid. An
enabled exporter cannot configure cardinality, storage, snapshot, label, or
concurrency limits as unlimited. The one-million-series value is not a cache
target: it is a final active-store guard. The byte budgets usually trigger
first for large or heavily labeled series.

For scrape intervals below ten seconds, operators should explicitly set:

```text
SnapshotCacheTTL <= scrape_interval / 10
```

The one-second default is appropriate for common 15s, 30s, and 60s scrape
intervals. Increasing it is an explicit freshness trade-off, not the primary
performance mechanism.

## 6. Operating Modes

All modes use the same `SnapshotBuilder` and validation rules.

| Mode | Collection | Snapshot retention |
|---|---|---|
| Push only | Build on Remote Write tick | Release after the write completes |
| Pull only | Build on first scrape after expiry | Cache for one second |
| Push + pull | First consumer builds; the other reuses if within TTL | Cache for one second |

The push-only path deliberately does not retain its snapshot. This preserves
the memory lifetime of existing users when HTTP is not enabled.

## 7. Canonical Snapshot Model

The canonical snapshot groups samples by metric family and stores variable
labels in contiguous storage:

```go
type Snapshot struct {
    CapturedAt time.Time
    Families   []SnapshotFamily
    Labels     []SnapshotLabel

    textPayload []byte
    gzipPayload []byte
}

type SnapshotFamily struct {
    Name        string
    MetricType  MetricType
    SampleStart uint32
    SampleCount uint32
}

type SnapshotSample struct {
    Value      float64
    LabelStart uint32
    LabelCount uint16
}
```

The exact implementation may combine the family and sample arrays, but it must
retain these properties:

- a metric-family name and type are stored once per family;
- common SDK and custom labels are stored once and applied by both encoders;
- per-sample labels are held in a flat slice, not one map per series;
- label order is deterministic;
- the snapshot is immutable after publication;
- all Remote Write samples in a snapshot use `CapturedAt`;
- the pull format omits explicit timestamps and lets Prometheus apply scrape
  time.

The manager publishes the current immutable snapshot through an atomic pointer.
A `singleflight.Group` permits one snapshot build at a time. Concurrent callers
wait for or reuse the same result.

The shared build runs under the manager context, not the first HTTP request
context. A cancelled scrape may stop waiting without cancelling a snapshot
needed by another scrape or Remote Write.

## 8. Collector Compatibility and Fast Path

The existing public interface remains valid:

```go
type Collector interface {
    Collect() []Metric
    Name() string
}
```

An optional append-oriented interface is added for allocation-sensitive
collectors:

```go
type SnapshotCollector interface {
    Name() string
    CollectTo(SnapshotAppender) error
}
```

The manager prefers `SnapshotCollector` and falls back to `Collector`.

- Built-in counter, labeled-counter, system, and Histogram collectors use the
  fast path.
- Existing custom collectors continue to work without source changes.
- Legacy `Collect() []Metric` output is validated and normalized sequentially,
  then its temporary slice is released before the next collector.
- A legacy custom collector can allocate arbitrary memory inside its own
  `Collect()` method before the SDK sees the result. Deterministic allocation
  control for custom collectors therefore requires the new bounded append
  interface. This trust boundary is documented.

Custom structured Summary output is unsupported through the flat legacy
`Metric` shape. A custom collector that needs Summary support must use a future
structured metric-family interface. Returning `MetricType == Summary` while
the exporter is enabled fails snapshot validation rather than emitting an
invalid family.

A legacy custom Histogram is accepted only when it provides one complete,
standard family: `_sum`, `_count`, and cumulative `_bucket` samples with exactly
one `le` label on each bucket and a `+Inf` bucket equal to `_count`. Malformed or
partial flat Histogram output fails the snapshot. Built-in histograms do not use
this adapter; they use the official structured implementation directly.

## 9. Metric Names and Labels

The canonical fully qualified metric name remains:

```text
{namespace}_{subsystem}_{metric_name}
```

Remote Write represents that name in the special `__name__` label. Prometheus
text exposition represents it as the sample name, not as a label in braces.

The remaining SDK label values are identical in both outputs:

- `_instance_ = Config.InstanceIP`
- `instance = Config.InstanceIP`
- `_target_ = Config.ServiceName`
- all `Config.CustomLabels`
- all metric-specific labels

Prometheus may add or transform target labels after scraping. In particular,
with the default `honor_labels: false`, Prometheus renames an exporter-provided
`instance` to `exported_instance` and adds its target `instance`. Operators who
need the SDK `instance` key preserved in storage must configure
`honor_labels: true`. This server-side behavior does not change the raw SDK
output.

The SDK does not add new labels for `Version`, `BuildCommit`, or `BuildTime` as
part of this change because doing so would change existing series identity.

### 9.1 Validation and Collision Rules

Reserved names are:

```text
__name__, _instance_, instance, _target_, le, quantile
```

`le` is only produced by Histogram encoding. `quantile` is reserved for future
Summary support.

Validation is strict:

- `Init()` fails if `CustomLabels` conflicts with SDK-reserved labels.
- A metric call fails validation if it repeats a label key within one call.
- A metric call fails validation if a business label conflicts with a reserved
  or custom label.
- Invalid metric names, label names, or non-UTF-8 values are errors.
- Two collectors producing the same fully qualified name and identical label
  set are an error.
- One metric family appearing with multiple types in one snapshot is an error.
- No precedence or last-value-wins behavior is allowed.

The traditional Prometheus-compatible metric and label name grammar is used so
the same snapshot is accepted by both Remote Write and text consumers.

## 10. Error Propagation

Existing metric APIs retain their signatures. New checked variants return
validation errors synchronously, for example:

```go
TryIncrementLabeledCounter(name string, labels ...string) error
TrySetLabeledCounter(name string, value float64, labels ...string) error
TryAddCounter(name string, delta int64) error
```

Existing void APIs call the same validation implementation:

- invalid new series are not created;
- a bounded, rate-limited error is logged;
- `monitor_metric_errors_total{reason="..."}` is incremented;
- no panic is raised;
- valid existing series remain available.

`ErrorHandler`, when configured, is used for lifecycle and snapshot/output
failures. It is not invoked synchronously on every hot-path metric error because
arbitrary callback latency must not affect application request handling.

Custom-collector validation errors fail the entire snapshot:

- pull returns HTTP 500;
- Remote Write sends nothing from that snapshot;
- no partial family is served;
- an expired previous snapshot is not served as an undocumented fallback.

Resource saturation uses HTTP 503, including concurrent-scrape rejection and
snapshot-limit exhaustion.

## 11. Counter and Gauge Compatibility

This change does not add automatic Counter-to-Gauge type conversion.

- Existing numeric behavior remains unchanged.
- Existing `MetricType` behavior remains the source of HTTP type metadata.
- Legacy decrement and negative-add operations continue to work.
- Checked Counter APIs may reject non-monotonic operations synchronously.
- Legacy non-monotonic Counter calls record a warning/internal error metric but
  do not alter the value or type.

Prometheus stores and queries the sample values independently of `# TYPE`.
Avoiding runtime type changes prevents different process instances from
publishing conflicting metadata for the same family.

## 12. Official Histogram Implementation

`HistogramCollector` stores an unregistered official
`prometheus.Histogram`/`prometheus.Metric` implementation for each histogram.
It does not register with `prometheus.DefaultRegisterer` and therefore cannot
collide with an application's Prometheus registry.

The official implementation uses hot/cold count buffers:

- Observe atomically updates the current hot buffer and allocates nothing.
- Snapshot switches the hot buffer, waits for in-flight updates to complete,
  and reads a consistent cold buffer.
- New observations proceed against the new hot buffer during snapshotting.
- Bucket, count, and sum state is internally consistent.
- The two bucket buffers are reused.

Snapshot building calls `Write(*dto.Metric)`, validates the result, and appends
it to the canonical family. Both push and pull then consume that same family.

The implementation must benchmark one shared Histogram under 1, 2, 4, 8, and
16 concurrent writers, as well as writers distributed across Histogram
instances. Required invariants are:

```text
Observe allocations == 0
sample_count == +Inf bucket
buckets are cumulative and monotonic
concurrent Observe and snapshot pass the race detector
```

## 13. Stored-Series Admission and Cleanup

The one-million-series limit controls active SDK storage, not the one-second
snapshot cache.

New built-in series are charged once at admission using this fixed conservative
estimate:

```text
estimated bytes = 256
                + len(metric name)
                + sum(32 + len(label name) + len(label value))
```

The 256-byte base charge covers the series object and conservative map/slice
overhead. The 32-byte label charge covers two Go string headers before counting
their data. `MaxLabelsPerSeries` and `MaxLabelBytesPerSeries` count the full
exported ordinary label set: SDK labels, custom labels, and business labels;
`__name__` remains the metric identifier and is excluded. Existing series
updates do not charge again. Delete, TTL cleanup, and explicit collector removal
return the exact charge recorded at admission.

At 80% of either stored-series or estimated-byte capacity, a new-series slow
path triggers an expired-series scan. At a hard limit:

1. expired series are synchronously removed;
2. their storage charges are returned;
3. admission is retried;
4. if capacity is still exhausted, the new series is rejected;
5. existing series continue to update;
6. `monitor_dropped_series_total{reason="series_limit"}` is incremented.

Unexpired old series are not evicted by the new global safety guard. They may be
low-frequency counters or long-lived gauges, and silently evicting them would
reset or interrupt established monitoring. The existing explicit
`SetMaxSeries()` LRU semantics remain unchanged for compatibility, but the new
global guard does not perform an O(N log N) full sort during normal admission.

The current 60-minute labeled-series TTL remains unchanged. Cleanup occurs on
collection and when admission approaches a limit. Replaced or deleted entries
must be removed from all maps and slices so GC can reclaim their names and label
strings.

## 14. Snapshot Memory and GC

`MaxSnapshotBytes` accounts for the canonical estimate and actual encoded
payloads. The builder checks incrementally before growing large buffers; the
encoder verifies actual final sizes before publication.

The cache keeps at most one current snapshot. A resettable expiry timer clears
the atomic pointer after `SnapshotCacheTTL`, even when no later request arrives.
On replacement or shutdown, the manager also clears the pointer.

An HTTP request copies only the selected payload slice into a local variable and
drops its `Snapshot` reference before writing. Therefore a slow client retains
only the response payload, not the canonical families and both encodings.
`MaxConcurrentScrapes` and `WriteTimeout` bound the number and lifetime of such
old payload references.

Each encoded payload generation has an active-response reference count. The
cache permits one current generation and at most one retired generation still
referenced by responses. If a retired generation is still active when another
cache replacement would create a third retained generation, the new pull
request receives 503 rather than retaining another payload. A Remote Write tick
may still build, send, and immediately release an uncached snapshot. This keeps
slow clients from multiplying cached payload memory by the number of one-second
generations.

Buffer reuse is limited by capacity. Buffers larger than a small fixed reuse
threshold are not returned to a global `sync.Pool`; they become unreachable and
are left to GC. There is no snapshot history, per-Accept-header cache map, or
unbounded queue.

For 100,000 ordinary series, the implementation target is:

- one canonical snapshot plus text/gzip payloads, not duplicate push/pull
  snapshots;
- approximately 20-40 MiB retained by a current snapshot, depending on labels;
- no more than 128 MiB for all current snapshot state;
- at most one current and one response-referenced retired encoded generation;
- Remote Write temporary memory bounded to one 10,000-series batch;
- no retained expired snapshot after two forced GC cycles in tests.

The figures are targets to verify, not guarantees for arbitrary label lengths.
The configured byte and label limits provide the actual guards.

## 15. HTTP Exporter

The exporter owns a dedicated `http.Server` and `http.ServeMux`; it never uses
`http.DefaultServeMux`.

Startup behavior:

1. validate exporter and label configuration;
2. synchronously call `net.Listen`;
3. return an error from `Init()` for invalid addresses, permission failures, or
   port conflicts;
4. start the server goroutine only after the listener succeeds.

The endpoint supports GET and HEAD. Other methods return 405. The first four
requests acquire HTTP response slots; additional requests receive 503 without
starting collection.

All accepted concurrent requests share the singleflight snapshot build. Once a
snapshot is available, they concurrently read the same immutable payload.

The first version serves standard Prometheus text format
`text/plain; version=0.0.4; charset=utf-8` and gzip when requested. It keeps only
fixed identity and gzip payload slots. Encoding uses `client_model` metric
families and `prometheus/common/expfmt`; label and value escaping is not
hand-written.

Runtime server failures:

- normal `http.ErrServerClosed` during shutdown is ignored;
- unexpected Serve errors mark the exporter unhealthy, update status, log, and
  invoke `ErrorHandler`;
- Remote Write and the business process continue running;
- `HealthCheck()` returns an error while an enabled exporter is not listening.

Shutdown behavior:

1. stop accepting new scrape requests;
2. gracefully wait up to `ShutdownTimeout` for active responses;
3. force-close remaining connections;
4. clear cached snapshot references and stop the expiry timer;
5. cancel and wait for Remote Write/DNS goroutines.

The exporter never chooses a replacement port automatically.

## 16. Remote Write

Remote Write reads the canonical snapshot and applies the same metric names and
labels as pull. It adds `__name__` as required by the Remote Write protocol.
Labels are sorted deterministically.

When the exporter safety profile is active, series are sent in deterministic
batches of 10,000 by default. Batches are sent sequentially to keep protobuf and
snappy memory bounded. Each failed batch uses the existing DNS-refresh retry
once. If it still fails, subsequent batches are not sent and the cycle reports:

- accepted batch and series counts;
- the failed batch index and series range;
- the terminal error.

Earlier accepted batches cannot be rolled back. Remote Write is not
transactional, even as one large request, so partial delivery is an explicit
best-effort property. The next interval builds and sends a new complete
snapshot. No unbounded retry queue or WAL is introduced.

## 17. Internal Observability

Low-cardinality SDK self-metrics are appended without recursively using public
metric registration:

```text
monitor_snapshot_builds_total{result}
monitor_snapshot_build_duration_seconds
monitor_snapshot_series
monitor_snapshot_bytes{kind="canonical|text|gzip"}
monitor_snapshot_cache_requests_total{consumer="push|pull",result="hit|miss"}
monitor_exporter_requests_total{code}
monitor_exporter_requests_in_flight
monitor_metric_errors_total{reason}
monitor_dropped_series_total{reason}
monitor_remote_write_batches_total{result}
monitor_remote_write_batch_series
```

All reason and result labels use fixed enumerations. Self-metrics generated while
building a snapshot appear in the next snapshot, avoiding recursive mutation of
the snapshot being constructed.

Self-metric series are pre-created from a fixed enumeration and reserve their
small storage charge at initialization. They are not subject to normal
new-series admission, so the SDK can still report why business-series admission
is failing at a hard limit.

`GetStatus()` adds:

```text
exporter_enabled
exporter_listening
exporter_address
exporter_path
snapshot_cached
snapshot_age
stored_series
estimated_store_bytes
last_exporter_error
last_exporter_error_time
```

## 18. Test Strategy

### 18.1 Compatibility

- Existing initialization with `PrometheusExporter == nil` starts no listener.
- Push-only output values, names, labels, and public API calls remain unchanged.
- Shutdown and reinitialization retain current behavior.
- Existing custom collectors continue through the legacy adapter.

### 18.2 Protocol and Labels

- Parse emitted text with `expfmt.TextParser`.
- Verify Counter, Gauge, official Histogram sum/count/buckets, escaping, NaN,
  positive infinity, and negative infinity.
- Compare normalized Remote Write and pull label sets sample by sample.
- Verify `__name__` is a Remote Write special label and not a pull brace label.
- Test custom/system/business label conflicts and duplicate input keys.
- Test duplicate series and mixed family types from custom collectors.
- Verify Summary through the flat legacy interface fails clearly.

### 18.3 Cache and Concurrency

- Use a fake clock to prove one-second hit, expiry, and proactive pointer clear.
- Launch concurrent push and pull consumers and assert exactly one collection.
- Launch four scrapes and assert shared immutable output.
- Assert the fifth concurrent scrape returns 503 without collecting.
- Cancel one waiting request and prove the shared build continues.
- Run all collector and exporter concurrency tests with `go test -race`.

### 18.4 Limits and GC

- Verify 80% cleanup, hard-limit cleanup, reject-new behavior, and continued
  existing-series updates.
- Verify storage charges return on delete and TTL cleanup.
- Verify label count and label byte limits reject before insertion.
- Verify snapshot construction aborts before exceeding its configured budget.
- Hold slow response payloads and prove request concurrency bounds retention.
- Hold responses across cache expiry and prove a third encoded generation is
  rejected rather than retained.
- Clear/replace/expire snapshots, run two forced GCs, and assert no SDK reference
  remains to retired snapshot objects.
- Verify large buffers are not retained by reusable pools.

### 18.5 Lifecycle

- Bind to port zero and scrape the actual listener.
- Verify an occupied port makes `Init()` fail synchronously.
- Inject a Serve failure and verify unhealthy status while Remote Write remains
  operational.
- Verify graceful and forced shutdown paths.

### 18.6 Performance

Benchmarks cover 1,000, 10,000, and 100,000 series with realistic labels:

- built-in `CollectTo` versus legacy `Collect()`;
- cold snapshot construction;
- cached identity and gzip HTTP responses;
- Remote Write batch conversion;
- simultaneous push and pull;
- existing-series counter and labeled-counter updates;
- official Histogram with 1/2/4/8/16 shared writers;
- Histogram writers distributed across independent instances.

Acceptance criteria:

- existing Counter and labeled-Counter hot paths remain zero-allocation;
- existing hot-path throughput does not regress by more than 10%;
- Histogram Observe remains zero-allocation;
- only one cold build occurs for concurrent consumers;
- a 100,000-series cold snapshot completes without exceeding the 128 MiB
  budget;
- a 100,000-series cold snapshot allocates no more than 64 MiB in the reference
  benchmark profile and completes within 200 ms on the recorded benchmark host;
- cached scrape performs no metric collection or protocol re-encoding;
- heap profiles show no retained chain of historical snapshots.

## 19. Rollout and Compatibility Boundary

Implementation is staged internally, but released as one coherent feature:

1. Add validation, strict API variants, and compact snapshot builder behind
   existing collectors.
2. Add the official unregistered Histogram state and invariant tests.
3. Route Remote Write through the canonical snapshot while keeping push-only
   retention and default batching unchanged when exporter configuration is nil.
4. Add the optional HTTP server, cache coordinator, safety profile, and status.
5. Add 100,000-series benchmarks, heap checks, documentation, and deployment
   examples.

The following compatibility boundaries are explicit:

- Adding fields to `Config` is source-compatible for keyed struct literals; the
  project documentation uses keyed literals.
- No existing function signature changes.
- Existing push-only users do not receive new limits or an HTTP listener.
- All modes reject ambiguous name/label collisions; exporter-enabled modes also
  opt into the bounded-resource safety profile.
- Applications already using `client_golang` are unaffected because the SDK
  does not register its internal Histogram or exporter in the default registry.

## 20. Resolved Design Review Decisions

The strict review established these decisions:

- Label collisions are errors; labels are never overwritten silently.
- Existing void APIs log/count invalid metric calls; checked APIs return errors.
- Invalid custom-collector output fails the complete snapshot.
- Push+pull is allowed, but one backend must not consume both paths.
- The default cache TTL is one second.
- HTTP response concurrency defaults to four; collection concurrency is one.
- Expired series are always cleaned before new series are rejected.
- Unexpired established series are not evicted by the global safety guard.
- The large one-million-series ceiling is separate from the one-second cache.
- The official `client_golang` Histogram implementation is reused.
- Counter types do not automatically downgrade at runtime.
- Explicit exporter startup failures make `Init()` fail.
- Runtime HTTP failure marks monitoring unhealthy but does not stop Remote Write
  or the business process.

## 21. Open-source Reference Points

The design follows these upstream behaviors while applying tighter limits for
an exporter embedded in a business process:

- Prometheus uses one serial scrape loop per target; a single Prometheus process
  does not normally overlap its own requests to one target.
- `promhttp.HandlerOpts.MaxRequestsInFlight` is optional and returns 503 when a
  positive configured limit is reached.
- `node_exporter` defaults to 40 parallel scrape requests, while
  `blackbox_exporter` uses the unlimited default handler. The SDK uses four
  because its first responsibility is protecting the host application.
- Prometheus defaults to a 60-second scrape interval and a 10-second scrape
  timeout; production installations commonly lower the interval.
- `client_golang` Histogram uses atomic hot/cold buffers and a completion count
  to provide lock-free Observe calls with consistent snapshots.

Relevant upstream source:

- <https://github.com/prometheus/prometheus/blob/v3.13.1/scrape/scrape.go>
- <https://github.com/prometheus/prometheus/blob/v3.13.1/config/config.go>
- <https://github.com/prometheus/client_golang/blob/v1.23.0/prometheus/promhttp/http.go>
- <https://github.com/prometheus/client_golang/blob/v1.23.0/prometheus/histogram.go>
- <https://github.com/prometheus/node_exporter/blob/master/node_exporter.go>
- <https://github.com/prometheus/blackbox_exporter/blob/master/main.go>
