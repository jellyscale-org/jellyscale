# Workers: leases, loss and capacity

Facts about how `internal/transcode` knows a worker is alive, what a job costs and what a worker can hold. See [README.md](README.md) for how to read this.

## Knowing a worker is dead

- **Two signals.** Each worker holds a Postgres session advisory lock on a connection of its own, which dies with the process, and each job has a lease (10 s) the worker renews.
- **The lock is exact on process death.** A killed process, an out-of-memory kill and a stopped container all close the connection, so a takeover comes 1.0 to 1.25 s after the kill. With real processes, from a kill to the replacement's first segment took 4.0 to 4.3 s; with the lease alone it took 13 s.
- **The lease is the fallback for what closes no connection:** a host that loses power, a kernel panic, a partition, or a proxy that keeps the server's end open. Then a job is taken over when its lease runs out, up to 10 s after the last renewal.
- **A shorter lease alone was not chosen.** It costs a write per job per second, takes a slow database or a stopped worker for dead, and still leaves the takeover a lease plus ffmpeg's start behind.
- **One reaper.** One worker at a time forgets dead workers, chosen by a one-row lease (2.5 s) that another worker takes when the reaper stops renewing. Every other worker only reads its own row. With every worker reaping, 50 workers cost 400 lock-table snapshots a second and 400 workers 3,200; with one reaper it is 8 a second at any size. Each snapshot briefly holds every lock-manager partition, so other queries feel it.
- **The reaper forgets a worker only when all three hold:** its lock is gone in two looks 0.5 s apart; the reaper holds its own lock in the same snapshot; the reaper has not lost its own lock in the last 10 s. A process that holds no lock (an `api` or `stream` replica) forgets nobody: it can miss an outage entirely and would forget live workers that are retaking their locks.
- **Losing the lock is not losing the job.** When Postgres restarts, every worker's lock connection ends at once. Each goes on with its jobs, claims nothing, takes the lock again, then looks for its own row. Only a row found gone stops its ffmpeg. So a Postgres restart or failover restarts no job.
- **A forgotten worker's jobs get half a second**, its running subtitle and picture jobs included. No replacement starts while the old ffmpeg runs.
- **A worker that lost a job stores nothing more for it.** The check before every write to the store is a renewal of the job's lease, sent after the ask and answered by Postgres; a database that does not answer counts as no. Every write also checks the worker's own clock against the renewal, so an answer that came late, or a worker stopped past its lease (SIGSTOP, a frozen VM), stores nothing when it goes on. What remains: a write already in flight can land. Harmless for video, whose content is the spec's; audio bytes can differ inaudibly.
- **A slow database is not a lost one.** A look or registration Postgres doesn't answer within its bound is no event: nothing is stopped or forgotten. A look that gives up costs the look's own connection, which is closed, and never one of the pool's.
- **A commit Postgres has not finished is no answer.** While a renewal's commit waits (for the disk, say) it holds its job rows, so every later renewal waits behind it, though Postgres answers every read. A wait of 6.5 to 9.5 s, by where it falls in the 3 s heartbeat, ends every job the worker runs; each viewer's next request starts another. Forced with Postgres's syncs held for 10 s ([../testing.md](../testing.md)).
- **Every job has an end.** A worker that loses its lease, can't renew it or shuts down kills its ffmpeg, half a second before the lease can lapse (9.5 s after the last renewal). The kernel kills it if the worker is killed.
- **One lease rule for every kind of job**, transcodes and subtitle, font, picture and image-track jobs alike. A renewal keeps a job only if Postgres finds its lease not yet lapsed on its own clock; a job whose lease lapsed is free for any worker to claim, its old worker's included, and never taken back by a renewal. A renewal answered as the worker's cut comes due moves the cut on, and the job goes on.
- **A worker claims work of any kind only while it holds its lock and its own row's session.** While it takes the lock again it goes on with what it has and claims nothing.
- **A worker's jobs work in a folder of its own** in the host's scratch folder (`$TMPDIR/jellyscale-scratch`), which it holds a file lock on while its process lives. Each job removes its own folder when it ends. A job paused at its lead or waiting its turn keeps its folder however long it waits: nothing judges a folder by its age. A worker that starts, and each sweep, removes the folders of the host's workers whose process has ended, which the kernel says by letting their lock go. A frozen worker's (SIGSTOP) is kept. A folder that could not be made is tried again at the next job, and one removed under a worker is made again.

