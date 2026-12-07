# Testing

```sh
go test ./...                               # Tests that need nothing outside Go
test/integration.sh                         # Every Go test, with disposable Postgres, SeaweedFS, Garage and real ffmpeg
INTEGRATION_SHARD=0/12 test/integration.sh  # One slice, as CI runs it
test/ffmpeg61.sh go test -tags integration ./internal/transcode -run X   # Under ffmpeg 6.1, as CI
test/browser.sh                             # The browser tier: Chromium and Firefox, with disposable Postgres and PocketID
JELLYSCALE_BROWSERS=firefox test/browser.sh # One browser, as CI runs it
```

The scripts, shards and CI are described in [engine/test-history.md](engine/test-history.md).

## What a test is for

- A test proves what the server does for a viewer or an operator. Nothing else is tested: not documents, static content, generated files, CI configuration, the shape of source code, lists of fixtures, or the test tools themselves. A test tool proves itself by running.
- A test can fail. A bug's test is shown to fail without the fix.
- Before repairing a test of the video engine, ask whether what it proves survives the playback redesign ARCHITECTURE.md names. If not, delete it and list the behaviour in `$JELLYSCALE_NOTES/docs/engine/gaps.md` (D-20261202-workflow-fable).
- A missing dependency fails a test, naming what is missing. It never skips.

## Three tiers

