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
- **A commit Postgres has not finished is no answer.** While a renewal's commit waits (for the disk, say) it holds its job rows, so every later renewal waits behind it, though Postgres answers every read. A wait of 6.5 to 9.5 s, by where it falls in the 3 s heartbeat, ends every job the worker runs; each viewer's next request starts another. Forced with Postgres's syncs held for 10 s.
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
| AV1 fallback of a copy, SDR, 1080p / 4K | 1.2 / 1.6 |
| AV1 fallback of a copy, HDR, 1080p / 4K | 1.8 / 2.6 |
| A copy, its audio copied or re-encoded | 0.05 |

- A provisional price is a guess for a source nobody measured. It is high on purpose, and a sample from its job teaches a worker nothing (below).
- **Memory.** A 4K re-encode's ffmpeg peaked at a median 1.56 GiB (`maxrss` on the pinned image, 45 runs), and a 4K helper's at 1.65 GiB. A job is priced for memory by its type and source (`Spec.Price`), at the measured peaks with a margin:

| Job | Memory |
|---|---|
| Re-encode or helper chunk of a source of 576 lines or fewer | 160 MiB |
| Re-encode or helper chunk of a source up to 1088 lines (720p is priced here, unmeasured) | 850 MiB |
| Re-encode or helper chunk of a taller source, fallbacks of a copy included | 1.9 GiB |
| A copy, its audio copied or converted; a subtitle extraction | 100 MiB |

- **A helper holds its whole re-encode's memory.** Its ffmpeg holds the full frame and filter state, so it is charged the full figure, never the 0.65 share it takes of cores.
- **Scratch.** A job is priced 90 s of its stream on disk: its bitrate (a copy's, the whole file's; one whose file does not say, 128 Mbit/s) times the 60 s lead and a 30 s margin. Derived from the code, not measured: a copy removes each fragment once joined (`copy.go`, `gatherer.segment`), every job removes each segment once stored (`Worker.upload`), and a job pauses at its lead, looked at every 100 ms, so it holds the lead and what ffmpeg writes before the next look. The bytes a copy writes in all are its whole output, which is not what it holds at once.
- Real films, other codecs, image, font and chapter jobs, and several jobs at once on one worker are unmeasured for memory.

- Where a 4K HDR re-encode's CPU goes, per second of film on the reference machine: decode 1.19, scale 0.12, tone mapping 0.66, drawing a subtitle 0.00, encode 0.47.
- The AV1 fallback is priced from single-process SVT-AV1 4.3.0 on ffmpeg 9.1 (measured 0.66, 0.99, 1.00 and 1.63 CPU-seconds per second for 1080p/4K SDR and 1080p/4K HDR on 16 threads, priced with headroom at 1.2, 1.6, 1.8 and 2.6).
- The prices were measured on synthetic sources, which are easier than a film. The 1080p SDR row measured 1.36 CPU-seconds per second on a hard film (`spikes/picture-quality`), so that row is priced at 1.4.
- Copies are bounded apart from cores, at 32 per worker: a copy costs almost no CPU but still reads and writes a stream.
- Subtitle extractions (4 at once), image-track extractions (2) and chapter-picture jobs (2) have slots of their own and never take a transcode's room. A whole-film read must not make a viewer's subtitle wait.

## Admission

