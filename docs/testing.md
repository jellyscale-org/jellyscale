# Testing

```sh
go test ./...                               # Tier 1: pure unit tests (no external dependencies)
test/integration.sh                         # Tier 2/3: integration tier (disposable Postgres, SeaweedFS, Garage, ffmpeg)
INTEGRATION_SHARD=0/12 test/integration.sh  # One CI shard of internal/transcode
test/ffmpeg61.sh go test -tags integration ./internal/transcode -run X  # Under Ubuntu 24.04 ffmpeg 6.1 (as CI)
test/browser.sh                             # Browser tier: Chromium and Firefox via Playwright + PocketID
JELLYSCALE_BROWSERS=firefox test/browser.sh # One browser, as CI runs it
```

## Philosophy: Deterministic, Fast, Layered

Every test must produce the same result on a 2-core CI runner and a 16-core workstation. Prove each behavior at the cheapest deterministic layer that can genuinely verify it:

| Tier | File pattern / tag | What it proves | Infrastructure |
|---|---|---|---|
| **1. Unit** | `*_test.go` | Pure logic, admission/capacity math, fall-behind windows, backoff schedules, layout/playlist math, parsers, config and contract validation. | None (injected clocks and fakes). Runs in seconds. |
| **2. Deterministic integration** | `*_integration_test.go` (`//go:build integration`) | Real SQL queries, locks, transactions, leases, multi-worker preemption, POSIX/S3 store conformance, OIDC grant state and concurrency, HTTP/API flows. | Disposable **Postgres** and **S3** (SeaweedFS/Garage), using controllable seams (clock, in-process encoder stub, in-process `httptest` OIDC provider) instead of real wall-clock sleeps, real video encoding, or PocketID containers. |
| **3. Real media & E2E** | `*_integration_test.go` / `*_browser_test.go` (`//go:build browser`) | Seams that cannot be faked: real `ffmpeg 6.1` segment boundaries, PTS/DTS continuity across joins and restarts, HDR tone-mapping, subtitle burns, broken-file fault handling, real PocketID compatibility, Playwright Chromium/Firefox passkey flows, and a lean full-stack E2E smoke suite. | Disposable Postgres, S3, pinned `ffmpeg 6.1`, PocketID, Playwright. |

## Test Seams

Small, opt-in seams are encouraged whenever they decouple logic or coordination from wall-clock time, host CPU speed, or external processes:

- **Default to production behavior.** A zero-value or unset seam runs real `time.Now`, real `ffmpeg`, real kernel CPU reads, or real OIDC endpoints.
- **Clock seams:** inject a clock (or `Now func() time.Time`) for backoff schedules, lease expiry, silence windows, and rate-tracking logic instead of sleeping minutes of real wall-clock time.
- **Encoder seams:** use a controllable in-process segment producer for multi-worker scheduling, preemption, lease failover, and store-error coordination tests; reserve real `ffmpeg` for media-pipeline correctness and a small E2E smoke set.
- **OIDC seams:** use an in-process `httptest.Server` OIDC stub for token renewal, rotation, retry, and error-handling tests; reserve real PocketID Docker containers for PocketID compatibility and browser tests.
- **CPU / capacity seams:** always declare worker core ceilings and CPU assumptions explicitly (`fakeKernel` or `GOMAXPROCS` + `JELLYSCALE_TEST_WORKER_CORES`) so test admission never depends on host core count.

## Rules

### Do
- **Test application behavior only:** prove what the server does for a viewer, operator, or deployer.
- **Verify tests can fail:** confirm a new bug's test fails before the fix and passes after.
- **Synchronize on explicit state:** wait on channels, `ctx.Done()`, lock waits, or database row predicates.
- **Force concurrency interleavings:** hold statements, pause on channels, or use real contention rather than hoping repeated loops hit a race.
- **Cache synthetic media fixtures:** build shared test clips once per test binary (`sync.Once` / `TestMain`) rather than re-encoding `lavfi` inputs in every test.
- **Use disposable infrastructure on Docker-assigned ports:** never connect to a service already running on the host, and clean up all containers, processes, goroutines, and temporary state in `t.Cleanup`.
- **Keep test state isolated:** each test owns its own database state, logger, and counters; avoid process-wide mutable state.
- **Run affected packages whole** before merging, and verify changes to ffmpeg arguments, probing, or media fixtures under `test/ffmpeg61.sh` (Ubuntu 24.04's `ffmpeg 6.1`, matching CI).
- **Bound fixture subprocesses** with `testenv.Command` so a stuck media tool fails promptly with its command line.
- **Log useful diagnostics on failure:** include relevant rows, logs, and exact errors so CI failures are immediately actionable.

### Do not
- **Do not use `time.Sleep` for synchronization** (waiting for a goroutine to start, a shutdown to cancel, or a background worker to run).
- **Do not pass or fail a test on measured duration, encode speed, or host CPU count.** Timeouts exist only to bound hangs.
- **Do not test non-application artifacts:** never write tests for Markdown docs, static assets, generated files, CI YAML, source file shape, or test scripts.
- **Do not skip on missing dependencies:** fail clearly naming what is missing (`docker`, `ffmpeg`, `libx265`, fonts, browsers).
- **Do not mask CI failures with skips, retries, or longer timeouts:** fix the underlying race or defect at its cause, and check for siblings of the same class.
- **Do not assert raw byte counts from asynchronous readers** (whose read-ahead depends on scheduling); assert the ranges/requests opened or protocol behavior instead.
- **Do not append failure diaries or historical incident logs to this file:** record root causes in commit messages and fix the code or test directly.

## Browser Tier

Browser tests (`*_browser_test.go`, `//go:build browser`) run real Chromium and Firefox via Playwright (`test/browser/package.json`) against disposable Postgres, PocketID, and the real server at desktop (`1280×800`) and phone (`390×844` touch) viewports. Failed runs save screenshots, console/network logs, and server logs under `.results/<tree>/browser.d/` (or `$JELLYSCALE_LOG_DIR`).