- `go test ./...` needs only Go.
- A test that needs ffmpeg, Postgres, S3 or a font lives in a `*_integration_test.go` file tagged `//go:build integration`. The file name and the tag must agree: a mistyped tag hides a test without a skip.
- The integration tier needs Docker, and ffmpeg with libx264, libx265, libsvtav1 and libass, and a font.
- A test that needs a real browser lives in a `*_browser_test.go` file tagged `//go:build browser`, with the same rule for the name and the tag. The browser tier is the third; [below](#the-browser-tier).
- Disposable infrastructure only, on Docker-assigned ports. Never a service already running on the machine.

## What runs on a change, and when

| When | What runs |
|---|---|
| A pull request, a change of documents only | Nothing more. With nothing under `.claude/`, not even `lint-and-unit` |
| A pull request, any other change | `lint-and-unit`; the whole integration tier of each package it changes and of each package whose tests are built from one (the shard `rest`, with only those packages); the engine's twelve shards when it touches what the engine depends on; the browser jobs when it touches what their tests are built from. With the label `ci:full`, what the merge queue runs, with all fourteen shards whatever changed. A red engine shard blocks (below) |
| The merge queue, a change of documents only | Nothing more. With nothing under `.claude/`, not even `lint-and-unit` |
| The merge queue, a change that touches nothing the engine depends on | `lint-and-unit`, the integration shards `rest0` and `rest1` (every package but `internal/transcode`, in two halves by time) and the browser jobs |
| The merge queue, any other change | `lint-and-unit`, all fourteen integration shards and the browser jobs. A red engine shard blocks (below) |
| A push to `main` | `lint-and-unit` and the CI caches: the change was tested in its merge group |
| Daily on `main` (02:23 UTC) | Everything, whatever changed. Every red shard fails the run, and a red run is reported in an issue (below) |

- **A pull request sees a failure first; the merge queue still decides.** Its checks run the same jobs and leave the same records as the queue's (the shard records, `integration-logs-<shard>`, `browser-logs-<browser>`), and must pass before it can be queued. The queue then runs every package of `rest` (both of its shards) and the browser jobs again, on the exact commit that lands.
- **A red daily run is a fix to `main` before a new task is built.** It is how a fault the merge queue skipped past is found.
- **A red engine shard blocks every change.** From 2026-12-04 it was advisory for a change that touched nothing under `internal/transcode/` (owner, D-20261204-engine-checks-advisory); that rule ended when the server began sending what the engine makes to viewers. `test/changes.sh`'s fifth line now always says `blocking`. The job `ci-red` still opens the issue `CI: a red engine shard or daily run`, or comments on it while it is open, for each red daily run; never from a fork's pull request.
- **Documents** are `.claude/`, `docs/` and Markdown anywhere. A `.go` file and anything under `testdata/` never counts as one.
- **What the engine depends on** is what the compiler says (`go list -deps -test`) that `internal/transcode` and the report program of the test scripts are built from. There is no list to keep: a package the engine starts to import is in it. A package the engine imports counts for every file but its own `_test.go` files; `internal/transcode` and the report program count with their tests. A migration counts, whichever domain it is for. So do `internal/collection` and `internal/db`, which the engine imports.
- **The engine's shards also run** for a file no Go package owns (`go.mod`, `test/`, `tools/`, `.github/`, `compat/`), for anything under `internal/testenv/`, for a deleted or renamed file, and when the diff or `go list` fails.
- **Not seen:** a file an engine test reads, or a program it builds, from a package it does not import. Don't add one.
- **What a pull request reaches** is worked out the same way, for every package with tests: the compiler's list of what its tests are built from (`go list -deps -test`). A changed `_test.go` file reaches only its own package. A program the code builds with the go command (the server, which `internal/testenv/servertest` builds for the tests that start it) counts as imported by the package that builds it, when the command and its package are written on one line, as `"go", "build"` is; such a line that names no package runs everything, and a command written any other way is not seen. A path no package owns, a deleted or renamed file, and a diff or `go list` that fails run everything, as for the engine. A file one package's tests read from a package they don't import is not seen on the pull request; the merge queue, which runs every package, finds it.
- **An engine shard runs one test process:** two on a 4-CPU runner starved Postgres and ffmpeg of CPU. `rest` runs four, and a whole run deals it into two shards, `rest0` and `rest1`, by the same measured times, each in a job of its own, so neither sets the run's length. A pull request's `rest` runs as one shard, with only the packages its change reaches.
- **A shard with fewer tests than processes** (a pull request's `rest` can be small) runs as one process for each test it shares (`test/integration.sh`).
- `test/changes.sh <base> <head>` prints the decisions and why, with the checkout at `<head>`. The `changes` job prints them, and the `integration` check says why the twelve shards did not run, which packages `rest` ran and whether a red engine shard blocks, and fails if a shard that had to run left no record or the shards ran fewer tests than the compiler lists for those packages.
- This holds while the merge queue requires every queued entry's checks to pass (grouping `ALLGREEN`). If only a group's last entry had to pass, a later change could carry an earlier one's untested engine change into `main`.

## The browser tier

A browser check proves what a person sees in a real browser: a page at the server's address, and the identity provider's own pages, including its passkey step. It exists so that nothing that reaches a browser is called working on the strength of Go requests alone.

- **Tool.** [Playwright](https://playwright.dev), the `playwright-core` package, version **1.65.2** (Apache-2.0, no dependencies, `npm audit` clean on 2026-12-01), pinned exactly in `test/browser/package.json` with `test/browser/package-lock.json` committed. It is the repository's only non-Go dependency, and nothing outside `test/browser/` uses Node. Browsers it installs for that version: Chrome Headless Shell 159.0.8154.6 (Playwright build `chromium_headless_shell-1255`), Firefox 159.0 (`firefox-1572`) and Playwright's ffmpeg (`ffmpeg-1013`, for its own video recording, installed with either). Safari and WebKit are not driven.
- **How a check is written.** A Go test (`*_browser_test.go`, package `internal/testenv/browsertest` has the harness and the one smoke check) calls `browsertest.Each`, which runs it for each browser `JELLYSCALE_BROWSERS` names and at two screen sizes: `desktop` (1280 by 800) and `phone` (390 by 844 with touch). It starts a `Stack`: Postgres (from the script), a PocketID, the real server, and a `Front`, the address a browser reaches the server at: HTTPS on `localhost` with a certificate made for the run, behind a proxy that rewrites `Host` to the server's own address, and plain HTTP on `localhost` on another port. A Node scenario (`test/browser/scenarios/<name>.mjs`) runs as a subprocess, drives the browser and asks the Go test, over a small HTTP control channel, to run named steps (`pass.Run(..., steps)`) that change the server's or the provider's state between two browser steps. `JELLYSCALE_BROWSERS` empty or naming a browser the tier does not drive is a failure, never an empty run.
- **Passkeys, with no person.** Chromium's own virtual authenticator, over the DevTools protocol (`WebAuthn.addVirtualAuthenticator`: resident key, user verification passing). Playwright's Firefox has none, so there Playwright's `context.credentials` answers the page's `navigator.credentials` calls: the page's script runs against it, and Firefox's own WebAuthn code is not exercised. PocketID is reached as `localhost`, because a WebAuthn relying party can't be an IP address. A scenario tells whether the provider asked for the passkey from the authenticator's signature counter, which rises by one for each assertion it signs (`passkeys.assertions()`).
- **A phone.** Chromium gets Playwright's `isMobile` as well as the viewport and touch. Playwright's Firefox refuses `isMobile`, so its phone pass is the same viewport and touch (touch events and a coarse pointer, which the smoke scenario asserts) and nothing else: no mobile user agent, no visual-viewport scaling. `navigator.maxTouchPoints` stays 0 in Playwright's Firefox with touch on.
- **A failed check** leaves, under `.results/<tree>/browser.d/<Test>-<browser>-<size>/` (or `$JELLYSCALE_LOG_DIR`): `page-<n>.png` for each open page, `console.log`, `network.log` (each request and answer), `error.txt`, `scenario.log`, `server.log` and `pocketid.log`. CI uploads them as `browser-logs-<browser>`.
- **What is never done.** Nothing passes or fails on a time. The 30 seconds Playwright waits for a page to show something only ends a hang. No retry, no skip and no longer wait fixes a failing check. A missing browser, Node, Docker or image fails and says which.
- **Running it.** `test/browser.sh` checks for docker, go, node 20 or later, npm, ffmpeg and ffprobe, installs `test/browser` from the lockfile (`npm ci`), checks that each browser starts, and names what is missing with the command that installs it: `cd test/browser && npx playwright-core install chromium-headless-shell firefox`. It then runs the tier against a disposable Postgres, fails if any check did not run to its end in a browser and screen size it planned (`ran.txt`), and records `.results/<tree>/browser`. With `-run` arguments it runs just those and records nothing.
- **CI.** The jobs `browser run (chromium)` and `browser run (firefox)` (timeout 20 minutes each) run in the merge queue beside the integration shards, and on a pull request whose change touches what the tier's tests are built from (above), and the job `browser` (not yet a required check: that is a repository setting) fails if either failed or was cancelled, or if a browser left no record of its passes (`test/check-browsers.sh`). When they don't run, it passes at once and says why. `lint-and-unit` runs `go vet -tags browser` and compiles the tier. A push to `main` fills the browser cache (`browser-cache`). The check must be listed among the repository's required checks (branch protection lists `lint-and-unit` and `integration`; `browser` is added there by whoever owns the settings).
- **What CI downloads** per browser job: Playwright's browser zip from `cdn.playwright.dev`: Chrome Headless Shell 125.7 MiB (131,851,262 bytes) or Firefox 113.5 MiB (118,965,377 bytes), plus ffmpeg 2.2 MiB; `playwright-core` from npm, 3.1 MiB packed (14 MB unpacked); nothing through apt, because the runner image already has the system libraries both browsers load (see below); and the `postgres:18-alpine` (434 MB) and PocketID (126 MB) images from Docker. The browsers are cached under `playwright-<version>-<browser>-ubuntu-24.04`, so they are downloaded again only when the version changes. A cache saved by a merge-queue run is seen only by that run's branch; `main`'s cache, which every run reads, is filled by the push to `main` after the change lands, so every queue run until then downloads the browser (5 seconds on the runner: see Time).
- **Storage.** On disk, Chrome Headless Shell 282 MB, Firefox 317 MB, ffmpeg 5 MB, `node_modules` 14 MB. The caches hold those (compressed by the cache).
- **Time.** Measured on one 16-thread workstation with warm caches: 5 to 7 seconds for each pass (the stack, a registered passkey, two sign-ins and a server restart), 25 seconds of tests for the four passes, 43 seconds for `test/browser.sh` from `npm ci` to its report. On a CI runner (the Chromium job of the first merge-queue run, cold caches): `npm ci` and the browser download 5 seconds, `test/browser.sh` 27 seconds with both Docker images pulled. The Firefox job is expected to cost the same; read its figure from a run and write it here.
- **Updating.** `cd test/browser && npm install --save-exact playwright-core@<version> --ignore-scripts`, read the release notes for the browsers it brings, run `npm audit`, install the browsers it names (`npx playwright-core install chromium-headless-shell firefox`), run `test/browser.sh`, and commit `package.json` and `package-lock.json` with this page's versions. The browsers move with the package, so the CI caches renew on their own. A browser or provider that changes its pages (PocketID's buttons and wording are in `test/browser/scenarios/`) breaks a scenario, which is the check working.

## Rules that came from failures

These classes of test caused most of the failures that reached the merge queue.

- **Mechanisms, not speeds.** No test passes or fails on a measured duration, a speed, or a ratio of two. Such a test passes on a developer's 16 cores and fails on a shared 2-CPU runner with a right build. Assert what happened: how many runs, which worker made which segment, the order of events. Log timings; don't assert them. A duration may only bound a hang, at ten times what a right build takes or more.
- **Force the interleaving.** A test of a race or an ordering holds the statement, waits for the lock wait, or stops the process at the step it names. A test that runs many rounds and hopes passes on a wrong build here and fails in CI.
- **Wait for your own state.** In a forced interleaving, every wait is for a state only the test's next step can end, asked of the one session it means, never of "any session that waits": background work asks for the same rows.
- **Leave the shared database as the migrations made it.** A trigger, function or setting a test adds is removed in a cleanup registered before it is made.
- **A test that shortens a production timing says what that could hide**, and when the claim is about how soon something happens, one test runs at the production timing.
- **Run whole packages.** A change is verified by the whole of every package it touches, never by a name filter: filters repeatedly missed the test that failed. Until the whole of `internal/transcode` fits an agent's time, run its unit tier and all of every file you touched or whose helper you changed; the pull request runs the rest.
- **ffmpeg 6.1 behaves differently.** CI runs the oldest supported ffmpeg, and a newer local one hides what it does differently. Run tests of ffmpeg arguments, probing or fixtures under `test/ffmpeg61.sh` before the queue does.
- **A test that shares a stack with earlier ones** can't assume a first play: stored output is reused. Run it in its whole package, not alone.
- **Concurrency needs real processes or real contention.**
- **A CI failure is never fixed with a skip, a retry or a longer timeout.** A test that fails beside others and passes alone is fixed at its cause.
- **A fixture command runs through `testenv.Command`,** never bare `exec.Command`: a hang then fails its test within two minutes naming the command, instead of holding the shard to `go test`'s limit.

- **A rig runs at production timing.** Only a test about how soon something ends shortens a timing, and says so.
- **A test owns its state:** its own database, logger and counters. Nothing a test reads or changes lives for the whole process.
- **A server a test starts listens on port 0**, and the rig reads the address it prints. Where something must name that address before the server runs (`publicAddress`, a provider's return address), the check holds an address of its own for its whole run and passes connections on (`servertest.HoldPublicAddress`). `servertest.ClosedPort` is only for a port nothing is to listen on.
- **Never assert a count of bytes an asynchronous reader took.** Assert which ranges were opened.
- **A failed test leaves what explains it:** the rows, locks, logs and each statement's exact error. A failed run of `test/integration.sh` keeps Postgres's own log (`postgres-<n>.log`), which has each failed or slow statement and each wait for a lock.
- **The tests' Postgres does not wait for the disk.** It runs with `fsync=off`: it is disposable, and a commit that waits for a runner's disk holds its rows meanwhile, which a check then meets as an engine that lost a job.
- **Fix the class.** When a cause is proved, search for its siblings and fix them in the same change, or list each with why it is safe.

## Recording a failure

A failure that taught something is recorded here, under this heading, with the date, what failed, the cause and what changed. A failure seen once and not explained is recorded too, with where its logs are. Never as an executable test of the test.

### 2026-12-07: the stress driver cancelled its own last Reap and counted it as an error

`TestStressDriverCallsEveryOperationAtItsRate` (`internal/transcode`, shard 0of12 of run 47875383768) failed with `Reap: 1 errors on an idle database, the first: context canceled`: 1 of 49 calls, P50 1.78 ms and P99 13.94 ms against the call's 5 s bound, no step degraded, and every other operation with no error.

- Cause, the test's own controller. Each reaper loop starts its Reap in a goroutine the fleet does not wait for (`stress_driver_test.go:396`), with the loop's context, which `stopLoad` cancels as the run ends (`:319`). A Reap whose tick came just before the run's deadline was still in flight when the run tore down, so it saw the parent's `context canceled`, not the call's own `deadline exceeded`. `reap` passes the caller's context to one `QueryRow` and adds neither a bound nor a cancellation of its own (`liveness.go:333`), and this branch does not change it.
- Changed: nothing. Accepted as the run's own controller class (the product manager, JS-313). A driver that does not cancel a call it has already counted, for example by keeping in-flight calls off the teardown's context, would remove the race; none was made here.

### 2026-12-07: a slow database made every liveness look churn the pool, and a finished job's end went unrecorded

`TestASlowDatabaseSetBeforeTheClaimCostsNoJobItsLeaseOrItsWorker` failed twice in the merge queue (shard 10of12), the second after the first was taken for the known runner-under-load class. The check holds every worker round trip at 1 s before the job is claimed. The liveness look is bounded at 500 ms (the lease's 1/20), so every look through the worker's pool was cancelled; pgx closes a connection whose query was cancelled, so the pool lost a connection on every look (about four a second under load). When the job's ffmpeg ended, its end write had 5 s to acquire a connection and could not: 2.005 s with an idle connection, 5.001 s with acquire=5.001 s and exec=0 s when the idle connections were discarded. The row stayed running, its lease ran out and the job was cancelled, though its ffmpeg had finished.

- **Ruling:** D-20261207-liveness-connection-per-worker (the product manager). The look gets a direct connection of its own, 3N per worker rather than 2N. The look's 500 ms bound, the end write's 5 s, the keeper and the pool's settings are unchanged; no timing is lengthened and no check weakened.
- **Fix:** each liveness session holds a look connection of its own (`liveness.go`: `lookConfig`, `lookConn`), connected under the look's existing bound and closed with the same when the session returns. `look`, `lookForOwnRow` and `refreshRow` read through it; `takeTheRole` and `reap` take a `queryer`, so a look's statements and its reap share the one connection. A look that cannot get the connection is no event, as a failed acquire was.
- **Mutation:** the one-line mutation that makes the getter return the worker's pool (the look's old behaviour) did not fail the unchanged check in 15 runs here, the whole shard 10of12 included: the pool had an idle connection for the end write each time (acquire 17 to 30 µs). The check fails only when the pool has none, which is what the queue met. Discarding the pool's idle connections as the job ends reproduced the failure (`recording the end of a transcode job failed ... context deadline exceeded`, acquire 5.0007 s, the job ended cancelled, its lease found run out 456 times), but that condition would fail the fixed build too, since the end write is the pool's either way. The mutation's own failure needs a runner where the pool's background connections are slower to arrive than the end write's 5 s.
- **Passing:** the unchanged check passed twice on a quiet 4-CPU machine (GOMAXPROCS=4, `taskset -c 0-3`) and again in shard 10of12, which passed 47 tests (165 with subtests), 0 failed, in 1,244 s.

### 2026-12-06: four fixtures did not hold what their checks were about, and failed only in CI

A pull request's run failed two Firefox checks in `internal/playback` and two queue checks in `internal/transcode`; all four had failed before under ffmpeg 6.1 and were taken for failures that were there already.

- Cause, the late-picture fixtures: `-itsoffset 0.5` on an encoded picture gives an MP4 whose picture starts half a second after its sound on ffmpeg 9.1. On ffmpeg 6.1 the MP4 holds twelve repeats of the first frame instead, and its picture starts with its sound (84 frames from 0, where 9.1 writes 72 from 0.5). The server was right to send that file as it is.
- Cause, the queue fixtures: each registered its worker without an output version, so the row took the column's default, an older version. A conversion is now refused when no worker of the replica's own output version runs, which the fixture's worker was not.
- Application: not at fault in either.
- Changed: the late-picture fixtures are made with `-fps_mode vfr`, which keeps the picture's own start on both versions; the queue fixtures register their worker with the replica's output version, as the package's other checks do.
- Learned: a failure seen before a change is not shown to be older than the branch until it is seen on `main`. These four were seen on the branch's earlier commit, never on `main`.

### 2026-12-05: a worker's own fault was blamed on the film, and a piece cut short by a full working folder was stored

A review forced four faults of a worker's machine on a copy: each refused its film for good after one failed job, and a working folder full for a moment left half and empty segments stored, one of them sent to a later viewer.

- Cause, the application: a failure was the film's unless it was known to be a store's or a signal's, and what ffmpeg left in the working folder was stored as listed.
- What ffmpeg 6.1 does, measured with the engine's copy command (`test/ffmpeg61.sh`): with its working folder full it exits 0 and says nothing, its fragments empty or cut at a multiple of a page and its playlist empty; ended by SIGTERM or SIGINT it exits 255; refused a thread (`ulimit -u 1`) it exits 245 (`pthread_create() failed: Resource temporarily unavailable`), refused a file 232, and with a library missing 127. A film that is noise exits 183, a manifest under a film's name 234 with `Format not on whitelist`, and a film cut short exits 0 with a playlist that ends.
- Changed: a failure is the film's or the worker's only on evidence, the worker's first, and a film is refused after two failures of its own for an hour ([engine/segments.md](engine/segments.md)); nothing is stored from the working folder unless it is whole.
- Forced, in `internal/playback` on ffmpeg 6.1: an ffmpeg on the worker's `PATH` that runs the real one with its writes failing as a full disk fails them (`testdata/fullspace.c`, for good or for eight writes), that exits 127 as a missing library does, or that runs under `ulimit -u 1`; and SIGTERM sent to the job's ffmpeg alone. The thread limit needs bash, counts every process of the user the tests run as, and does not bind root.
- Kept in mind: a check that a film is not blamed must also see the job fail (`fault = 'worker'` on its row), or it passes when the fault was never forced.

### 2026-12-05: a restart of an MPEG-TS film, or of one whose picture starts late, was out of step with a run from the start

Left by the record below of a restarted re-encode: a film whose picture starts more than 2 s after its file was restarted counting from the file's start. Looking for more cases of the same kind turned up two faults in MPEG-TS.

- Cause, the application. The film's first frame, which a restart counts its frames from, was the first packet within 2 s of the file's start. A film whose picture starts later had none there. And a TS recording that begins partway through a group of pictures has packets before its first keyframe that can't be decoded, so a run from the start begins at that keyframe, not at the first packet.
- Cause, the application, MPEG-TS only. ffmpeg's TS demuxer seeks to the last packet decoded at or before a time, keyframe or not (Matroska and MP4 seek to a keyframe). With B-frames, the probe for a restart's first frame began after a frame shown after the time but decoded before it, so it took the next frame and the restart began one frame late. The restart's ffmpeg, opened at its first frame's time, could decode nothing until the next keyframe, so it began up to a group of pictures late.
- Not found: the fault the task named first, a TS whose picture starts a few milliseconds after its sound, with no B-frames. Ultrafast x264 at 23.976 fps, the picture 4 to 29 ms after the sound on the TS's 90 kHz clock, restarted at 3, 4 and 5, joined on the right frame on ffmpeg 6.1 and 9.1 before the change. With B-frames and a group of pictures that does not divide a segment it did not, as above.
- What a viewer would have noticed: at a join between two runs of such a film (a seek into stored segments, a helper's chunk, a failover), 3 s of picture and sound out of place for a film whose picture starts 3 s late; one frame and about 43 ms of sound for a TS with B-frames; up to a group of pictures for a TS restart that did not open on a keyframe, and for a TS beginning partway through a group of pictures 0.3 to 0.8 s of sound more in the restart's first segment (from the checks, not seen on a player).
- Changed: the film's first frame is its video's first keyframe, however late (`filmStart`: one packet read, and up to 1024 when it is not a keyframe), or the first frame at or after 0 when that keyframe is before 0. A TS restart reads the packets from 2 s before its first frame's time, further back until it finds a keyframe, opens the film at that keyframe's decode time and drops the frames before its first with `trim`. The output version is 9.
- Check: `TestARestartCutsEverySegmentWhereARunFromTheStartDoes` gained a film whose picture starts 1.5 s and one 3 s after its sound, a 25 fps TS with B-frames and a keyframe every 60 frames whose picture starts 5 ms after its sound, and the same TS beginning partway through a group of pictures. On the build before: `restart 3, segment 3 video: worst difference 3003.000 ms` (3 s, ffmpeg 9.1); `restart 3, segment 3 video: worst difference 40.000 ms` (the TS, 6.1); `restart 3, segment 3 audio: 187 against 225` (the TS beginning partway through, 6.1). With the change every case passed on ffmpeg 6.1 and 9.1, as did the TS cases of the image track checks that restart a TS.
- Replaced: `TestAFilmWhosePictureStartsLongAfterItsSoundIsStillRestarted`, which checked that such a film was restarted at all and said it may be out of step. The 3 s case above restarts it and checks that it is in step; the worker's warning is gone with the fault.

### 2026-12-05: an x265 fixture build hung for 45 minutes

The shard `rest` of a pull request run (47518993578, job 145670981870) was cancelled: a process of `internal/collection` hit `go test`'s 45-minute limit. No check had failed.

- What hung: the `hevc` case of `TestAPQFilmWhoseFirstPictureLiesBeyondTheLookIsReportedAsOurLimitAndNotReadAgainWithoutEnd` ran 44m59s, all of it waiting for one ffmpeg command of its fixture (`pqFilmCutMidGroup`, `frame_look_integration_test.go:36`): either the 75-second 128x72 10-bit x265 encode (`-preset ultrafast`, `keyint=1500`) or the copy that cuts its first packets. The stack does not say which. ffmpeg 6.1.1 with x265 3.5 (Ubuntu 24.04), on a 4-CPU runner.
- Not a slow runner, as first recorded here: the other test processes went on passing tests until the cancel, and `internal/library`'s copy of the same fixture had passed in 2.99 s. Building the 20,000-film fixture took 4m2s, against 2m12s and 2m18s in runs before; that runner was slower, but the hang alone took the shard past its limit.
- One rerun was made, and it passed.
- Cause not found, in about 2 hours. Not reproduced in 2,200 runs of the encode under ffmpeg 6.1 and x265 3.5 (`test/ffmpeg61.sh`'s image), with no run near the bound: 1,000 on 4 pinned CPUs, four at once, on a loaded machine; 600 followed by the cut, two at once on 2 CPUs; and 600 followed by the cut, four at once on 4 CPUs limited to one CPU of time. x265's own fixes since 3.5 list no hang that matches these settings. Whether it is this fixture or x265 in general is not known; the engine also encodes with x265 (other settings), and no engine run has been seen to hang.
- Changed: every fixture command of `internal/collection` and `internal/library` runs through `testenv.Command`, and `testenv.MakeHDRFilm`'s commands have the same bound: one still running after two minutes is killed and fails its test, naming the command and its arguments. It is never run again, and the test never passes. A repeat now costs two minutes and says which command it was.

### 2026-12-04: a server the rig started found its port taken

`TestASignOutHeldBeforeItsLockAnswersNotSignedInWhenTheDeviceEndedFirst` (`internal/people`) failed in CI with `Not started: cannot listen on 127.0.0.1:38595: the address is in use.`

- Cause, the test tool: the rig picked a free port (`servertest.ClosedPort`), closed it, wrote it into the configuration and started the server later. Until the server bound it, the port was free for anything on the machine: any listener on port 0, among them the rig's own database proxy, which this check starts in between, or an outgoing connection's own end. Which took it is not known. Every check that started a server on a picked port had this exposure: the `internal/people` deployments and their replicas, the `internal/finding` rig and the browser tier's stack.
- Forced: with `ClosedPort` listening again on the port it had just picked, the unchanged check failed with the same message.
- Changed: every server the rig starts listens on port 0. A replica is reached at the address it prints. The address `publicAddress` and the provider name is held by the check itself, from before the server starts to the check's end, so a server killed and started again is reached there too and nothing else can take it. With no server running, a connection to it ends without an answer, where it was refused before. Connections can pass it in another order than they were opened: `TestCredentialsStillBeingLookedUpDontKeepNewcomersOut`, which is about the oldest connection, failed behind it and now opens its connections to a replica's own address. No application code changed.
- Still picked and closed, rightly: the ports of the checks that need a database or a provider nothing answers at.

### 2026-12-04: a paused job was cut after its renewals went unanswered for 7.5 s, as when a commit waits for the disk

The proof of the twelve shards (pull request run 47371180074, at 1f284189): attempt 1 passed every job. Attempt 2 failed `TestARenewalCountsOnlyWhenConfirmedSoASubtitleTablesFaultCostsTheTranscodeJobNothing/fails` in shard 4of12: `job 130's lease moved 1 times in 22 s with the job paused, want at least 3` and `job 130 is cancelled, want running` (`lease_keeper_faults_integration_test.go:432` and `435`). The `blocks` case passed. The shard logged 43 `transcode heartbeat failed` lines (41 timeouts, 2 the test's own refusal) and 123 `slower than real time`.

- What the worker's log shows. The worker is a process of its own at production timing (a 10 s lease, a 3 s heartbeat, 1.5 s for each renewal, a cut 9.5 s after the last answered renewal was sent). The transcode table's renewal sent at 16:45:24.777 timed out at 26.277, at its bound; the subtitle table's, in the same pass, was refused by the test's trigger 10 ms later (`the lease may not be moved`, as the test intends), so the keeper's connection and Postgres were answering then. No transcode renewal was answered after that: job 131 was cut at 31.275 and job 130 at 32.257, 9.5 s after renewals sent at 21.775 and 22.757. A failure after the first in a row is not logged, so the retries between are not seen.
- Not starvation. The shard runs one test process, and in that minute this test was the only one: its re-encode was stopped at its lead, its extraction is a shell loop that sleeps, and the burn-in job waited for its track. This renewal had 1.5 s, and failed for 7.5 s while Postgres answered the other table within 10 ms each time. The runner had 14.6 GiB of memory free and its swap unused throughout.
- No session was found that could hold the rows. The two jobs are of two specs. Of the engine's statements that write a job row, those that share a transaction with other work write one spec's rows (a request replacing its spec's job, a helper queued, a sweep of a spec nobody wants) or end a job to give its slot to a new viewer, and none of those ran here; the rest are one statement each. The test, in this case, holds nothing.
- What fits every line: a commit that waited about 8 s for the disk. The renewal sent at 24.777 updated both rows and then waited to commit, so it held them. Each later renewal skipped the held rows, then asked for each alone and waited behind the first, to its bound. A refused statement commits nothing, so the subtitle table's renewal was answered at once, as was every read. When the wait ended, a little before 16:45:33, the renewals Postgres still held went through: the test saw the lease move once, to 9 s ahead, after the job was given up, and the burn-in's replacement (job 132) started at 32.882.
- Forced, under `test/ffmpeg61.sh` on four CPUs: with every `fsync` and `fdatasync` of Postgres held for 10 s (`strace`'s delay of a system call, in Postgres's container), from 1.5 s after the test made its trigger, the unchanged test failed with the same four messages, and its worker logged the same lines in the same order: the timeout, the subtitle table's refusal 16 ms later, both jobs given up, the replacement started as the hold ended, the lease moved once.
- Not shown: that the runner's disk did this. The run kept no figure of the disk and no log of Postgres. Earlier runs' Postgres logs (branch `js-348`) show a sync of one file taking up to 86 ms, nothing near 8 s.
- Not the engine's fault: a renewal Postgres has not committed is not answered, and a worker that cannot renew for 9.5 s must stop ([engine/workers.md](engine/workers.md)). An operator whose Postgres cannot commit for that long loses the running jobs; each viewer's next request starts another.
- Changed, the runner's setup: the Postgres of `test/integration.sh` and `test/browser.sh` runs with `fsync=off`. It is thrown away after the run, and no check is about what Postgres keeps through a crash of its machine. With the same forcing the test passed.
- Changed, what a failed run leaves: Postgres's own log, `postgres-<n>.log` in the run's log directory (CI's `integration-logs-<shard>`), with each statement that failed, each that took over 1 s, and each wait for a lock over 1 s with what it waited for. A repeat then shows whether Postgres stalled or a session held a row.
- Measured beside it, from this run's records: on twelve shards of one process the rig's workers (a 100 ms bound for each renewal) logged 0 to 4 renewal timeouts a shard, 38 in this shard's second attempt, and gave up no job for want of a renewal but this test's.

### 2026-12-04: four engine checks failed on runners where two test processes starved Postgres and ffmpeg

Four engine checks failed in a day, each on a change that did not touch it: the restart checks of `truehd_2/burnt`, `flac_2/plain` and `dts_6/burnt` (run 47323747426, shard 5; the record below of a restarted re-encode), the paused copy and the timed rise (merge-queue run 47347079955, shards 1 and 4; the next record below), and `TestAStoppedHelpersCoresAreFreeBeforeItsNextHeartbeat` (run 47363109122, shard 4: `not true by the bound: the seek's job to run`).

- Cause, the shape of CI: each engine shard ran two test processes on a 4-CPU runner, each with 2 ffmpeg slots and helpers (one 4K re-encode takes 4 cores), beside two Postgres, SeaweedFS and Garage. The rig's 3 s lease, with its 200 ms heartbeat, needs each renewal answered within 100 ms and gives a job up after 2.5 s without one. Shard 5 of run 47323747426 logged 114 heartbeat failures (`transcode heartbeat failed`, each counted once, from its `tests.json`; its console log repeats some, 165 lines). In run 47363109122 the failing check's jobs ran at 0.46 to 0.49x, and one got no helper for `no_room`.
- Changed: `.github/workflows/ci.yml` deals `internal/transcode` over twelve shards (`0of12` to `11of12`), each one test process; `rest` keeps four. No test script changed. The twelve hold 641 tests, the count `go test -tags integration -list '.*' ./internal/transcode` gives; estimated from `test/shard-times.txt`, each runs 1,398 s (23.3 minutes) of tests, against go test's limit of 45 minutes.
- Still exposed: the rig's lease. A Postgres pause of 2.5 s still gives a job up, and a test whose viewer only keeps watching gets no replacement. The rig at production's timings (a 10 s lease and 3 s heartbeat; branch `js-348`) is the remaining fix.

### 2026-12-04: two engine checks lost their job on a starved runner, and their viewers did not ask again

A merge-queue run (47347079955) failed two engine checks its change did not touch: `TestAPausedCopyFromS3ResumesAndMakesTheSameSegments/seaweedfs` (shard 1, `timed out after 30s waiting for the copy to stop at its lead`, after `transcode heartbeat failed` and `the renewal was not answered`) and `TestATimedRiseBacksOffAndEachFailedRiseIsLoggedNamingTheCeilingFromTheSecond` (shard 4, `timed out after 2m0s waiting for the worker's figure to fall`, at its first convergence, with no worker log). Both shards ran two processes on a 4-CPU runner, and both showed other tests' renewals timing out at the same minutes.

- Not the queued change. It (pull request 389) adds `internal/playback` tests, which run in the shard `rest` on a runner of its own; the six engine shards hold only `internal/transcode` (`test/shard.sh`), and it changes no test of that package and no shard list. What it changes that the engine imports only adds: a migration with an empty table, and new functions in `internal/collection` and `internal/store` for its own package. Those are why the engine shards ran at all.
- The paused copy, cause: the test. It asked for segment 0, then waited to see the copy paused with segment 1 recorded before its viewer went on asking. A waiting request keeps its viewer seen, but once answered nothing did, and the worker counts a viewer silent for its idle time (10 s here) as gone. Segment 1's record waited for the starved Postgres, so the test had not seen it 10 s after its request, and the paused job, rightly, ended as left behind (`stopping ffmpeg ... reason="its viewers have left it behind"`, 13.8 s after it started). The job's 10 s lease was not at fault.
- Forced, under `test/ffmpeg61.sh` on two CPUs: an 11 s wait between the request and the wait for the pause failed the unchanged test with the same message and line, on both stores. Changed: the viewer goes on asking from its first request; with the same forcing it passes. A build that never stops ffmpeg at its lead fails it (`timed out ... waiting for the copy to stop at its lead`), and so does one that ends a paused job whose viewer still asks (`the copy did not hold at its lead`).
- The sibling `TestAJobPausesAtItsLeadAndResumes` had the same order with an idle time of 5 s: a 6 s wait failed it (`timed out after 20s waiting for the job to stop at its lead`), and it is changed the same way and passes the forcing. The same two wrong builds fail it. `TestAJobLeftBehindBySeeksGivesBackItsSlot` and `TestAJobThatIsNotAHelperIsStillCountedAsDone` ask once and wait at most 20 s with the rig's idle time of 60 s, so their viewers cannot go silent inside the wait.
- The timed rise, cause: the test, shown by forcing; the failed run's log holds nothing from the worker, so it is not shown that it was this. The test gives its worker a lease of 2 s (so its gaps are 60 s and 120 s), and the cut margin is the cluster's 500 ms, so the job is given up when no renewal is answered for 1.5 s (the test's comment said 1.9 s). Its viewer only kept watching, which starts no job, so after a give-up no job ran and the figure could not fall.
- Forced: the running job's row held `FOR UPDATE` for 3 s, 3 s into the first convergence, failed the unchanged test with the same message, the job ended `the lease was not renewed in time` and none after it. Changed: the converging viewer asks for the film's segments one after another, as a player does, so its next request replaces a job given up; with the same forcing the job was given up, the viewer's request started its replacement at segment 1, and the test passed. A build whose timed rise does not back off still fails it (`the second rise came 1m0.2s after the figure was lowered again, before twice the first gap, 2m0s`). The test now prints its worker's log and jobs when it fails.
- Left exposed, not fixed here: every other rig test runs at the rig's 3 s lease, given up after 2.5 s without an answered renewal, and a test whose viewer only keeps watching (`playAs`, `keepWatching`) gets no replacement. The rig at production's timings (branch `js-348`, parked) narrows that; it does not change either cause above. A runner that stalls Postgres for 1.5 s again and again for the timed rise's whole 2 minutes still fails it.

### 2026-12-04: a restarted re-encode cut its later segments one frame late, and a replaced reference showed it

`TestASeekGetsItsSegment_truehd_2/burnt/seek` and the `through a helper's chunk` checks of `truehd_2/burnt`, `flac_2/plain` and `dts_6/burnt` failed in one pull request's run of the engine's shard 5 (run 47323747426, ffmpeg 6.1, two processes on the runner), on a change that touched no engine code: at the seam with the run from the start's neighbour, two audio packets doubled or shifted (`first difference at 187: 1043.97867 against 1043.95733`, `worst difference 42.667 ms`) and a video frame missing (`video: 288 against 287`).

- Cause, the application. `Command` forces keyframes with `-force_key_frames expr:gte(t,n_forced*4)`, and ffmpeg counts `t` from the first frame its encoder gets (`ref_pts` in `fftools/ffmpeg_enc.c`, 6.1 and 9.1 alike), not on the film's clock. A run that began at segment k puts each later keyframe on the first frame at or after its own first frame plus 4 s steps. The 23.976 fps frame grid drifts 4 ms against the 4 s grid each segment, so wherever a later segment's first frame sits closer to its time than segment k's did, the restart cuts it one frame (41.7 ms) late, and two AAC packets with it. A run from zero and a restart then disagree at that segment, against [engine/segments.md](engine/segments.md)'s "a segment depends on the spec and the segment number only".
- How the check met it. Postgres on the runner was starved (`transcode heartbeat failed`, `the renewal was not answered`), and the rig's 3 s lease gave up each failing row's reference run (`the lease was not renewed in time`): it was replaced by a job at 207 (`truehd_2/burnt`), 112 (`flac_2/plain`) and 174 (`dts_6/burnt`), so the reference's later segments came from a restart. The seeks and the helpers' segments were the right ones; the reference was cut late.
- Shown, with `Command` alone on the kit's film, on ffmpeg 6.1 (`test/ffmpeg61.sh`) and 9.1: a restart at 207 cuts every segment from 209 to 227 late but 218, and 236 and 237; restarts at 112 and 174 cut 226, 236, 237, 242 and 243 late and leave 227 right. That is each failure and each pass of the run: truehd's seek at 227 failed and flac's and dts's passed, and the helper checks failed at 236/237 and 242/243.
- The checks were right; the engine was fixed.
- What a viewer would have noticed: at a join between two runs (a seek playing into segments stored before, a helper's chunk meeting the viewer's job, a replacement after a failover or a lost lease), a doubled or missing frame and about 43 ms of sound doubled or missing, at about half of such joins (estimated from the drift, not measured on a player). A copy and its fallbacks place keyframes from the film's own times and were not affected.
- Found while fixing it: `-hls_time 4` has the same flaw. The muxer cuts at the first keyframe at least 4 s times the segments it has written past the run's own first packet, so with the keyframes right a restart left a boundary uncut wherever its frame sat closer to its time than the restart's, and every later segment came 4 s late.
- Found too: a restart took its first frame from a probe's times, which Matroska rounds to the millisecond, and from the file's start time. A frame a tenth of a millisecond before a segment's time (segment 25 of a 30000/1001 film) rounds onto it, and a run from the start counts from its picture's first frame, which can come after the file's start; either way the restart began a frame early.
- Changed: a restart finds its first frame by counting frames from the film's first, as a run from the start's expression does (`boundaryFrame`: the first frame N whose `N*F` is not below the segment's time, F the frame duration; one more probe, of the film's first frame), and its keyframe expression counts on that clock: `eq(n,0)+gte((round(t/F)+N)*F,(n_forced+k)*4)`. It compares the very double a run from the start computes, so a frame that lands exactly on a segment's time, as every boundary's does at 25 and 30 fps, is cut the same way by both; its first frame is always a keyframe, so a frame found otherwise cannot make a segment of its own. A run from the start keeps its expression. The muxer cuts at every keyframe (`-hls_time 0.001`) and x264 adds none of its own (`keyint=100000`). The output version is 8: a worker of 7 would store late cut segments under the new hash.
- Check, without a lost lease: `TestARestartCutsEverySegmentWhereARunFromTheStartDoes` (`internal/transcode`) restarts films of 24000/1001, 30000/1001, 60000/1001, 25 and 30 fps, and one whose picture starts 20 ms after its sound, where each of the faults above would show, and compares each later segment's frames and packets with a run from the start's. On the build before, the drifting rates and the late picture failed (`restart 3, segment 11 video: worst difference 41.709 ms`); with only the expression fixed, `-hls_time 4` made a segment of 8 s (`restart 3, segment 10 video: 95 against 191`); with the probe's time for the first frame, segment 25 of 30000/1001 and 60000/1001 was one frame long (`restart 25, segment 25 video: 119 against 1`).
- Forced, the run's failure: with the seek kit's reference made as a lost lease makes it (from the start to 207, then a job begun at 207), `TestASeekGetsItsSegment_aac_2` failed its seeks and helper checks on ffmpeg 6.1 with the run's numbers (`first difference at 187: 1007.98933 against 1007.96800`, `video: 288 against 287`); with the fix it passed, forced the same way. Unforced, every test of the seek kit's two files, the splice test and the new check passed on ffmpeg 6.1 and 9.1.
- Found by a review of the fix, and fixed in the same change: the film's first frame was looked for only within 2 s of the file's start, so a film whose picture starts later (a 40 s film, the picture 3 s after the sound) could not be restarted at all: every seek, helper's chunk and failover of it failed and the spec was refused for 30 s. Such a film is now restarted as before version 8, counting from the file's start, out of step with a run from its start (`TestAFilmWhosePictureStartsLongAfterItsSoundIsStillRestarted`; on the build before, `no video frame at 0.000s`). And the frames before a restart were taken from the count, not from the frame found, so a film with frames missing at a segment's time (24000/1001 without frames 10 to 12 of every 50, restarted at 10) had every later segment cut three frames late (`restart 10, segment 11 video: worst difference 125.125 ms`, a case of the check above); they are now counted from the frame found.

### 2026-12-04: a renewal's save ended under a held replica was lost, and the hold did not freeze it

`TestOnlyOneReplicaChecksSignInsAtATime` (`internal/people`) failed twice in one CI run of the change below (run 47287721004) with `two replicas sent the provider 2 renewals of one sign-in, want 1`.

- Cause, the test tool: `holdStatement` kept the held statement from Postgres but passed on at once what Postgres sent back. Postgres ended the first replica's idle transaction after 5 s and the replica was told then, while the check took it to be frozen. A frozen or cut-off process learns of it only when it resumes.
- Cause, the application: the replica's save of what the renewal learned failed, and nothing ran it again. Its pass ended, the grant stayed due, and the second replica, now free to check, renewed the same sign-in again. The renewed token itself was stored before, outside a transaction, so nobody was signed out; what the provider said of the person's groups was lost until the next renewal.
- Changed: `holdStatement` holds both directions of its connection until release, so the server learns at release that its transaction was ended. The tests that use it are unchanged. A renewal's save is run again when its transaction was ended (SQLSTATE 25P03, or the connection closing, which is how a pooler passes it on); each save orders itself against newer answers, so a second run changes nothing more. A renewed token replaces only the token read for the renewal (or itself), so a replica that resumes after another renewed the sign-in writes nothing.
- Checks, forced (`internal/people`, `frozen_replica_integration_test.go`): `TestARenewalSavedByAFrozenReplicaIsKeptWhenItResumes` holds the save until Postgres has ended its transaction; without the second run it fails with `the provider was asked to renew 13 times`. `TestASignInGoesThroughWhileAReplicaIsFrozenHoldingTheAccount` signs the person in through another replica meanwhile; without the 5 s setting the session is never ended and it fails with `Postgres to end the frozen replica's transaction did not happen within 10 minutes`. `TestAReplicaResumedAfterAnotherRenewedKeepsTheNewerToken` stops the first replica with SIGSTOP inside its token store, ends its turn's session as Postgres's keepalives would, lets a second replica renew, then resumes the first; without the comparison the next renewal presents the first replica's older token.
- Checked, the other saves of the sign-in check: a lost failure or verdict leaves the grant due, so the next pass asks the provider again and nothing is lost. Sign-in transactions are bounded by their 5 s wait, so a pause long enough for Postgres to end one had already failed it.
- Limits. While the replica holding the turn to check sign-ins is frozen with its connection standing, no sign-in is checked; the account list says `delayed since`.

### 2026-12-04: a worker frozen inside a claim stopped every other worker's checks

`TestAReaderResumedAfterAnotherTookItsFilmWritesNothing` (`internal/collection`) failed in a pull request's run with `no the film read by the second worker within 1m30s; last seen:` and nothing after it, on a change that touched no reader code.

- Cause: the application. Every claim of a check takes one advisory lock for all workers, in a transaction (`claimCopy`). The test stops the first worker as soon as its first probe runs, while that worker's other readers may still be claiming. One stopped between taking the lock and committing leaves its session `idle in transaction` with the lock held. Nothing in the server or the database's settings ends it, so every other worker's check claim waits behind it, and each reader asks for those first: no film is checked or read by anyone. A suspended or cut-off machine would do the same.
- Not shown: that the failed run was this interleaving; its log holds no sessions or locks. In 8 unforced runs the first worker's other claim transactions began from 8 ms before to 19 ms after the claim that started the probe.
- Forced, on the change and on `main`: the test holds the lock itself, adds a second film and scans, waits until a claim of the first worker waits for the lock, stops that worker and lets the lock go. The same message follows, with the first worker's session idle in transaction holding the lock and the second worker's claims waiting.
- Changed: every connection the server opens sets `idle_in_transaction_session_timeout` to 5 s (`internal/db`), by a statement once connected: as a startup parameter, PgBouncer refused the connection. So Postgres ends the frozen session and its locks go. The resumed worker's claim fails with SQLSTATE 25P03, which it logs at warn, and its loop goes on. The test above is unchanged.
- Check, forced: `TestAWorkerFrozenInsideAClaimHoldsNoOtherWorkerUpAndTakesNothingWhenResumed` (`internal/collection`). Without the setting it fails with `no reading of Frozen (2001).mkv within 1m30s`. A second check, for the engine's `helpers` lock, was left out: it refused a Play once in four runs on a loaded machine.
- Audited, every transaction for work other than the database's while open. An asset's put held its lock in a transaction: it now holds a shared session lock. `scan report` wrote to its reader inside its transaction: it now writes after. Still inside one: the sweep's delete of a segment, under the spec's lock that every Play of the spec takes after `helpers`. A session lock there would let a frozen sweeper stop every Play for good. A delete that outlasts 5 s now loses the lock while it is still in flight.
- A test's own pool does not have the setting: `dbtest.OpenDSN` replaces the connection's settings. A test of what it does runs a real server process.
- Limits. A process frozen with several transactions queued for one lock gives it up 5 s at a time for each (the engine's `helpers`; the collection check's readers now claim one at a time, so a frozen worker holds the claims up once). Session locks are no transaction and are not ended: the asset sweep's lock over a delete, which that source's puts, or every font put, wait for; the turns to sweep and to check accounts; the migration lock. A scan frozen for over 5 s inside a batch is stopped as failed, although its lease has not lapsed.

### 2026-12-04: a lossless fixture was refused by the statement written for it

Three Play checks that send a large film (`internal/playback`: an end or a sign-out on every replica, a link that can't be checked, a slow viewer) failed at Play with `device-cannot-play` on a right build, before reaching what they prove.

- Cause: the film is x264 at `-qp 0` so that its size is the same on every machine, and lossless H.264 is profile `High 4:4:4 Predictive` (ffprobe). The phone statement listed `constrained-baseline`, `baseline`, `main` and `high`, and Play matches the profile, as it must.
- Changed: the statement lists `high-4:4:4-predictive` too, reported to the lead as a change to a written check. Probe a fixture's profile and level before writing the statement that plays it.


### 2026-12-01: a wait for two blocked sessions could only ever see one

`TestTwoFinishesOfOneCodeAtOnceMakeOneSignIn` (`internal/people`) held a code's row and waited for two sessions blocked by the holder, and hung to its bound on a right build.

- Cause: `pg_blocking_pids` names direct blockers only. The second waiter on a row waits for the first, not for the holder. Seen in Postgres 18: the first waits on `transactionid`, blocked by the holder; the second on `tuple`, blocked by the first.
- Changed: `queueIn` counts every session waiting behind the holder, queued ones included. The test then fails on a finish that reads the code and deletes it without checking that it deleted it.

### 2026-12-02: a fixture made to a bitrate was smaller on a runner with more threads

`TestAFilmUploadedAgainInOtherPartsOrRenamedKeepsItsReading` (`internal/collection`) failed in a CI run with `the fixture is 11407186 bytes; want over 11 MiB`, on a change that touched neither.

- Cause: the fixture was encoded to 18 Mbps, and x264 comes out at a different size for each number of threads, which it takes from the machine's CPUs, and with several, from run to run. The noise is not the cause: with no seed given its frames were the same on each of 3 runs.
- Measured (ffmpeg 9.0.2 and 6.1 alike): 13.1 MB with 1 thread, 11.8 to 13.2 MB with 2 to 24, 11.6 with 32, 11.5 with 48, 11.3 with 64. The test needs 11,534,336.
- Forced: with the encoder given 64 threads, the unchanged test failed with the same message (11,336,751 bytes).
- Changed: a constant quantiser (`-qp 24`, 4 s): 18,549,066 to 18,549,070 bytes on 1 to 64 threads and both versions, 60% over what the test needs.
- Siblings, the other fixtures whose size a test depends on: `TestAFingerprintDoesNotReadTheFilm` needs over 8 MiB of a film made to 12 Mbps, measured 30.0 to 36.5 MB; the transcode rig's film (`-crf 28`, over 80,000 bytes needed) is 53 MB; the others use `-qp`, whose size did not move with the threads here.
- A fixture whose size matters is made with a constant quantiser, not to a bitrate.

### 2026-12-02: a browser lost half of a page's scripts when a container's address arrived

`TestABrowserSignsInAtTheProviderWithAPasskey/chromium/phone` failed in a CI run waiting for PocketID's passkey page: the browser stayed at `/settings`, which showed `Internal Error`. Its network record held `net::ERR_NETWORK_CHANGED` for four of the page's scripts.

- Cause: the harness. The host's end of a new container's network gets its IPv6 address about 2 s after the start (until then it is tentative), and Chromium, told that the machine's network changed, fails every request still waiting for one of its six connections to a host. The pass's own PocketID had started only a second or two before the sign-in. Neither PocketID nor the server was at fault.
- Shown: with 12 requests at once to a local server, starting one idle container failed the six that were waiting; the six on a connection were answered.
- Forced: with the PocketID container taken off its network and put back just before the browser started, and each of its scripts held 200 ms, both Chromium passes failed (28 and 40 requests aborted). With the wait below, the same forcing passed.
- Changed: `Pass.Run` waits until that address is no longer tentative before it starts the browser (`pocketid.Provider.AwaitHostNetwork`). A check that starts a container while its browser runs has the same exposure.
- Not covered: containers that something else starts or removes on the same machine while a browser runs. A CI runner has none; a developer's machine may, and `network.log` then shows `ERR_NETWORK_CHANGED`.

### 2026-12-01: a rescan test named the readers' own failures, and its films could not be read

`TestARescanReadsNoFileThatDidNotChange` failed in a merge-queue run: the report named `Nr 03` ("it is not a video that can be read"), `Nr 01` ("the store refused access") and `Nr 02` ("reading it failed"), though only `Nr 01` had been made unreadable.

- Cause: a test, in two parts. It made a film unreadable and scanned while the readers' first reads of its three films could still be to come, so a reader that read the now unreadable file recorded the refusal. And its films were `filmSet`'s random bytes, which are not a video: the readers' own first reads of them fail (`not a video`, `reading it failed`) and the report names them. It passed only when the scenario ended before any reader had claimed a film.
- Shown: with the first `-show_format` probe of every film held until the scan had run (a stand-in `ffprobe` in the worker's `PATH`), the unchanged test fails with the three lines above. With only a wait until the readers have nothing left to do, and the same random films, it still fails (the readers' failures are in the report whatever else happens). With real films and no wait, held the same way, it fails with `the store refused access` for the film made unreadable. With real films and the wait it passes, held and not held.
- Changed: the films are `smallFilm`s (three colours, so three films) and the test waits until the readers have nothing left to do before it makes one unreadable, and again after the rescan before it reads the report: the readers are asynchronous, so a report read right after the scan could not yet hold a re-read's line, and a scan that re-queued unchanged files passed the test (a build whose scan unchecks every listed file now fails it, because the readers never come to rest). The assertions are as they were.
- A film of random bytes is for tests about the scan. A test that says anything about what the readers did, or that the report holds no reading line, needs a real film.
- Siblings, over the whole of `internal/collection`: every test was run twice more, once with each first probe held until after the test's next scan (the readers late), and once with the readers made to finish after every scan (the readers early). The only failure was `TestARescanWritesNoTitleOrFileRowThatDidNotChange` with 50 films held 6 s each, whose wait outlasted its own bound; with a 2 s hold it passed. All other tests passed both ways. Why each is safe: the tests that start a worker, then change or make unreadable a file, assert titles, versions and narrow report lines (joined or split, hidden, held, waiting for films, a suggestion that films are gone), never a reading line, and a reader's refusal or find of a gone file cannot change those. The tests that take marks or states of the rows (`TestAFolderThatNamedAFileGoesOnNamingIt`, `TestARescanWritesNoTitleOrFileRowThatDidNotChange`) wait for the readers to be at rest. The tests that read the whole report (`TestAKilledReaderLeavesNoToolAndAnotherWorkerTakesOver`, `TestAStoreFaultOnARereadIsNotReportedOnceTheRereadSucceeds`, `TestTheReportSaysWhatWasReadOnce`, the reupload test) use real films and wait for the read first.

### 2026-12-01: a check still running saw a loss of its own

`TestAFilmFoundAgainThatVanishesAgainQueuesAnotherScan` failed once in a whole run of `internal/collection`: `no the loss within 1m30s`.

- Cause: its setup waited only for the one film it replaces, then removed three others whose first checks could still be to come. A check that finds its file gone before the scan has written the film as held rightly records that too. A held copy is not checked again, so more than one copy stayed missing and "exactly one" never came.
- Shown: with the first probe of one of the three held until the scan had run, it fails with the same message, all four copies missing, the replaced one among them: the awaited sighting was recorded.
- Changed: the setup waits until the readers have nothing left to do before it removes a film.

### 2026-12-01: a further scan was blamed for the readers' first checks

`TestAFolderThatNamedAFileGoesOnNamingIt/disk` failed again with `a further scan rewrote rows`.

- Cause: its scenario runs faster than the readers' 2 s poll. In 25 instrumented runs none of its three films had been claimed when the marks were taken, so whether the first checks fell between the marks and the comparison turned on timing. Forced between them, with a trigger logging every update of a file's row, the only writes were the three checks' commits; the scan wrote nothing.
- Changed: the test waits until no copy is unchecked or leased and no reading waits or is leased before it takes the marks.
- `TestARescanWritesNoTitleOrFileRowThatDidNotChange` took marks the same way with no such wait. It was not seen to fail by chance; with the first probes held until after the marks, it fails with `a rescan of an unchanged collection rewrote rows`. It now waits too.
- An instrument that writes has to be allowed to: the first trigger logged to a table the server's user could not write, so every check rolled back and looked like a reader that never ran.

### 2026-11-30: a check of a disguised subtitle file passed without the fix

A check that a manifest under a subtitle's name opens no other file passed on a build that didn't confine ffmpeg.

- Cause: its canary was named `.srt`. ffmpeg's DASH demuxer follows a manifest to a local file, but refuses a segment whose extension is not a media one, so the canary was safe for a reason the server had no part in.
- Changed: the canary is named `.mp4`. Without the confinement the conversion then returned the canary's text.
- A canary has to be one the tool would open if nothing of ours stopped it.

### 2026-11-30: ffmpeg read every Tags element a SeekHead named

A film whose second SeekHead named 300 Tags elements cost 331 requests of its store, with the description's own reads already capped. ffmpeg 9.0.2 reads each of them, and nothing bounded the requests a tool made of its input: the design's cap had not been built. The tools of one attempt are now capped at 64 requests and 2 GiB. On SeaweedFS the same film also showed a few resumed requests, which the cap does not count.

### 2026-11-30: a claim that wrote the file's row moved a background write into a check

`TestAFolderThatNamedAFileGoesOnNamingIt`, which expects a further scan to rewrite no row, failed 3 runs of 3 once the claim of a first read wrote the file's row at once. The row was written by a read running behind the scan, not by the scan. A first read now holds its lease on its reading only, and writes the file's row when it ends, as before. The check still takes its rows while reads may be running, so it can fail this way again.

### 2026-11-29: MP4 chapter parity exposed two ffmpeg timing details

Parity runs differed on UTF-16 names and on a track whose timescale differed from the movie's.

- Cause: after a BOM, ffmpeg reads `length / 2` UTF-16 units, not `length` units. Its edit-list reader also converts duration with `track timescale / movie timescale`, the reverse of the intuitive conversion.
- Changed: the parser follows those observed rules, and the parity fixtures cover both byte orders, unnamed entries and differing timescales on ffmpeg 6.1 and the current build.

### 2026-12-04: a paused copy's segment differed after the rig's short lease gave the job up

`TestAPausedCopyFromS3ResumesAndMakesTheSameSegments/seaweedfs` failed in a merge group with "segment 8 differs between a paused run and a run from the start".

- Cause: the rig's workers have a 3 s lease. A renewal timed out, the job was given up and its replacement started at segment 8. The test allows the replacement, but a copy spliced there is not byte for byte the copy run from the start.
- Application: not at fault in what the log shows.
- Changed: this test's workers have production's 10 s lease and 3 s heartbeat.

### 2026-12-02: GitHub shut a shard's runner down in the merge queue

The shard `rest` of a merge group ended after 26 minutes with "The runner has received a shutdown signal". 1506 results passed and none had failed, and the same shard had passed on the pull request just before, in 30 minutes.

- Cause: not known. A runner that runs out of memory and swap ends with this same message and no out-of-memory line (actions/runner-images#15202), so memory is neither shown nor ruled out.
- Changed: each integration shard prints the memory and swap left every 15 seconds, so a repeat shows whether they ran out. No check had failed, so the owner had the change queued again.

### 2026-12-02: the shards' cached packages could not be installed, run after run

`integration shard (1of6)` (run 46897674945) timed out in `test/apt.sh` after 5 minutes. The cache hit, `dpkg` refused `mesa-va-drivers` 25.2.8-0ubuntu0.24.04.4 on an image with `mesa-libgallium` ...04.5, and the mirror fallback stalled on the runner's Azure mirror.

- Cause: the cache directory was never emptied of anything. A cache restored from an older image failed `dpkg`, the fallback copied what it downloaded beside the old files, and the job saved both under the new image's key. The old drivers, only recommended packages from before `--no-install-recommends`, were never downloaded again and so never replaced. So every hit failed and went to the mirror, on `main` too, which showed only when the mirror stalled.
- Cause of the stall: the runner's sources name a mirror list (`/etc/apt/apt-mirrors.txt`), so the script's rewrite of the Azure address in the sources changed nothing.
- Found beside it, forced in a container: with a dependency missing from the cache, or an exact version that `dpkg` refused, the fallback stopped with `E: Unmet dependencies` instead of installing.
- Changed: cached video drivers and files older than what is installed are removed before `dpkg`; after a mirror install the directory keeps only what is installed; the mirror list is rewritten too; and the fallback repairs unconfigured packages first (`apt-get install --fix-broken`).
- A cache that every run falls back from still passes. Read the step's log for `installing from the mirror`.

### 2026-12-02: a renewal the test released had not applied when the test read its result

`TestRenewalUpdatesAccountsWhenLastGrantEndedWithPendingCode` (`internal/people`) failed in a merge-queue run on a 2-CPU runner, on a change that touched no sign-in code: `dev2 isOperator = true, want false (renewal should have updated accounts.groups despite ended grant)`.

- Cause: a test. It held the renewal's account lock on its way to Postgres, released it and at once made the second device and read its status. A comment said the device waits behind the lock, but a held statement has not reached Postgres, so nothing made it wait: the renewal had to win a race.
- Forced: with the release let go 3 s late, the unchanged test failed with the same message.
- Application: not at fault. With the second device made before the renewal applied, it was an operator until then and not after.
- Forced across the package, unchanged: a periodic check every 200 ms and every held step let go 1 s late failed five tests. This one, and four that leave a sign-in due on purpose and assert on it while the next check may start: `TestOlderRenewalDoesNotClearPendingGroupsRecheck`, `TestARenewalOverlappingADisagreeingSignInLeavesStatusUnconfirmed`, `TestNothingButAClearAnswerSettlesADisagreement` and `TestAWhollyOlderRenewalDoesNotSettleADisagreement`.
- Changed, this test: it waits for the check to end. So does the stale-renewal case of `TestOverlappingSignInsAndRenewalsKeepNewestOperatorStatus`, whose wait for "nothing due" held before the renewal had applied.
- Changed, the four: `endPassAndHoldChecks` queues for the right to check while the held pass has it, so none starts until the test says. `TestOverdueAccountCheckReportsDelayed` made a grant overdue under a running check; it now holds the checks first.
- Changed, the fakes: their ID tokens carry a groups claim naming none, so a sign-in leaves nothing due. A test of a missing claim takes it out. This closes the exposure of the entry below on `TestSubjectChangedOnRefreshKeepsTheAccount`.
- Under the same forcing the changed tree passed (the shard `rest`, which holds the package). Each of five wrong builds failed the changed tests it was run against.
- Rule of thumb: after releasing a held check, wait for the check's end (`awaitPassOver`), not for a state that may already hold. If it leaves something due, use `endPassAndHoldChecks`.

### 2026-12-01: the browser jobs' apt step spent five minutes downloading libraries the runner already had

In the first merge-queue run of the browser tier, `browser run (firefox)` failed in `test/apt.sh` after 5 minutes (`has timed out`), and `browser run (chromium)` passed it after 195 seconds. The step existed to install each browser's system libraries.

- Cause: the runner image already had them. Chromium's step: `2 upgraded, 0 newly installed, 21 reinstalled`, 7.6 MB, fetched at 51 kB/s from the runner's mirror (2 min 5 s); `--reinstall` in `test/apt.sh` downloads packages that are installed. Firefox's list had `libavcodec60`, which Playwright lists for media playback: it brought 31 new packages (ffmpeg's codecs) and 37 MB in all, which never finished. Firefox links no `libavcodec`: `libxul.so` only names it to `dlopen` when a page plays media, and the check does not.
- Shown: in a bare `ubuntu:24.04` container with the Firefox list less `libavcodec60` (107 packages installed, 106 `.deb` files, 37.9 MB, against 151, 150 and 68.2 MB with it), Playwright's Firefox ran the smoke check, desktop and phone, to the end.
- Not this tier's: the shards' `dpkg` failure in the same run (`mesa-va-drivers` 25.2.8-0ubuntu0.24.04.4 `depends on mesa-libgallium (= ...04.4)`, but the cached files also hold `.04.5`) comes from ffmpeg's package closure and a cache restored from an older runner image; `test/apt.sh` falls back to the mirror. Neither browser's list pulls `mesa-va-drivers`; Chromium's does pull `mesa-libgallium` (through `libgbm1`), so a cached Chromium install could have met the same mix.
- Changed: no apt step in the browser jobs. A library the image lacks fails `test/browser.sh`, with the browser's own message naming it and the command that installs it.

### 2026-12-01: a renewal that ran before the test made its check due was presented again a minute later

`TestSubjectChangedOnRefreshKeepsTheAccount` (`internal/people`) failed in a merge-queue run after 116.69 s with `the server presented refresh tokens [refresh-first refresh-other-person ... ], want the one it was given: [refresh-first]`: one `refresh-first` and 12 `refresh-other-person`. The same tree had passed twice.

- Cause: a test: the application did what the design says. A fake sign-in whose ID token has no `groups` claim leaves operator status unknown, so the server makes the account's grant due at once. The server's first check, which starts with the server, then renews it at any time, not only after the test's `makeChecksDue`. When that renewal ran after the test queued the other person's answer and finished before `makeChecksDue`, it stored `refresh-other-person` and scheduled the next check in 5 minutes, as the design says for a renewed ID token that names another person. `makeChecksDue` then made the grant due again; the next check, a minute later, presented the stored token, got a 500 (no answer queued) and, as for a lost answer, presented it every 5 s for the 60 s the provider accepts a rotated token: 1 + 12 presentations, in 116 s.
- Forced, with the test unchanged: the server's first check started 4 s late and `makeChecksDue`'s statement ran 10 s late (a starved runner), and it failed with the same message, 13 presentations, in 117.6 s. Alone and unforced it passes in 62 s, and with the provider answering 3 s late.
- Changed: the first sign-in of the test names its groups (an empty list: a groups claim that is present, even empty, counts as known to the server), so its grant is not due until the test makes it due. Under the same forcing it passed in 60.9 s with one renewal. A build that skips the subject check still fails it (`isOperator is true`), and so does a build that leaves the grant due after a mismatch (the same 13 presentations).
- A subject that changes on renewal does not end the grant: it is checked again in 5 minutes. The test's one presentation holds only inside that time.
- A test that signs in on the fake provider with no groups, and then counts or queues renewals while the server's own check runs free, has this exposure. `TestSigningOutOneDeviceLeavesTheOthersWhenOlderGrantsHaveExpired` is one, and no assertion in it depends on the count. Sign in with groups, or hold the checks as `serveWithChecksHeld` does.

### 2026-12-01: a seek's count of film bytes grew with how late ffmpeg's next request was answered

`TestWithTheTrackStoredASeekIntoALongCueReadsNoMoreOfTheFilmThanAnySeek/DVB` failed in a merge-queue run: with the track stored, a seek read 6,342,770 bytes of the film before its first segment, and three seeks without it 5,982,322 each. It had failed the same way once before, cause then unknown (`$JELLYSCALE_NOTES/docs/engine/earlier-test-failures.md`).

- Cause: ffmpeg leaves a request on the loopback input by making the next one, and the store goes on serving the first until it closes. The bytes counted include what was served meanwhile. All of the failure's extra 360,448 bytes were in reads of the file's head that ffmpeg left this way. Plain and stored-track seeks open the film at the same places.
- Forced: answering each later request 100 ms late took the count from 5,965,724 to 11,995,036 for both kinds. A 40 ms delay on the stored-track seeks alone failed all five cases of the unchanged server. With no delay, 30 seeks on 2 busy CPUs read from 6,057,142 to 7,040,694 bytes.
- Changed: the three checks of a seek, a failover restart and a helper's chunk inside a long cue now fail if the film's byte where the cue begins was served by the first segment. They failed on a server that stored the track and still opened the film at the cue. The new check misses extra reads elsewhere in the film. Other tests still compare byte totals.

### 2026-11-29: a crash's log line was taken for another test's

`TestPanicAfterPartialWriteIsARefusalAndAFailureLine` (`internal/contract`) failed once in a whole run with `no failure line naming the operation`. Its log held only `Failed a crash at long_answer_test.go:19 in stream-long`.

- Cause: a crash is counted and written a minute later, to whatever logger is then the default. The test waits for any line holding `Failed a crash at`, so the line of an earlier test's crash, due a few milliseconds before its own, can end the wait before its own is written. Tests added between the two widen that gap.
- Shown: with only those two tests and 200 ms between them, it fails every time.
- Changed: the test waits for `in panic-probe`, the line of its own operation; with the 200 ms gap it then passes. A test that waits for a counted line waits for one that names what it did.

### 2026-11-29: PocketID sometimes made a client with no secret

Two sign-in tests stopped in their setup with `PocketID made no client secret`, in a whole run whose other PocketID tests passed. Both passed when run alone.

- Cause: PocketID 2.19.3 answers its discovery document before its app settings, which it keeps in its database, have loaded. Until then the setting that gives a new client a secret reads as off. With a client made as soon as discovery answered, 10 of 60 had no secret; 5 s later, all 60 had one.
- Changed: the test container sets `UI_CONFIG_DISABLED=true`, so PocketID takes its settings from the environment at start; with it, and no wait, all 60 had a secret. All 48 settings and the discovery document were compared with a container without it and are the same. Settings can't be edited while it runs, which no test does.
- A test that needs another PocketID setting gives it as an environment variable.

### 2026-11-28: a helper test fails on a 16-CPU machine and passes on 4 CPUs

`TestAHelperWithAViewerLeftKeepsStoringAndEndsWithTheLastOne/one_seeks_forward` (`internal/transcode`) failed with `the helper was ended with a viewer at its chunk left: ... State:cancelled Err:a new viewer needed its slot`.

- On a 16-CPU machine with ffmpeg 9.0.2 it failed 10 runs of 10, both on the tree before the earlier server was removed and on the tree after. With ffmpeg 6.1 (`test/ffmpeg61.sh`) on the same 16 CPUs it failed 2 of 2.
- With ffmpeg 6.1 on 4 CPUs (`JELLYSCALE_TEST_CPUS=0-3`) it passed 3 of 3, and it passed in the two merge-queue runs of the same day whose records were read.
- Cause not found then: until it was, the advice was to run this test as CI does before reading its failure as a change's.
- Cause found 2026-12-01. The test's three one-slot workers were all busy at the seek: the first job and helpers for the chunks at 4 and 8. The helper it watched was the one at 8, which had stored nothing (its next segment, 8, already met "6 or later"). The seek cancels the first job (the viewer who stayed had been served segment 0 from the store, so their row named no job). The database then counts its slot free, but its worker hears of the cancel only at the check before its next store write, or at its next heartbeat (3s). The seek came about 0.25s after a heartbeat, the one that queued the helper at 8, so the next was about 2.75s away. The rig's queue timeout is 5s, and after half of it (2.5s) the waiting request stops the furthest helper (`makeRoom`): the watched one. The test passed only when segment 1 was stored first, which freed the worker about 2.35s after the seek.
- CPUs decide that order through ffmpeg alone (ffmpeg 9.0.2, one run each). Pinned to 4 CPUs, the whole run passed; so did a run on 16 CPUs with only ffmpeg pinned to 4. A run pinned to 4 with only ffmpeg given 16 failed as above. Inferred, not measured: with more threads ffmpeg holds more frames before it finishes a segment, and under `-re` each held frame takes real time. The "slower than real time" speeds in these logs (0.34x, 0.46x) were first-heartbeat readings of jobs paced by `-re`. Capacity played no part: each test worker declares one slot and has a fake kernel.
- The test now has five slots, so the seek takes a free one and nothing is preempted. It passed on 16 and 4 CPUs, and with ffmpeg's CPUs swapped both ways. It still fails, on 16 and on 4, against a build whose helper ends when any viewer is past its window (ffmpeg 9.0.2).
- With ffmpeg 6.1 (`test/ffmpeg61.sh`), the subtest passed 10 of 10 on 16 CPUs and 10 of 10 on 2 CPUs (`JELLYSCALE_TEST_CPUS=0-1`) with five slots; with the old three slots it failed 3 of 3 on 16 CPUs (not run on 2). The whole parent test failed, with the helper ended and a viewer at its chunk left, once on 16 CPUs and once on 2, against a build whose helper ends when any viewer is past its window.
- Not changed, and not reproduced with production timings: there half the queue timeout (3s) equals the heartbeat (3s). A cancel that lands just after a heartbeat, with no store write soon after and no other free slot, could stop a helper to make room that was about to be free.

### 2026-11-28: the lease fence test failed once

`TestAFenceRenewsOnlyTheJobThatAsked` (`internal/transcode`) failed once with `the jobs that stored nothing were renewed 1 times without the played job`, in a run of the integration tier with two slices of two processes each side by side on one 16-CPU machine (ffmpeg 9.0.2).

- Alone it then passed 10 of 10 on that tree, 10 of 10 on the tree before the earlier server was removed, and 3 of 3 with ffmpeg 6.1 on 4 CPUs.
- Cause not found. Unverified: a renewal for the played job's write, committed just before a heartbeat that had read the clock earlier, would show the other two leases moving without the played job's.

### 2026-11-28: on a starved machine, lease renewals run out and their jobs end

The test rig renews leases every 200ms, each renewal bounded at half that, on a lease of 3s (`newRig`). A machine that cannot serve a statement in that time loses leases that no change broke. Both failures were on one 16-CPU machine that was also running other test runs, with its swap nearly or wholly full.

- `TestAMidFilmRunDrawsTheCueAFilmFromZeroShowsAtItsCut`, VobSub: `jobs kept ending without the segment`. Its jobs logged `transcode heartbeat failed ... context deadline exceeded` and `lease was not renewed in time`, and so did a test in the slice's other process, with its own Postgres, in the same minute. The kernel ran out of memory about 100s later. On a quieter machine the whole test passed twice on the tree before the earlier server was removed and twice on the tree after, with no such line.
- `TestAJobSlowedByItsSourceReadLeavesTheFigureAlone`: `no job was running to show it`. Postgres logged one cancelled lease renewal 4.7s before the check. The test passed in the next run that reached it. Cause not proven: one cancelled statement doesn't show that the lease ran out, and the test printed no worker log.
- Before reading such a failure as a change's, look for those log lines in the whole run, and at the machine's memory and load.
- An out-of-memory kill anywhere in the service or scope that started a run can stop the run with it, without a test failing. The system journal says whether it did.

### 2026-12-01: a sweep test failed with two objects stored, on a runner with few CPUs

`TestAViewerWhoAsksForASpecBetweenTwoDeletesOfItsSweepKeepsEverySegmentTheirJobStores/posix/a_segment_already_deleted` (`internal/transcode`) failed in a PR run with `the job stored [.../0.mp4 .../init.mp4]: too few to take a viewer's request between the third delete and the rest`, after `transcode heartbeat failed ... timeout: context deadline exceeded`, `a finished segment is kept until it can be recorded ... the renewal was not answered` and `stopping ffmpeg reason="interrupted: the lease was not renewed in time"`. The seaweedfs and garage subtests of that run passed, and the code under test was unchanged.

- Cause: the test, not the application. It is the rig's lease again (the entry above): a worker whose renewals are not answered for 2.85s (a 3s lease less lease/20) ends its job, and each renewal is bounded at 100ms. The film's job ended with the segments it had stored, and the test counted them.
- Forced: a Postgres trigger that sleeps 150ms in every update of a running job's row once it has stored two segments, which only delays renewals (the test never reads a duration). The unchanged test failed 3 of 3 subtests with that message and that log. With the delay on every update from the start, it failed earlier, in the first fetch (`jobs kept ending without the segment`).
- Not reproduced by CPU load alone: with the test and its Postgres pinned to 2 CPUs under 6 busy loops, and to 1 CPU under 16, it passed with no heartbeat failure (why is a guess, not measured: Linux may serve a process that mostly waits first). So what stalled the runner's database for about 3s is not shown; a disk or memory stall, as in the entry above, would fit.
- Application: not at fault in what the log shows. Production bounds a renewal at 1.5s and cuts at 9.5s, and gives up on the same rule (the failover tests run workers with those timings; not re-run here). Not found: a rule that is too eager, or a missing retry (a failed renewal is retried at once and then every heartbeat/10 until the cut).
- Changed: the test's worker keeps production's timings (10s lease, 3s heartbeat) as other tests do. Under the same forcing it passed 3 of 3. It still fails 3 of 3 against a build whose sweep deletes the rest of a spec without asking again for a viewer. What this hides: a lease given up at 3s while a sweep is under test; the lease tests cover that with the rig's timings. A database stalled for over 9.5s still ends the job, and that is right.
- Not changed: 83 other uses of `r.worker(t, nil)` have the same 2.85s exposure when their job runs for seconds. The rig's default is one follow-up, decided after the pattern review, not 83 edits.

### 2026-11-29: a refused newcomer is admitted when the admission test is the first to use the kit's counter

`TestAWatchedFilmsHoldDoesNotDependOnWhichRowsAreLive/helpers_only,_on_both_workers_(...)/sdr1080` (`internal/transcode`) fails with `a refused newcomer changed the jobs`: a helper is cancelled and a job queued.

- Cause: `watchedBy` makes the watching viewer's play session id from the package-wide counter `specSerial`, as `%032x`, and the test asks for the newcomer as `psid(1)`, which is `%032x` of 2. When this subtest is the first in its process to use the counter, `costSpec` takes 1 and `watchedBy` takes 2, so the newcomer has the watcher's own session. `readCapacity` does not count a session's own viewing, so the film is held by no one else.
- Seen on the tree before the storage change: 1 failure in 15 runs of the test in one process, the first. On a later tree it failed alone and passed after one earlier test that uses the counter.
- It reached CI when added tests changed how `test/shard.sh` deals the package: no test before it in its process used the counter any more.
- Changed: `watchedBy` numbers its viewers from 2^32, which `psid` does not reach. It then passed alone.

### 2026-11-30: a UTF-16 chapter fixture hid names that were dropped

Chapter names written as QuickTime writes UTF-16, whose length counts the byte order mark, were all dropped, while the UTF-16 parity tests passed.

- Cause: the fixture wrote the number of UTF-16 units as the length, half the bytes a real entry states, so no fixture had a length that reached the end of its entry.
- Changed: a test writes the length as QuickTime does. ffmpeg reads that many bytes after the mark, two past the text, and stops at a NUL; the `encd` box Apple's tools append supplies one. Without it ffprobe adds a stray character from the next entry, which jellyscale does not copy.

### 2026-11-30: writing a row again did not change the order it is found in

A test of two copies of one reading meant to have the database give the second copy first, and passed against code that depended on the order.

- Cause: an update that changes no indexed column leaves the row's index entry where it was.
- Changed: the test takes the copy off the reading and puts it back, which makes a new index entry.


### 2026-12-07: a fallback encode's sound is 5 ms off at each join on ffmpeg 9.1

`TestAStreamWhoseIndexProvesWrongGoesOnInTheSameCodec` failed on `Wrong Shore`, `Wrong Reef` and `Wrong Inlet`: from the segment where the picture's encode begins, each segment's sound starts 5 ms before the sound before it ended, and the gap grows by 5 ms a segment. It fails the same way on `main` at be8f9c42 with this host's ffmpeg 9.1, which CI does not run, so no change of the branch's is its cause. Cause not found; CI runs ffmpeg 6.1, where it has not been seen.

### 2026-12-07: PocketID did not answer its discovery document within 90 s, once

`TestFirefoxGetsTheMP4sItMisreadsAsAStreamOfTheirOwnPicture` failed in a whole `internal/playback` run with "PocketID did not answer its discovery document within 90s", while the container's log showed it listening within 2 s. It passed when run alone, and its siblings in the same run passed. Cause not found; it has not recurred.

### 2026-12-07: the engine's checks held a start workers no longer begin from, and refused a film's failure where Play now does

The integration shards failed on the commit that added re-encoding, in the checks of admission, of capacity learning, and of a film whose own failure refuses it.

- Cause, the fixtures: a fresh worker starts at half the processors it may use, and the fixtures that must run a 3.2 core 4K HDR job from a fresh worker still gave it 4 processors, a start of 2. They now give it 8, and one caps the worker at 4 reference cores so a job at 3x cannot teach it 8; the two workers of the real-process check on 4 CPUs run with GOMAXPROCS=8 and the 4 they declare.
- Cause, the expectations: a job no worker holds alone, even with nothing else running, is refused `NoWorkerHoldsIt` (machines-too-slow at Play) and not `NoWorkerWithFreeCores`; a re-encode that fails for its file's own reason is counted against that revision of the file, so the spec is not remembered and Play refuses the film at FilmAttempts; and a job that stalls ends as nobody's fault and is not retried.
- Changed: the shared-admission and watched-film checks expect the new reason; the capacity fixtures give the worker the processors its job needs; the cut-segment, recovery and healed-cut checks expect the failure counted against the film, and the recovery check plays a second attempt to prove Play's refusal; the stalled-tool check expects no fault and the spec's memory.
- Shown, the mutations: with the refusal's `NoWorkerHoldsIt` case removed, the admission checks fail with "want NoWorkerHoldsIt"; with the start restored to the processors, the lone-worker and each-worker's-figure checks fail with "has 8 cores and 8 slots, want its start of 4 and 4"; with a re-encode's file failure left out of the count, the cut-segment and recovery checks fail with "0 films are counted as having failed"; with the stall returned as the worker's fault, the stalled-tool check fails.
- Not the branch: two copy cases of the input that ends early, "cut at segment 3, no frame of the place is left", fail on this host's ffmpeg 9.1 (one with "segment 2 does not end on a keyframe of the file: the keyframe index is wrong", one waiting past 90 s for the shim's hold). CI runs ffmpeg 6.1, where they passed on this commit.
