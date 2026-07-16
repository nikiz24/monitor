# Prometheus Pull Exporter Review Remediation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close all Task 12 Critical/Important review findings and the two requested Minor findings without touching the user's unstaged dependency upgrades.

**Architecture:** Reject snapshot allocation plans before `make` by checking every planned slice/map backing against the Go runtime allocation ceiling for the target word size. Remove the duplicate O(100K-label) capacity-hint scan by maintaining scalar-only topology totals in `LabeledCounterCollector`. Make exposition metadata suppression a fragmented-write state machine, add official 100K parser coverage, and define a full checkptr test mode that disables only allocation-count assertions while retaining every functional test.

**Tech Stack:** Go 1.26, `testing`, Prometheus `expfmt.TextParser`, Go build tags, Make.

---

### Task 1: Reject Unallocatable Snapshot Capacity Plans

**Files:**
- Modify: `snapshot.go`
- Modify: `snapshot_test.go`

- [ ] Add `TestSnapshotCapacityPlansRejectRuntimeUnallocatableBackings`, covering sample, label, family, series-map, family-index-map, collision-index-map, and collision-bucket plans with the first capacity whose estimated bytes exceed the target runtime ceiling.
- [ ] Run `GOOS=linux GOARCH=386 go test ./... -run '^TestSnapshotCapacityPlansRejectRuntimeUnallocatableBackings$' -count=1` and record that current planning returns nil instead of `ErrSnapshotLimit`.
- [ ] Add `runtimeAllocationLimitBytes`, matching Go runtime ceilings (`2^32-1` on linux/386 and `2^48` on supported 64-bit targets), plus `plannedAllocationBytes(count, elementBytes)` that rejects negative, overflowed, or over-ceiling plans.
- [ ] Route `newCapacityBackingBytes`, `newCollisionBackingBytes`, initial common-label slice/map planning, fixed payload allocation, and DTO workspace slab planning through the guard before any `make`.
- [ ] Run the focused test and the existing private-capacity test on amd64 and linux/386. Both must return `ErrSnapshotLimit` without panic or capacity mutation.

### Task 2: Remove the Duplicate 100K Capacity-Hint Scan

**Files:**
- Modify: `collectors.go`
- Modify: `snapshot_collectors_test.go`
- Modify: `benchmark_test.go`

- [ ] Add a lifecycle test for the wished-for `snapshotCapacityHintLocked` behavior. It must assert exact sample count, label count, label bytes, maximum labels, and maximum label bytes after new insertion, existing update, deletion, TTL cleanup, and max-series eviction.
- [ ] Run the focused lifecycle test and record RED because the scalar topology metadata/API does not exist.
- [ ] Add scalar topology fields to `LabeledCounterCollector`. Update them only while holding `mutex`: add on `setValueEntryLocked`; recompute after deletion or cleanup. Existing updates do not change topology. Store no series pointers or strings in the metadata.
- [ ] Change `CollectTo` to copy the precomputed `snapshotCapacityHint` in O(1), then retain the existing append traversal and builder-side validation.
- [ ] Rename/add the isolated canonical benchmark as `BenchmarkSnapshotBuild100KCanonical`; keep its setup outside timing and its body limited to canonical build.
- [ ] Run lifecycle/collision/cleanup tests plus existing allocation tests. Run hot paths for at least one second and require 0 allocs/op and no more than 10 percent regression.
- [ ] Run `GOMAXPROCS=8 ... -bench '^BenchmarkSnapshotBuild100KCanonical$' -benchtime=1x -count=5`; require the median to be at most 200 ms without dropping samples.

### Task 3: Parse the Complete 100K Exposition with Official expfmt

**Files:**
- Modify: `exporter_memory_test.go`