- **A job fits a worker** when the costs of the jobs it holds, paused ones included, and this one add up to no more than its capacity, and their memory and scratch to no more than its budgets.
- **Budgets are static.** A worker reads them once at its start and logs them (`transcode budgets`): memory is `worker.memory`, else the smallest `memory.max` of its cgroups, less 800 MiB kept for its slotted jobs (four subtitle, two image-track and two chapter-picture jobs at 100 MiB each) whatever the source; with neither it is 0, never the machine's whole memory, which the worker shares with what else runs there. Scratch is `worker.scratch`, else the space free in its scratch folder. A budget of 0 holds nothing, never everything, and the worker logs it as an error. A worker row of a release before budgets has 0, and the migration that adds them raises `minimum_revision`, so no such worker starts against the database. The same migration ends every job queued or running before it, which carries no charge; the viewer's next request starts it again, priced.
- **A start that does not fit is refused at once, and nothing running is stopped for it.** Memory or scratch short with a worker that would hold the job empty is `NoWorkerWithFreeMemory` or `NoWorkerWithFreeScratch` (Play: `machines-busy`); no worker's budget holding it even empty is `NoWorkerHasTheMemory` or `NoWorkerHasTheScratch` (Play: `cannot-convert-now`); a spec whose job cannot be priced is `JobNotPriced`, and no job of it starts.
- **Helpers give way only while the play they help stays healthy.** A new viewer's job takes the room of helpers, but never of one a live viewer near its end still needs: the viewer has less than 20 s (the fall-behind window, five segments) made from the segment it asked for last, and the helper's next segment is at or past the end of that made film and within those 20 s. A helper behind the viewer or the made film, as after a seek, or past the window, as for a paused viewer, gives way; a viewer that asks nothing for the idle time keeps nothing. Admission counts such a helper as held, so the start is refused rather than left to wait.
- **A play that no worker can hold is refused at once**, with the job's cost and the most any worker has free. Before this rule a job was admitted on a worker too slow for it and stalled at about 0.85 times real time.
- **A play is refused at once when no worker of this build's output version runs** (`NoWorkerOfThisOutputVersion`), where it was offered and its job left to wait 6 s for one and fail.
- **A job carries the output version its playback was planned on** (`Jobs.PlanSegment`), not the asking replica's, so only a worker making that output takes it; with none, its request ends as "no worker of the job's output version".
- **Two workers may hold together a re-encode neither holds alone** when each has 0.65 of its cost free. Capacity is what a worker keeps at 1.2 times real time, so 0.65 of the cost is 0.78 of real time, which is what each worker of the slowest measured pair made alone while the pair held 1.0 together. Admission stays on a pair (three slow workers are not combined). When a capable pair exists in the cluster but has no free room now, Play refuses with `machines-busy` (`503`, `Retry-After`) rather than `machines-too-slow`.
- **A queued, unclaimed job reserves its room once per viewer:** a single-worker job reserves its whole cost on the worker with most room; a shared job reserves 0.65 of its cost on both host and partner; another viewer joining the same spec reserves nothing.
- **Falling behind real time ends playback before the buffer runs dry.** Each report checks the contiguous made segments ahead of the viewer's position on Postgres's clock (skipping paused playbacks, finished films whose last segment is stored, forward seeks over 20 s, and playbacks that have already ended or gone silent). When less than 20 s of made film stays ahead and production has fallen more than 12 s behind wall time, the report ends the playback (`conversion-stopped`), cancels its live jobs, logs one warning (`a conversion fell behind real time and its playback ended`) — the first report more than the slack behind logs `a conversion is falling behind real time; its playback ends if it stays behind`, naming its job, item and spec; while at least 20 s of film stays ahead that warning is not repeated for the same stall (the playback's row marks it, so every replica agrees), a playback that recovers and falls behind afresh warns again, and the ending report warns once more before the end lines — increments `jellyscale_playback_fall_behind_total{cause}`, and records the cause on `spec_generations`. A live report whose sample, projected one report interval (10 s) ahead at the rate the span made film (clamped to [0, 1]) with the viewer playing on, would meet that end answers `204` with `Jellyscale-Ends-Soon: conversion-stopped`: a best-effort forecast that never holds back the end.
- **Cause follows the bottleneck.** Each worker tracks `Put` activity in `uploadWatch` and reports `transcode_jobs.slow_cause` on the lease keeper's own heartbeat goroutine and connection, so a slow `Put` blocking the upload loop cannot starve the cause write. A slow or failing made location records `cause = "store"`, names the made location in the operator warning, and causes Play to answer `cannot-convert-now` (`503`) for the store slow window; a CPU-bound pair records `cause = "machine"` with the workers that worked on the spec, causing Play to refuse that unchanged pair with `machines-too-slow` (`422`) until another worker joins or the generation rolls.

## How a worker learns what it holds

A worker's capacity is the cost it keeps at 1.2 times real time: **E = sum(cost × speed) / 1.2** over its running jobs.

- **A worker with a CPU limit starts at the whole limit** (a container's `cpu.max` as written, fractions too); **one without starts at half its processors**. The operator's ceiling wins either start if it is lower, and counts as written. A limit is what the worker was given: a job that wants more of it is throttled, its demand reaches the limit, and seven samples lower the figure, about 36 s after the job's first output (15 s before a job counts, then seven 3 s samples). A limit above the processors limits nothing and counts as none. Only cgroup v2's `cpu.max` is read. The start line's `quota` and `jellyscale_transcode_capacity_quota_cores` give the limit counted whole, or 0 for a half start.
- **On a CPU much slower per core than the reference machine, a whole-limit start admits more than the worker holds until its jobs show it.** With a limit of 8, the worker admits two 4K HDR re-encodes (3.2 each). If they run at 0.44x together, a playback is ended for falling behind about 25 s after its first output, before the figure lowers at about 36 s. A lone job at 0.88x falls behind only after about 100 s, so the figure lowers first. A restart repeats this, because the learned figure lives only in the worker's process. On such CPUs, set `transcodeCores`. Without a limit, half is honest: a fresh 4-core older worker would otherwise admit a 4K HDR re-encode that costs 3.2 reference cores and fall behind real time. It runs no benchmark: a start-up benchmark made workers register late, and requests timed out waiting.
- **It learns up, never above the CPUs it may use** (or the operator's ceiling below them), so a worker that starts below what it holds admits more as its own jobs show it.
- **It learns only from the jobs it runs**, one sample each heartbeat.
- **Speed is ffmpeg's own progress, never the rate segments reach the store.** With store writes held 5 s and 8 s, ffmpeg's speed read 2 to 3% lower, while the stored rate fell 12% and 44%.
- **A sample counts only when the worker is CPU-bound:** its transcode ffmpeg processes wanted (time on a CPU plus time waiting for one, from the kernel's scheduler figures) at least 0.9 of what the worker may use. Measured: every starved case read 1.86 or more; every case waiting on reads read 0.44 or less. Nothing between was measured.
- **A worker with no CPU limit also counts a slow sample from its jobs' own threads.** Without a `cpu.max` it may use every processor, which one job's ffmpeg never wants 0.9 of, so the rule above alone never lowered an over-assumed figure. Such a sample counts when every job under 1.2x has a thread that was runnable (on a CPU plus on a run queue, from its own `schedstat`) for at least half the window. A job that waits on its input or store is blocked, not runnable, whatever runs beside it. Measured on ffmpeg 9.1 x264 on a loaded 16-CPU host: input-paced jobs' busiest thread read 0.06 to 0.10; starved or CPU-limited slow jobs read 0.70 to 1.0. Nothing between was measured. A store that delivers just under what the CPU could make keeps threads busy and may count; the figure then falls to about what that job made. A job whose threads cannot be read never counts. A worker with a CPU limit keeps the demand rule alone, so a slow job that never wants 0.9 of the limit lowers nothing. The figure then stays at the whole limit for as long as its jobs want less. This includes a limit equal to the machine's processors, where one job rarely wants 0.9 of them. A lowering learned this way is logged with `evidence="per-job CPU starvation"`.
- **The kernel's run-queue time already includes time a CPU limit throttled the thread.** Adding the throttled time counts it twice.
- **A sample is void** when a job is paused at its lead, is under 15 s old, or just ended; when a copy's fallback encode runs (its CPU is 33 to 52% off its price); when a re-encode's source has a provisional price, whose speed would show the worker holding more than it does; when the worker's own extraction runs or ended in the last 10 s; or when the kernel's figures can't be read. The sampler logs why samples are being ignored (`transcode capacity samples ignored`, with the reason) when the reason changes, a count of the samples since the last such line every five minutes while one reason lasts, and no line a sample.
- **It moves only on evidence:** seven CPU-bound samples in a row with a job under 1.2x lower it to their mean, never below a quarter of its start (of half a whole-limit start, so a limit of 16 can still learn below the dearest row); three that show more raise it; a 10% dead band both ways.
- **A lowered figure no job has tested rises again by time**, the wait doubling each time a job shows the rise wrong.
- **Lowering ends no job.** A running job its worker can no longer hold alone becomes a shared one.
- **The figure counts only once it is stored**, where every replica reads it.
- One learned figure predicted the speeds of the other x264 rows within 10 to 14% on the same worker.

## What an operator has to do

- Run at least two workers, with the cost of the dearest film to spare between them.
- Look for `fault="this worker, not the film` in a worker's log, or `fault = 'worker'` on its rows of `transcode_jobs` (with `worker` and `error`): the worker's own machine failed those jobs, and the line says how (its working folder full, a media tool stopped, missing or broken, a limit on threads, files or memory). No film is refused for them. Films found at fault are apart, in `copy_failures` ([segments.md](segments.md)).
- Give a worker a CPU request equal to its limit, in whole cores. A limit above the request lets the kernel throttle the worker when neighbours are busy, which it meets as a slow CPU it cannot plan for.
- A worker that is to hold a 4K HDR re-encode alone needs about 4 to 5 current cores to itself. A fresh worker starts at its whole limit, so one limited to 3 CPUs starts at 3, above the 2.08 a share of that job needs; a worker with no limit starts at half its processors.
