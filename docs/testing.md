# Testing

```sh
go test ./...                               # Tests that need nothing outside Go
test/integration.sh                         # Every Go test, with disposable Postgres, SeaweedFS, Garage and real ffmpeg
INTEGRATION_SHARD=0/6 test/integration.sh   # One slice, as CI runs it
test/ffmpeg61.sh go test -tags integration ./internal/transcode -run X   # Under ffmpeg 6.1, as CI
```

The scripts, shards and CI are described in [engine/test-history.md](engine/test-history.md), with every past failure that taught something.

## What a test is for

- A test proves what the server does for a viewer or an operator. Nothing else is tested: not documents, static content, generated files, CI configuration, the shape of source code, lists of fixtures, or the test tools themselves. A test tool proves itself by running.
- A test can fail. A bug's test is shown to fail without the fix.
- A missing dependency fails a test, naming what is missing. It never skips.

## Two tiers

- `go test ./...` needs only Go.
- A test that needs ffmpeg, Postgres, S3 or a font lives in a `*_integration_test.go` file tagged `//go:build integration`. The file name and the tag must agree: a mistyped tag hides a test without a skip.
- The integration tier needs Docker, and ffmpeg with libx264, libx265, libsvtav1 and libass, and a font.
- Disposable infrastructure only, on Docker-assigned ports. Never a service already running on the machine.

## Rules that came from failures

These classes of test caused most of the failures that reached the merge queue.

- **Mechanisms, not speeds.** No test passes or fails on a measured duration, a speed, or a ratio of two. Such a test passes on a developer's 16 cores and fails on a shared 2-CPU runner with a right build. Assert what happened: how many runs, which worker made which segment, the order of events. Log timings; don't assert them. A duration may only bound a hang, at ten times what a right build takes or more.
- **Force the interleaving.** A test of a race or an ordering holds the statement, waits for the lock wait, or stops the process at the step it names. A test that runs many rounds and hopes passes on a wrong build here and fails in CI.
- **Wait for your own state.** In a forced interleaving, every wait is for a state only the test's next step can end, asked of the one session it means, never of "any session that waits": background work asks for the same rows.
- **Leave the shared database as the migrations made it.** A trigger, function or setting a test adds is removed in a cleanup registered before it is made.
- **A test that shortens a production timing says what that could hide**, and when the claim is about how soon something happens, one test runs at the production timing.
- **Run whole packages.** A change is verified by the whole of every package it touches, never by a name filter: filters repeatedly missed the test that failed. Until the whole of `internal/transcode` fits an agent's time, run its unit tier and all of every file you touched or whose helper you changed; the merge queue runs the rest.
- **ffmpeg 6.1 behaves differently.** CI runs the oldest supported ffmpeg, and a newer local one hides what it does differently. Run tests of ffmpeg arguments, probing or fixtures under `test/ffmpeg61.sh` before the queue does.
- **A test that shares a stack with earlier ones** can't assume a first play: stored output is reused. Run it in its whole package, not alone.
- **Concurrency needs real processes or real contention.**
- **A CI failure is never fixed with a skip, a retry or a longer timeout.** A test that fails beside others and passes alone is fixed at its cause.

- **A rig runs at production timing.** Only a test about how soon something ends shortens a timing, and says so.
- **A test owns its state:** its own database, logger and counters. Nothing a test reads or changes lives for the whole process.
- **Never assert a count of bytes an asynchronous reader took.** Assert which ranges were opened.
- **A failed test leaves what explains it:** the rows, locks, logs and each statement's exact error.
- **Fix the class.** When a cause is proved, search for its siblings and fix them in the same change, or list each with why it is safe.

## Recording a failure

A failure that taught something is recorded here, under this heading, with the date, what failed, the cause and what changed. A failure seen once and not explained is recorded too, with where its logs are. Never as an executable test of the test.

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

### 2026-12-01: a renewal that ran before the test made its check due was presented again a minute later

`TestSubjectChangedOnRefreshKeepsTheAccount` (`internal/people`) failed in a merge-queue run after 116.69 s with `the server presented refresh tokens [refresh-first refresh-other-person ... ], want the one it was given: [refresh-first]`: one `refresh-first` and 12 `refresh-other-person`. The same tree had passed twice.

