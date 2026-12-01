# Testing

```sh
go test ./...                               # Tests that need nothing outside Go
test/integration.sh                         # Every Go test, with disposable Postgres, SeaweedFS, Garage and real ffmpeg
INTEGRATION_SHARD=0/6 test/integration.sh   # One slice, as CI runs it
test/ffmpeg61.sh go test -tags integration ./internal/transcode -run X   # Under ffmpeg 6.1, as CI
test/browser.sh                             # The browser tier: Chromium and Firefox, with disposable Postgres and PocketID
JELLYSCALE_BROWSERS=firefox test/browser.sh # One browser, as CI runs it
```

The scripts, shards and CI are described in [engine/test-history.md](engine/test-history.md), with every past failure that taught something.

## What a test is for

- A test proves what the server does for a viewer or an operator. Nothing else is tested: not documents, static content, generated files, CI configuration, the shape of source code, lists of fixtures, or the test tools themselves. A test tool proves itself by running.
- A test can fail. A bug's test is shown to fail without the fix.
- A missing dependency fails a test, naming what is missing. It never skips.

## Three tiers

- `go test ./...` needs only Go.
- A test that needs ffmpeg, Postgres, S3 or a font lives in a `*_integration_test.go` file tagged `//go:build integration`. The file name and the tag must agree: a mistyped tag hides a test without a skip.
- The integration tier needs Docker, and ffmpeg with libx264, libx265, libsvtav1 and libass, and a font.
- A test that needs a real browser lives in a `*_browser_test.go` file tagged `//go:build browser`, with the same rule for the name and the tag. The browser tier is the third; [below](#the-browser-tier).
- Disposable infrastructure only, on Docker-assigned ports. Never a service already running on the machine.

## The browser tier

A browser check proves what a person sees in a real browser: a page at the server's address, and the identity provider's own pages, including its passkey step. It exists so that nothing that reaches a browser is called working on the strength of Go requests alone.

- **Tool.** [Playwright](https://playwright.dev), the `playwright-core` package, version **1.65.2** (Apache-2.0, no dependencies, `npm audit` clean on 2026-12-01), pinned exactly in `test/browser/package.json` with `test/browser/package-lock.json` committed. It is the repository's only non-Go dependency, and nothing outside `test/browser/` uses Node. Browsers it installs for that version: Chrome Headless Shell 159.0.8154.6 (Playwright build `chromium_headless_shell-1255`), Firefox 159.0 (`firefox-1572`) and Playwright's ffmpeg (`ffmpeg-1013`, for its own video recording, installed with either). Safari and WebKit are not driven.
- **How a check is written.** A Go test (`*_browser_test.go`, package `internal/testenv/browsertest` has the harness and the one smoke check) calls `browsertest.Each`, which runs it for each browser `JELLYSCALE_BROWSERS` names and at two screen sizes: `desktop` (1280 by 800) and `phone` (390 by 844 with touch). It starts a `Stack`: Postgres (from the script), a PocketID, the real server, and a `Front`, the address a browser reaches the server at: HTTPS on `localhost` with a certificate made for the run, behind a proxy that rewrites `Host` to the server's own address, and plain HTTP on `localhost` on another port. A Node scenario (`test/browser/scenarios/<name>.mjs`) runs as a subprocess, drives the browser and asks the Go test, over a small HTTP control channel, to run named steps (`pass.Run(..., steps)`) that change the server's or the provider's state between two browser steps. `JELLYSCALE_BROWSERS` empty or naming a browser the tier does not drive is a failure, never an empty run.
- **Passkeys, with no person.** Chromium's own virtual authenticator, over the DevTools protocol (`WebAuthn.addVirtualAuthenticator`: resident key, user verification passing). Playwright's Firefox has none, so there Playwright's `context.credentials` answers the page's `navigator.credentials` calls: the page's script runs against it, and Firefox's own WebAuthn code is not exercised. PocketID is reached as `localhost`, because a WebAuthn relying party can't be an IP address. A scenario tells whether the provider asked for the passkey from the authenticator's signature counter, which rises by one for each assertion it signs (`passkeys.assertions()`).
- **A phone.** Chromium gets Playwright's `isMobile` as well as the viewport and touch. Playwright's Firefox refuses `isMobile`, so its phone pass is the same viewport and touch (touch events and a coarse pointer, which the smoke scenario asserts) and nothing else: no mobile user agent, no visual-viewport scaling. `navigator.maxTouchPoints` stays 0 in Playwright's Firefox with touch on.
- **A failed check** leaves, under `.results/<tree>/browser.d/<Test>-<browser>-<size>/` (or `$JELLYSCALE_LOG_DIR`): `page-<n>.png` for each open page, `console.log`, `network.log` (each request and answer), `error.txt`, `scenario.log`, `server.log` and `pocketid.log`. CI uploads them as `browser-logs-<browser>`.
- **What is never done.** Nothing passes or fails on a time. The 30 seconds Playwright waits for a page to show something only ends a hang. No retry, no skip and no longer wait fixes a failing check. A missing browser, Node, Docker or image fails and says which.
- **Running it.** `test/browser.sh` checks for docker, go, node 20 or later and npm, installs `test/browser` from the lockfile (`npm ci`), checks that each browser starts, and names what is missing with the command that installs it: `cd test/browser && npx playwright-core install chromium-headless-shell firefox`. It then runs the tier against a disposable Postgres, fails if any check did not run to its end in a browser and screen size it planned (`ran.txt`), and records `.results/<tree>/browser`. With `-run` arguments it runs just those and records nothing.
- **CI.** The jobs `browser run (chromium)` and `browser run (firefox)` (timeout 20 minutes each) run in the merge queue beside the integration shards, and the job `browser` is the required check: it fails if either failed or was cancelled, or if a browser left no record of its passes (`test/check-browsers.sh`). A pull request without the `ci:full` label passes it at once, as it does `integration`. `lint-and-unit` runs `go vet -tags browser` and compiles the tier. A push to `main` fills the browser cache (`browser-cache`). The check must be listed among the repository's required checks (branch protection lists `lint-and-unit` and `integration`; `browser` is added there by whoever owns the settings).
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
- **Run whole packages.** A change is verified by the whole of every package it touches, never by a name filter: filters repeatedly missed the test that failed.
- **ffmpeg 6.1 behaves differently.** CI runs the oldest supported ffmpeg, and a newer local one hides what it does differently. Run tests of ffmpeg arguments, probing or fixtures under `test/ffmpeg61.sh` before the queue does.
- **A test that shares a stack with earlier ones** can't assume a first play: stored output is reused. Run it in its whole package, not alone.
- **Concurrency needs real processes or real contention.**
- **A CI failure is never fixed with a skip, a retry or a longer timeout.** A test that fails beside others and passes alone is fixed at its cause.

## Recording a failure

A failure that taught something is recorded here, under this heading, with the date, what failed, the cause and what changed. A failure seen once and not explained is recorded too, with where its logs are. Never as an executable test of the test.

### 2026-12-01: the browser jobs' apt step spent five minutes downloading libraries the runner already had

In the first merge-queue run of the browser tier, `browser run (firefox)` failed in `test/apt.sh` after 5 minutes (`has timed out`), and `browser run (chromium)` passed it after 195 seconds. The step existed to install each browser's system libraries.

- Cause: the runner image already had them. Chromium's step: `2 upgraded, 0 newly installed, 21 reinstalled`, 7.6 MB, fetched at 51 kB/s from the runner's mirror (2 min 5 s); `--reinstall` in `test/apt.sh` downloads packages that are installed. Firefox's list had `libavcodec60`, which Playwright lists for media playback: it brought 31 new packages (ffmpeg's codecs) and 37 MB in all, which never finished. Firefox links no `libavcodec`: `libxul.so` only names it to `dlopen` when a page plays media, and the check does not.
- Shown: in a bare `ubuntu:24.04` container with the Firefox list less `libavcodec60` (107 packages installed, 106 `.deb` files, 37.9 MB, against 151, 150 and 68.2 MB with it), Playwright's Firefox ran the smoke check, desktop and phone, to the end.
- Not this tier's: the shards' `dpkg` failure in the same run (`mesa-va-drivers` 25.2.8-0ubuntu0.24.04.4 `depends on mesa-libgallium (= ...04.4)`, but the cached files also hold `.04.5`) comes from ffmpeg's package closure and a cache restored from an older runner image; `test/apt.sh` falls back to the mirror. Neither browser's list pulls `mesa-va-drivers`; Chromium's does pull `mesa-libgallium` (through `libgbm1`), so a cached Chromium install could have met the same mix.
- Changed: no apt step in the browser jobs. A library the image lacks fails `test/browser.sh`, with the browser's own message naming it and the command that installs it.

### 2026-12-01: a seek's count of film bytes grew with how late ffmpeg's next request was answered

`TestWithTheTrackStoredASeekIntoALongCueReadsNoMoreOfTheFilmThanAnySeek/DVB` failed in a merge-queue run: with the track stored, a seek read 6,342,770 bytes of the film before its first segment, and three seeks without it 5,982,322 each. It had failed the same way once before, cause then unknown ([engine/test-history.md](engine/test-history.md)).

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
- Cause not found. Nothing changed: until it is, run this test as CI does before reading its failure as a change's.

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

### 2026-11-29: a refused newcomer is admitted when the admission test is the first to use the kit's counter

`TestAWatchedFilmsHoldDoesNotDependOnWhichRowsAreLive/helpers_only,_on_both_workers_(...)/sdr1080` (`internal/transcode`) fails with `a refused newcomer changed the jobs`: a helper is cancelled and a job queued.

- Cause: `watchedBy` makes the watching viewer's play session id from the package-wide counter `specSerial`, as `%032x`, and the test asks for the newcomer as `psid(1)`, which is `%032x` of 2. When this subtest is the first in its process to use the counter, `costSpec` takes 1 and `watchedBy` takes 2, so the newcomer has the watcher's own session. `readCapacity` does not count a session's own viewing, so the film is held by no one else.
- Seen on the tree before the storage change: 1 failure in 15 runs of the test in one process, the first. On a later tree it failed alone and passed after one earlier test that uses the counter.
- It reached CI when added tests changed how `test/shard.sh` deals the package: no test before it in its process used the counter any more.
- Changed: `watchedBy` numbers its viewers from 2^32, which `psid` does not reach. It then passed alone.