The timings are expressions of one lease, the same for the whole cluster:

| Name | Of the lease | At 10 s |
|---|---|---|
| heartbeat | 3/10 | 3 s |
| counted (a worker only its lease vouches for) | 1 | 10 s |
| forgotten worker's jobs, cut margin, confirm gap, look bound | 1/20 | 500 ms |
| look period | 1/40 | 250 ms |
| reaper's lease | 1/4 | 2.5 s |
| retry of the lock | 1/200 | 50 ms |
| hold (after losing its own lock, a reaper forgets nobody) | 1 | 10 s |

## Connections and poolers

- **Each worker opens three connections beside its pool:** the lock's, one for the lease keeper, which a slow query of the pool's cannot block, and one its liveness looks go through. Measured: a worker holds three direct sessions. A look that gives up closes the connection it was sent on, so on its own it costs nothing else; on a pooled connection it costs the pool one. N workers use 3N direct connections. A process opens up to its pool plus three per worker it runs, so a stock Postgres (100) carries about 28 busy workers before `max_connections` is reached. A `max_connections` too small is never passed over silently for the lock or the keeper: both name the refusal in the worker's log, and a worker claims or keeps no job without them. A look's refusal is not logged; a worker whose look cannot get a connection stops being counted until it renews.
- **The lock's connection must be direct and session-mode.** Behind a transaction-mode pooler the lock belongs to whichever server connection the pooler chose, so a killed worker is not noticed (observed with pgbouncer 1.26.1). A worker that finds its lock missing while its connection stands says so in its log.
- **The main connection may sit behind a session-mode pooler, not a transaction-mode one:** hint listening and advisory locks taken in one statement and released in another need one server connection.
- **The 5 s idle-in-transaction timeout needs nothing set up on a pooler.** Each new connection sends it as a statement; PgBouncer refuses it as a startup parameter.
- **Sweeps hold their locks on a connection of their own** (`db.Lock`), as anything else that holds a lock across other statements should. Held on a pooled connection, a small pool waited for itself.
- **No spec's lock is held while a store is working.** A segment removal moves the spec on to a new generation under its lock and deletes the old one after it commits ([stores.md](stores.md)), so a store that is slow or stalls holds up no viewer and no job. The segment sweep's own lock, `sweep:segments`, is held across its deletes. That is harmless to viewers: it is a session lock on a connection of its own, outside any transaction, so the idle-in-transaction timeout never ends it; no request or job takes it; and another worker only tries it, and leaves the sweep to the holder. A stalled store holds up the next segment sweep, nothing else. The asset sweep, which is off, holds an asset's owner's session lock across its delete, which a job of that owner waits for.
- **Postgres's TCP keepalives, if set, drop a vanished host's lock sooner.** Then a worker that is alive but cut off can't be told from a dead one: two ffmpegs can run for one job for some seconds. The write check above is what keeps the second from storing.

## What a job costs

A job costs a fixed number of reference cores, decided by what it does to which source, the same on every replica and worker. The reference is a 16-thread AMD Ryzen 7 7800X3D with ffmpeg 9.0.2. A re-encode is priced by its source, not its output: the output is at most 1080 lines, but decoding and tone mapping a 4K source is the cost.

| Job | Cores |
|---|---|
| Re-encode of a 1080p SDR H.264 or HEVC source | 1.4 |
| Re-encode of a 4K SDR H.264 or HEVC source | 1.6 |
| Re-encode of a 1080p HDR H.264 or HEVC source, tone mapped | 2.0 |
| Re-encode of a 4K HDR H.264 or HEVC source, tone mapped | 3.2 |
| Re-encode of another codec (AV1, VP9, MPEG-2, VC-1, MPEG-4 ASP), 1080p or less | 3.2, provisional |
| Re-encode of another codec, above 1080p | 4.8, provisional |
| HEVC fallback of a copy, 1080p / 4K | 3.2 / 4.0 |
| AV1 fallback of a copy, SDR, 1080p / 4K | 2.0 / 2.4 |
| AV1 fallback of a copy, HDR, 1080p / 4K | 3.6 / 4.2 |
| A copy, its audio copied or re-encoded | 0.05 |