- [ ] Record the coverage RED: `go test -run '^TestExporter100000SeriesOfficialTextParser$'` currently reports no matching test.
- [ ] Add `TestExporter100000SeriesOfficialTextParser`: build and encode through the real manager, call `expfmt.TextParser.TextToMetricFamilies`, assert exactly 100,000 metrics in the business family, separately sum exactly `internalMetricSeriesCount` self metrics across the SDK-owned families, and assert exactly one business-family `# TYPE` line.
- [ ] Run the focused parser test and retain the official parser output as GREEN evidence.

### Task 4: Make Metadata Filtering Correct Across Fragmented Writes

**Files:**
- Modify: `exposition.go`
- Modify: `exposition_test.go`

- [ ] Add table tests that fragment later-chunk `# HELP` and `# TYPE` prefixes, names, and newlines at every byte boundary. Assert both metadata lines are removed, every sample byte is preserved, and multiple metadata lines can precede samples.
- [ ] Add writers that return a short write with nil error and a partial write with a sentinel error. Assert the filter returns the exact current-input count and propagates `io.ErrShortWrite` or the sentinel.
- [ ] Run the focused tests and record RED against the current first-newline implementation.
- [ ] Replace `dropMetadata bool` with a small prefix-state machine. Buffer at most the longest metadata prefix, discard matched HELP/TYPE lines through newline, return to prefix inspection for another metadata line, and switch permanently to passthrough at the first sample byte. Translate downstream counts back to bytes from the current `Write` call.
- [ ] Run fragmented-write tests, 10,001/100,000 chunk parser tests, injected-error tests, and budget tests.

### Task 5: Define a Formal Full Checkptr Mode

**Files:**
- Create: `allocation_assertions_enabled_test.go`
- Create: `allocation_assertions_checkptr_test.go`
- Modify: every test that asserts `testing.AllocsPerRun` counts
- Create: `Makefile`
- Modify: `README.md`

- [ ] Preserve baseline RED from `go test -gcflags=all=-d=checkptr=2 ./... -count=1`: only allocation-count assertions fail; functional/GC/memory-safety tests continue.
- [ ] Add mutually exclusive `!checkptr_full` and `checkptr_full` test helpers. `measuredAllocsPerRun` executes the function once and reports measurement disabled under `checkptr_full`; otherwise it delegates to `testing.AllocsPerRun`.
- [ ] Convert every allocation-count assertion to use the helper and gate only the numeric assertion. Do not skip tests, TotalAlloc/HeapAlloc limits, GC/finalizer tests, sockets, protocol parsing, or memory ownership tests.
- [ ] Add `make test-checkptr`, executing `go test -tags=checkptr_full -gcflags=all=-d=checkptr=2 ./... -count=1`, and document that exact command in README.
- [ ] Run the Make target as GREEN evidence and confirm all packages/tests execute.

### Task 6: Clarify Combined Benchmark Accounting

**Files:**
- Modify: `benchmark_test.go`
- Modify: `exporter_memory_test.go`

- [ ] Rename the combined sub-benchmark/metric to state `BuildPlusEncodeTotalAlloc` and add a comment that `B/op` is cumulative allocation across phases, not live heap peak.
- [ ] Rename logged `combined_TotalAlloc` to `build_plus_encode_TotalAlloc`; keep `planned_peak_B` as the live-peak budget evidence.
- [ ] Run the Task 12 benchmark and memory test to confirm labels and values are emitted as specified.

### Task 7: Commit and Verify the Complete Remediation

**Files:**
- Stage only remediation files; never stage `go.mod` or `go.sum`.

- [ ] Run focused tests after each RED/GREEN cycle and commit append-only logical changes; never amend.
- [ ] Run full amd64 tests, full race, full formal checkptr, full linux/386 tests, `go vet`, and `git diff --check`.
- [ ] Run canonical and Task 12 count=5 benchmarks with `GOMAXPROCS=8`; report all five raw values and medians.
- [ ] Confirm `git diff --cached --exit-code` succeeds after commits and `git status --short` contains only unstaged user-owned `go.mod` and `go.sum`.
- [ ] Do not push.