- Cause: a test: the application did what the design says. A fake sign-in whose ID token has no `groups` claim leaves operator status unknown, so the server makes the account's grant due at once. The server's first check, which starts with the server, then renews it at any time, not only after the test's `makeChecksDue`. When that renewal ran after the test queued the other person's answer and finished before `makeChecksDue`, it stored `refresh-other-person` and scheduled the next check in 5 minutes, as the design says for a renewed ID token that names another person. `makeChecksDue` then made the grant due again; the next check, a minute later, presented the stored token, got a 500 (no answer queued) and, as for a lost answer, presented it every 5 s for the 60 s the provider accepts a rotated token: 1 + 12 presentations, in 116 s.
- Forced, with the test unchanged: the server's first check started 4 s late and `makeChecksDue`'s statement ran 10 s late (a starved runner), and it failed with the same message, 13 presentations, in 117.6 s. Alone and unforced it passes in 62 s, and with the provider answering 3 s late.
- Changed: the first sign-in of the test names its groups (an empty list: a groups claim that is present, even empty, counts as known to the server), so its grant is not due until the test makes it due. Under the same forcing it passed in 60.9 s with one renewal. A build that skips the subject check still fails it (`isOperator is true`), and so does a build that leaves the grant due after a mismatch (the same 13 presentations).
- A subject that changes on renewal does not end the grant: it is checked again in 5 minutes. The test's one presentation holds only inside that time.
- A test that signs in on the fake provider with no groups, and then counts or queues renewals while the server's own check runs free, has this exposure. `TestSigningOutOneDeviceLeavesTheOthersWhenOlderGrantsHaveExpired` is one, and no assertion in it depends on the count. Sign in with groups, or hold the checks as `serveWithChecksHeld` does.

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

### 2026-12-01: a sweep test failed with two objects stored, on a runner with few CPUs

`TestAViewerWhoAsksForASpecBetweenTwoDeletesOfItsSweepKeepsEverySegmentTheirJobStores/posix/a_segment_already_deleted` (`internal/transcode`) failed in a PR run with `the job stored [.../0.mp4 .../init.mp4]: too few to take a viewer's request between the third delete and the rest`, after `transcode heartbeat failed ... timeout: context deadline exceeded`, `a finished segment is kept until it can be recorded ... the renewal was not answered` and `stopping ffmpeg reason="interrupted: the lease was not renewed in time"`. The seaweedfs and garage subtests of that run passed, and the code under test was unchanged.

- Cause: the test, not the application. It is the rig's lease again (the entry above): a worker whose renewals are not answered for 2.85s (a 3s lease less lease/20) ends its job, and each renewal is bounded at 100ms. The film's job ended with the segments it had stored, and the test counted them.
- Forced: a Postgres trigger that sleeps 150ms in every update of a running job's row once it has stored two segments, which only delays renewals (the test never reads a duration). The unchanged test failed 3 of 3 subtests with that message and that log. With the delay on every update from the start, it failed earlier, in the first fetch (`jobs kept ending without the segment`).
- Not reproduced by CPU load alone: with the test and its Postgres pinned to 2 CPUs under 6 busy loops, and to 1 CPU under 16, it passed with no heartbeat failure (why is a guess, not measured: Linux may serve a process that mostly waits first). So what stalled the runner's database for about 3s is not shown; a disk or memory stall, as in the entry above, would fit.
- Application: not at fault in what the log shows. Production bounds a renewal at 1.5s and cuts at 9.5s, and gives up on the same rule (the failover tests run workers with those timings; not re-run here). Not found: a rule that is too eager, or a missing retry (a failed renewal is retried at once and then every heartbeat/10 until the cut).
- Changed: the test's worker keeps production's timings (10s lease, 3s heartbeat) as other tests do. Under the same forcing it passed 3 of 3. It still fails 3 of 3 against a build whose sweep deletes the rest of a spec without asking again for a viewer. What this hides: a lease given up at 3s while a sweep is under test; the lease tests cover that with the rig's timings. A database stalled for over 9.5s still ends the job, and that is right.
- Not changed: 83 other uses of `r.worker(t, nil)` have the same 2.85s exposure when their job runs for seconds. The rig's default is one backlog item (BL-20261201-rig-worker-lease), decided after the pattern review, not 83 edits.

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