- A provisional price is a guess for a source nobody measured. It is high on purpose, and a sample from its job teaches a worker nothing (below).
- **Memory.** A 4K HDR re-encode, tone mapped to 1080 lines, peaked at about 1.5 GiB in ffmpeg on a 16-thread host (measured 2026-12-07, `-benchmark`'s `maxrss`: 1,538,152 KiB). A worker that runs one needs that much free memory beside the other work it holds.

- Where a 4K HDR re-encode's CPU goes, per second of film on the reference machine: decode 1.19, scale 0.12, tone mapping 0.66, drawing a subtitle 0.00, encode 0.47.
- The AV1 fallback is priced from ffmpeg 6.1, which uses about twice the CPU of ffmpeg 9 for the same SVT-AV1 arguments. x264 costs the same on both.
- The prices were measured on synthetic sources, which are easier than a film. The 1080p SDR row measured 1.36 CPU-seconds per second on a hard film (`spikes/picture-quality`), so that row is priced at 1.4.
- Copies are bounded apart from cores, at 32 per worker: a copy costs almost no CPU but still reads and writes a stream.
- Subtitle extractions (4 at once), image-track extractions (2) and chapter-picture jobs (2) have slots of their own and never take a transcode's room. A whole-film read must not make a viewer's subtitle wait.

## Admission

- **A job fits a worker** when the costs of the jobs it holds, paused ones included, and this one add up to no more than its capacity.
- **A play that no worker can hold is refused at once**, with the job's cost and what the workers keep: each one's capacity, or for a job no single worker holds, the most any has. The operator sees whether the machines are small, busy, or too few for a pair. Before this rule a job was admitted on a worker too slow for it and stalled at about 0.85 times real time.
- **A play is refused at once when no worker of this build's output version runs** (`NoWorkerOfThisOutputVersion`), where it was offered and its job left to wait 6 s for one and fail.
- **A job carries the output version its playback was planned on** (`Jobs.PlanSegment`), not the asking replica's, so only a worker making that output takes it; with none, its request ends as "no worker of the job's output version".
- **Two workers may hold together a re-encode neither holds alone** when each has 0.65 of its cost free. Capacity is what a worker keeps at 1.2 times real time, so 0.65 of the cost is 0.78 of real time, which is what each worker of the slowest measured pair made alone while the pair held 1.0 together. Admission needs a pair: once the film runs, every worker with room may help, but three slow workers are not added up.
- **No pair of workers could hold it** is `NoPairFastEnough`, answered `machines-too-slow`: waiting cannot help. A pair that could hold it but has no room now stays `NoWorkerWithFreeCores`, answered `machines-busy`.
- **One reservation per viewer.** A queued shared job counts 0.65 of its cost on each of the two workers it will use, not the whole cost on one and not the whole cost twice. Its own viewer's request reserves nothing more; a second viewer of the same film joins the queued job and writes no row. A job one worker holds alone counts its whole cost on that worker and nothing on another.
- **A queued, unclaimed job counts** against the worker with most room or those two shares, so two replicas don't both promise the last room.
- **A waiting viewer may stop a shared film's helpers**, the fewest that make its job fit and the furthest ahead first, never the film's own job. If it still does not fit it is `machines-busy`. The stopped film's job asks again at its next beat, keeps every stored piece, and its viewer is told and its playback ends only if the film as a whole then falls behind real time.

## How a worker learns what it holds

A worker's capacity is the cost it keeps at 1.2 times real time: **E = sum(cost × speed) / 1.2** over its running jobs.

- **It starts at half the CPUs the process may use** (a container's CPU limit as written, fractions too), or the operator's ceiling if that is lower and counts as written. Half is honest: a fresh 4-core older worker would otherwise admit a 4K HDR re-encode that costs 3.2 reference cores and fall behind real time. It runs no benchmark: a start-up benchmark made workers register late, and requests timed out waiting.
- **It learns up, never above the CPUs it may use** (or the operator's ceiling below them), so a worker that starts below what it holds admits more as its own jobs show it.
- **It learns only from the jobs it runs**, one sample each heartbeat.
- **Speed is ffmpeg's own progress, never the rate segments reach the store.** With store writes held 5 s and 8 s, ffmpeg's speed read 2 to 3% lower, while the stored rate fell 12% and 44%.
- **A sample counts only when the worker is CPU-bound:** its transcode ffmpeg processes wanted (time on a CPU plus time waiting for one, from the kernel's scheduler figures) at least 0.9 of what the worker may use. Measured: every starved case read 1.86 or more; every case waiting on reads read 0.44 or less. Nothing between was measured.
- **The kernel's run-queue time already includes time a CPU limit throttled the thread.** Adding the throttled time counts it twice.
- **A sample is void** when a job is paused at its lead, is under 15 s old, or just ended; when a copy's fallback encode runs (its CPU is 33 to 52% off its price); when a re-encode's source has a provisional price, whose speed would show the worker holding more than it does; when the worker's own extraction runs or ended in the last 10 s; or when the kernel's figures can't be read.
- **It moves only on evidence:** seven CPU-bound samples in a row with a job under 1.2x lower it to their mean, never below a quarter of its start; three that show more raise it; a 10% dead band both ways.
- **A lowered figure no job has tested rises again by time**, the wait doubling each time a job shows the rise wrong.
- **Lowering ends no job.** A running job its worker can no longer hold alone becomes a shared one.
- **The figure counts only once it is stored**, where every replica reads it.
- One learned figure predicted the speeds of the other x264 rows within 10 to 14% on the same worker.

## When a film falls behind

- **The report decides, from Postgres alone.** One sample per playback is kept on its row: the end of the run of stored pieces from the segment the viewer's last reported position is in, and when it was taken. A report starts a sample (kept until a seek or the end) and later reports judge the rate the film made over that span once it is at least 20 s: a playback ends `conversion-stopped` when the film ahead is under 20 s and the film made less than real time across the span by more than three 4 s pieces — the made end counts whole pieces, so one piece may be uncounted and one may be in flight. A film at real time is never read as behind; a dip shorter than the window ends nothing, and a report that moves the position by more than the window starts a new sample, so a seek is never read as a fall-behind.
- **The cause is written where every replica reads it.** A worker's job row carries `slow_cause` (`machine` or `store`), decided while it runs from how far ffmpeg's picture is ahead of the pieces stored while ffmpeg's own speed is above real time, and at its end from ffmpeg's speed against the stored rate once it has stored a piece, or from a job that ended failing on the made location itself. A stalled ffmpeg has no speed above real time, so its stall is the machine's. The stored rate is counted over the time ffmpeg ran, not the job's whole life, and the made store is the cause only when its rate is under real time and well under ffmpeg's. A job that stored nothing never met the made location, so it is the machine's. The report's end and the stream's own end write it on the spec's record with the workers that were running. A store-caused end makes the next Play `cannot-convert-now` for 20 s; a machine-caused one refuses the same shared pair `machines-too-slow` until a worker joins or a share frees, and a share freed by any of the film's own jobs lifts it. No new reason or field.
- **One warning line per end**, with the spec hash, the workers, the film ahead, what was made, the shortfall and the cause; `jellyscale_conversion_falls_behind_total{cause}` rises by one. No title or path is written.

## What an operator has to do

- Run at least two workers, with the cost of the dearest film to spare between them: each needs 0.65 of its cost free. One worker refuses a film that is too heavy for it alone `machines-too-slow`.
- Look for `fault="this worker, not the film` in a worker's log, or `fault = 'worker'` on its rows of `transcode_jobs` (with `worker` and `error`): the worker's own machine failed those jobs, and the line says how (its working folder full, a media tool stopped, missing or broken, a limit on threads, files or memory). No film is refused for them. Films found at fault are apart, in `copy_failures` ([segments.md](segments.md)).
- Read `jellyscale_store_requests_total{location,operation,result}` and `jellyscale_store_bytes_total{location,operation}` for the source's and the made store's traffic, and `jellyscale_transcode_check_opens_total{location,result}` for a helper's chunk checks. No process serves `/metrics` yet, so today the warning line and the job rows are the record; the scrape endpoint is planned on JS-328.
- Give a worker a CPU request equal to its limit, in whole cores. A limit above the request lets the kernel throttle the worker when neighbours are busy, which it meets as a slow CPU it cannot plan for.
- A worker that is to hold a 4K HDR re-encode alone needs about 4 to 5 current cores to itself. A fresh worker starts at half its limit, so one limited to 3 CPUs starts at 1.5, under the 2.08 a share of that job needs: it shares one only once it has learned up, and a worker that is to share one from its first play needs a limit that starts above 2.08, so 5 CPUs or more.
