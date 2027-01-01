# Configuration, roles, and server image

## What you provide

- Postgres, with its password and, for TLS, its CA certificate. jellyscale turns JIT off on its own connections (`SET jit = off` on each new one), so a `jit` set on the server, database or role does not apply to them; other clients of the database keep yours.
- An identity provider: set it up first ([sign-in.md](sign-in.md)).
- Where films are kept (a disk mount or an object store), and where made files go (`made.location`).
- One HTTPS address.
- A published release image (`ghcr.io/jellyscale-org/jellyscale`, pinned by digest from `release.json`), or an image built from a commit ([The server image](#the-server-image)); record its digest with the deployment ([backup-restore-and-removal.md](backup-restore-and-removal.md)). The `Dockerfile` builds it with what it needs: `ffmpeg` 9.1 (what CI tests), `fontconfig`, a font and CA certificates, and runs as a non-root user.
- A web client image (such as Octave Web), if you want a web UI.

## Configuration

One file, read by every role with `--config FILE`:

```ini
listen = 0.0.0.0:8420
metricsListen = 0.0.0.0:9091
publicAddress = https://films.example.org

database.host = postgres.example.svc
database.port = 5432
database.name = jellyscale
database.user = jellyscale
database.caFile = /etc/jellyscale/db-ca/ca.crt

identity.issuer = https://id.example.org
identity.clientId = jellyscale
identity.operatorGroup = jellyscale-operators

location.films.kind = disk
location.films.path = /films
location.made.kind = s3
location.made.endpoint = http://object-store.example.svc:3900
location.made.bucket = made
location.made.region = garage
made.location = made
```

Secrets come from the environment only:

| Variable | Roles |
|---|---|
| `JELLYSCALE_DATABASE_PASSWORD` | all |
| `JELLYSCALE_IDENTITY_CLIENT_SECRET`, `JELLYSCALE_IDENTITY_SEAL_KEY` | `api` |
| `JELLYSCALE_LOCATION_<NAME>_ACCESS_KEY_ID`, `..._SECRET_ACCESS_KEY` | `worker`, `stream`, and `api` (made location only, optional) |
| `JELLYSCALE_TMDB_API_KEY` (optional) | `api`, `worker` |
| `JELLYSCALE_DISCOVERY_HINT_TOKEN` (optional) | `api` |

`JELLYSCALE_DISCOVERY_HINT_TOKEN` enables the operator-only remote watcher hint endpoint on `api` ([collection.md](collection.md#remote-watcher-hint-endpoint)); it is never read from the configuration file (a `discovery.hintToken` line is refused), must be at least 32 characters without whitespace or control characters, and leaves the endpoint disabled when unset.

`JELLYSCALE_TMDB_API_KEY` is never read from the configuration file; a `metadata.tmdbKey` line is refused. Set on `worker`, it lets the worker cache TMDB facts for films, shows and episodes, posters and wide pictures of films and shows (given only to a title with none of its own), and episode stills in the made location under `metadata/posters/`, `metadata/backdrops/` and `metadata/stills/` ([collection.md](collection.md#tmdb-facts-pictures-and-episode-stills)); the worker then needs outbound HTTPS to `api.themoviedb.org` and `image.tmdb.org`. Set on `api`, it also lets signed-in operators fetch ordered match suggestions, serve suggestion posters, and apply or reset a title's chosen match; `api` shares the Postgres-backed 4 request/second search budget with `worker`, reads the shared cooldown, and writes it only on a real provider HTTP 429 (suggestion poster fetches are concurrency-bounded per `api` replica and are not paced on the API search slot). Giving `api` access to the made location (never the films locations) lets applied and reset matches store updated posters, backdrops, and stills immediately; operators using object storage may give `api` separate S3 credentials scoped to the `metadata/` prefix. Without made access on `api`, artwork updates are deferred to the worker while old artwork is cleared right away. `api` then needs outbound HTTPS to `api.themoviedb.org` and `image.tmdb.org`. A v4 Read Access Token is recommended where available: it stays in API `Authorization` headers and is never sent to the image CDN. Only one worker replica enriches at a time through a Postgres advisory lock while standby replicas serve other work; the 4 request/second budget, provider-wide cooldown and request slot are shared in Postgres. Unset, enrichment and match suggestions stay disabled and make no calls.

`metadata.language` is optional: an ISO 639-1 language tag (such as `en-US` or `pt-BR`) sent to TMDB for titles and metadata facts. Unset, it defaults to `en-US`. Keep the same value on every `api` and `worker` replica and restart them after a change; changing it refreshes non-manual cached titles automatically. Every role and command that reads the file refuses a key its release doesn't know, so upgrade all of them before you add `metadata.language`, and remove the line before rolling back.

`playback.accountLimit` is optional: the most live playbacks one account may hold at once, across its signed-in devices, as a whole number above 0 such as `4`. Unset, there is no limit. The `api` role reads it when it starts, so after a change restart every `api` pod and keep the same value on all of them; it applies to Plays asked after that and ends no playback that is running ([Playing films](playback.md#limiting-playbacks-per-account)). Every role and command that reads the file refuses a key its release doesn't know, so upgrade all of them before you add the line, and remove the line before rolling back.

`people.profileLimit` is optional: the most people one account may list, the first included, as a whole number above 0 such as `6`. Unset, it is 10. A person a device removes leaves the list at once but is kept until you purge them, so an account keeps at most four times the limit in all, the removed ones included ([Removed people](sign-in.md#removed-people)). The `api` role reads it when it starts, so after a change restart every `api` pod and keep the same value on all of them; it applies to additions asked after that and removes no one, so an account already over a lowered limit keeps its people and can still rename them, but adds none until it is under it. A limit of 1 lets no account add a person. A device that adds a person over the limit, or past that most kept, is refused with `too-many-people`, which tells the viewer to ask you. Every role and command that reads the file refuses a key its release doesn't know, so upgrade all of them before you add the line, and remove the line before rolling back.

`scan.interval` is optional: how often workers run a scheduled scan across the cluster, as a Go duration between `1s` and `168h` (such as `5m`, `15m`, or `1h`), or `off` to disable scheduled scans. **Unset, scheduled scans run every `15m` by default.** Workers coordinate through Postgres so one interval produces one scan across all replicas. Keep the same value on every worker and restart workers after a change. Every role and command that reads the file refuses a key its release doesn't know, so upgrade all of them before you add `scan.interval`, and remove the line before rolling back ([Scanning](collection.md#scanning)).

`location.<name>.watch` is optional, on a films location only: `auto` (default when unset), `on`, or `off`. Under `auto`, Linux workers watch locally watchable filesystems (`ext4`, `xfs`, `btrfs`, `zfs`, `tmpfs`, `overlayfs`, `f2fs`, `bcachefs`) with `inotify` and fall back cleanly on `nfs`, `cifs`/`smb`, `smb2`, `9p`, `ceph`, `fuse`, unknown filesystem types, and `kind = s3`. `on` explicitly opts in a disk location (such as single-host `mergerfs`) and is refused for `kind = s3`. `off` disables watching for that location. Setting `location.<name>.watch` does not change worker location fingerprints. Every role and command refuses unknown values, so upgrade all roles before adding `location.<name>.watch`, and remove it before rolling back ([Local disk watching](collection.md#local-disk-watching)).

`location.<name>.prepareSubtitles` is optional, on a films location only: `auto` (default when unset), `on`, or `off`. Under `auto`, local disk locations proactively prepare embedded text tracks, beside-text files, and forced, SDH/accessibility, and default cue-less bitmap tracks (skipping indexed MKV bitmap tracks and never pre-rendering PNG packs) after inspection; shared storage ([`backgroundReadLimit`](#background-read-limit)) does the same with one full-file read per location cluster-wide at a time; `kind = s3` prepares beside-text files only and skips full-file embedded subtitle reads to avoid surprise egress charges. The same policy drives a bounded, resumable background backfill for already-inspected existing libraries at lower priority than newly discovered media and viewer requests, skipping copies whose preparation watermarks already match and yielding to viewer subtitle extractions, live transcodes and, on shared storage, active playback. `on` explicitly opts in to full-file embedded proactive subtitle preparation and backfill (including on `kind = s3`); `off` disables all proactive subtitle preparation and backfill for that location, and workers drop passes already queued for it; one already running ends when its worker restarts (viewer-requested extraction still works on demand). Setting `location.<name>.prepareSubtitles` does not change worker location fingerprints and does not require `made.budget`. Every role and command refuses unknown values, so upgrade all roles before adding `location.<name>.prepareSubtitles`, and remove it before rolling back.

### Background read limit

`location.<name>.backgroundReadLimit` is optional, on a films location only: a whole number of MB/s from `1` to `100000` (1 MB is 1,000,000 bytes), or `off`. It is the total, across all workers, at which background work reads whole films from that location: subtitle passes ahead of time, counts of films' peak bitrates, and copies made ahead of time ([`prepare`](#configuration)). **Unset, it is `20` on shared storage; local disks and object storage have none.** Shared storage is a disk location whose folder, or any mount below it, is on a filesystem that can't be watched (`nfs`, `cifs`/`smb`, `smb2`, `9p`, `ceph`, `fuse` or an unknown type). A worker looks at the mounts when it starts, so restart workers after mounting or unmounting below a location.

Under a limit, a location has one such read at a time. Work a viewer waits for is never limited, stopped or made to wait for a turn, and a pass a viewer comes to wait for runs at full speed from then. A count a Play asked for gets the turn before backlog passes. A copy holds the turn until it is made or stopped for a viewer, which can be hours: passes and counts there wait for it, the next episode's included, and while a backlog of passes is queued it usually gets the turn before a copy does. With `off`, copies take no turn.

Background reads also make way for viewers, with a limit or without one. On shared storage, while anyone plays through Jellyscale and for 5 minutes after a playback ends or its app stops reporting, no subtitle pass, no count nobody asked for and no copy made ahead of time starts, and those under way are stopped within about a second. A pass or count starts again from the beginning later; a copy keeps what it made and goes on from there. A conversion or a viewer's subtitle request stops passes on any location. A count a Play asked for goes on, under the limit. `off` removes the limit: shared storage then still has one read at a time, and no count starts during playback, even one a Play asked for.

Jellyscale can't see other programs or servers reading the same storage, so the limit is what leaves them room. Locations on one server or disk each have their own total. Reading a newly found film and converting one are not limited. The startup log of each worker names the limited locations. Keep the same value on every worker and restart workers after a change. Every role and command that reads the file refuses a key its release doesn't know, so upgrade all of them before you add the line, and remove the line before rolling back.

### Checking configuration

`jellyscale location check --config FILE` validates the configuration file and required environment variables, checks that every declared location answers, and fetches and validates the identity provider's OpenID Connect discovery document (`/.well-known/openid-configuration`) using the same HTTPS, redirect, issuer, and required-endpoint (`authorization_endpoint`, `token_endpoint`, `jwks_uri`, and optional `userinfo_endpoint`) rules as `api`. It writes nothing, prints no secrets or provider response bodies, and exits `0` only when all checks pass.

## Roles

Each is a Deployment of the same image.

| Role | Command | Needs | Memory limit used |
|---|---|---|---|
| `api` | `jellyscale api` | Postgres, identity secrets. Reads no films. Ready when `GET /api` answers 200. | 512 Mi |
| `worker` | `jellyscale worker` | Postgres, every location, the films mounted read-only, writable `/tmp` (4 Gi). Serves no client port. | 4 Gi |
| `stream` | `jellyscale stream` | Postgres, every location, the same film mounts at the same paths. At least 4,096 open files. | 512 Mi |

All run with a read-only root filesystem, `HOME=/tmp` and a writable `/tmp`. On bare metal, give each worker its own scratch folder: workers sharing a `/tmp` share its space.

The worker process is non-dumpable at Linux startup (`prctl(PR_SET_DUMPABLE, 0)`), so a same-user media subprocess cannot read the worker's `/proc/<pid>/environ` or memory through procfs. It is Linux-only (a no-op elsewhere) and applies only to the `worker` role: a non-dumpable worker produces no core dumps and cannot be attached by a same-user debugger such as delve (root with `CAP_SYS_PTRACE` can still attach). To roll back, remove the `makeWorkerNonDumpable` call in `cmd/jellyscale/worker.go`; it changes no data, contract, setting or migration.

A worker takes transcodes up to two budgets it reads at its start and logs as `transcode budgets`:

| Key | Budget | When not set |
|---|---|---|
| `worker.memory` | The worker's memory in whole MiB, less 800 MiB it keeps for subtitle, picture and chapter jobs. | Its container memory limit, less the same 800 MiB. With no limit either, 0. |
| `worker.scratch` | The scratch space its transcodes may hold, in whole MiB. | The space free in `/tmp` at its start. |

`made.budget` is the made location's storage budget in whole MiB above 0; unset, the sweep removes made pieces only by age, and **it is required whenever any films location sets `prepare`** so preparation never fills the made location unboundedly.

`location.<name>.prepare` is optional, on a films location only (and requires `made.budget`), accepting `1080p`, `4k-hdr`, or both separated by a comma with no spaces (`1080p,4k-hdr`). Every role and command that reads the configuration file refuses unknown `prepare` targets, so upgrade all roles to a release supporting `4k-hdr` before adding `4k-hdr` to `location.<name>.prepare`, and remove it before rolling back. With `1080p`, its 4K and HDR films are made ahead proactively, one at a time on a worker that is otherwise idle, as 1080p SDR renditions for the default sound and each in-file audio track that a phone, browser or TV then plays without a re-encode while it waits; with `4k-hdr`, its HDR films (PQ or HLG, including HDR10+ and compatible Dolby Vision; never SDR or 4K SDR) are prepared **on demand** in whichever 10-bit HDR codec (`av1` or `hevc`) a viewer's Play selects, capped at the film's own resolution and at most 3840×2160 — unwatched HDR films are never speculatively pre-encoded in the background, while interrupted, preempted, re-demanded, or stale-generation `av1` and `hevc` renditions are completed on idle worker capacity inside `made.budget`, and automatic Play reuses an already-ready equal-resolution compatible HDR rendition instead of encoding a second codec. An explicit alternate audio pick selects its own track's rendition and never another's. Each rendition is kept 30 days from when it was made or last played, and counts in the made location's store like everything made; one removed by 30-day expiry or budget eviction is not re-prepared while unwatched, and is prepared again only when a Play asks for it or the film file changes. A due film whose remaining bitrate ceiling does not fit inside `made.budget` is tried again on every pass, and films behind it that fit are prepared meanwhile; the worker logs a warning with `due_behind` and increments `jellyscale_prepared_outcomes_total{outcome="budget_full"}` when the first such film is another than it last reported, or has had room since, not on every pass; on multi-worker clusters where several idle workers may prepare concurrently, size `made.budget` for at least `(idle workers + 1)` rendition ceilings so concurrent in-flight prepare jobs do not trip temporary over-budget evictions. Unset, nothing is prepared. The film files are never written. Where no whole rendition is ready, an eligible Play starts the prepared spec itself as an ordinary conversion, streams it while it is made, and keeps the completed output with the same 30-day clock and shared budget; it is selectable by the next Play without a job. A worker too slow (or with a memory budget below a prepared HDR preset's higher class) streams the ordinary real-time conversion instead, and the background preparer makes the rendition later once demanded; those live segments are never kept as a rendition. This needs no extra setting: the API and stream roles read the same `prepare` from the shared configuration file, while the shared made budget is enforced by the sweep and the background preparer. On small clusters `prepare = 1080p` is also the way to play HDR films whose live 4K tone map the workers cannot hold at 1.2 times real time. Measured on a 20–30 s 4K HDR Dolby Vision tone-map excerpt, a single worker delivered a prepared `faster`/CRF 20 rendition at about 0.85–0.88x (steady state about 0.93x), below the 1.2x admission target, so a prepared 1080p SDR rendition only helps when it is already made ahead of viewing: Play streams the stored rendition, tells the viewer `standard-range` and `range-conversion`, and avoids the live wait. An on-demand prepared conversion started by Play still streams live at that same speed and does not avoid the wait; when no rendition exists, Play starts the conversion and a slow worker falls back to the ordinary live conversion. After an output version bump no stored 1080p SDR rendition exists until it is made again.

The worker's capacity is the CPU request its pod declares. The reference install passes `requests.cpu` to the container through the Downward API as `JELLYSCALE_CPU_REQUEST` (`resourceFieldRef`, divisor `1m`: `1500m` is read as 1.5 cores); point any other install's manifest at that name. The request is the declared capacity because the kubelet reserves at least the request for the container, and when a limit is set without a request Kubernetes copies that limit into the request. A CPU limit is deliberately not read: the kubelet fills an absent `limits.cpu` with the node's entire allocatable CPU, which is not what the pod was given, and with divisor 1 it would round a fractional request up. The declared figure is capped at the CPUs the process may use, so it never exceeds the host or a restricted CPU set. The start-up probe only calibrates each declared CPU against the reference machine, so a slower CPU lowers the figure but never raises it above the declared cores; jobs may lower it further, and an idle gap returns it only to that calibrated start. With no request set the worker keeps today's conservative start from half its processors and warns `transcode capacity is assumed from the processors`: set `requests.cpu`, or `worker.cores`, to say what it holds. A pod with a request but no limit shares its node, so the worker takes no new job while its running jobs are below real time or its cgroup's `cpu.pressure` `some avg10` exceeds 10; where PSI is missing its jobs' speeds are the guard. Copies and prepare jobs are not CPU-bound and do not guard the claim. Jobs then wait for a worker with room rather than being refused.

`worker.cores` is optional: what the worker holds, in reference cores (one saturated logical CPU of the reference machine), such as `2.5`. Set at or below the declared CPUs, it is counted as written and the start-up probe does not run; set at all, the worker is neither held to one dearest job nor rehearsed ([workers.md](../engine/workers.md#admission)); unset, the worker counts its declared CPUs at the speed it probes them. Set it for a worker that is never idle for a minute, whose start reading load beside it may have made slow.

A 4K-to-1080p re-encode needs 1.9 GiB of memory (2.6 GiB prepared AV1), a 1440p 10-bit HDR re-encode 2.3 GiB (3.2 GiB prepared AV1), and a 4K 10-bit HDR re-encode 3.6 GiB (HEVC) or 3.7 GiB (AV1 live) or 5.0 GiB (prepared AV1, steady-state 60s+ lookahead/TPL), each beside the 800 MiB reserve for slotted jobs. The 4 Gi limit above (`3.22 GiB` transcode budget) holds one 4K-to-1080p and one 1080p re-encode at once, or one live 1440p HDR re-encode (stepping down automatically from 4K HDR); raise a worker's memory limit to at least 5 Gi to run live 4K HDR re-encodes, and at least 6 Gi (`5.22 GiB` transcode budget) to run prepared 4K HDR AV1 jobs. A budget of 0 holds nothing: the worker takes no transcode and logs an error, so a worker with no memory limit (on bare metal, say) needs `worker.memory`. Workers that share one filesystem each count its whole free space, so each must set `worker.scratch` to its share.

An operator reads the worker's transcode capacity in its log. At start the `transcode capacity` line gives `cores`, `source` (`declared` from the pod's CPU request in millicores, capped at the CPUs the process may use, times the probed `speed`, `assumed` from half the processors where nothing is declared, `ceiling` when `worker.cores` holds it at or below them, or `learned` from its jobs), `processors`, `speed`, `probe` and `how` (reference cores per CPU, from a 2 to 4 s ffmpeg probe on one SMT sibling pair before the worker is ready, at most 10 s, and again hourly while idle, smoothed by a rolling median of three undisturbed readings so a single outlier cannot sharply move capacity; its CPU-seconds per film-second; and whether it ran pinned or, where pinning is refused, as one unpinned process; `transcode capacity probe failed` when it cannot run, and each CPU then counts at the reference speed). A worker never idle for a minute keeps its start reading, which load beside it makes slow; `worker.cores`, in reference cores, sets what it holds instead, `quota`, the CPU limit counted whole before the speed (0 when none bounds the worker and it started from half its processors), and `bound`, what that limit is: `quota` (a `cpu.max`), `cpuset` (CPUs the process may run on, fewer than the machine's) or `none`. A quota is read only from cgroup v2: on a cgroup v1 host the worker sees no quota, so set `worker.cores` there unless a CPU set bounds it. A later change logs `transcode capacity moved` with `before`, `after` and `source`; a class rating's change of more than a fifth logs `transcode capacity class moved` with `class`, `before`, `after` and `source`, and a class timed rise refuted by a slow job logs `transcode capacity class timed rise failed` with `class`, `before`, `after` and `refuted`. The overall figure is served as `jellyscale_transcode_cores`; per-class ratings are served as `jellyscale_transcode_class_cores{class}`, and admission reads the class ratings in `transcode_nodes.class_cores` (prepared/live, tone mapped or not, 4K/HD), fitting a classed job against the smaller of its class rating and the overall figure, so a worker can rate lower for one kind of job without lowering the others. The same column carries what restricts a worker for now ([workers.md](../engine/workers.md#admission)): `unconfirmed`, the cores its start is held to, `rehearsal`, how many times real time a 4K HDR tone map is taken to run, kept while below one, and `rehearsal_unconfirmed`, present while a restricting start-up rehearsal awaits bounded short post-startup idle confirmation passes (up to three, 90 s apart; while set, Play answers temporary `machines-busy` instead of `machines-too-slow` if the worker or pair otherwise holds the job). The start line's `rehearsal` is the rehearsal's own speed; `transcode tone-map rehearsal below real time` warns with `speed`, the film's (0.6 of it), and `transcode tone-map rehearsal failed` says it could not run. Where `metricsListen` is set (see [Metrics](metrics.md)), these figures are served as `jellyscale_transcode_cores`, `jellyscale_transcode_class_cores{class}`, `jellyscale_transcode_capacity_assumed`, `jellyscale_transcode_capacity_source`, `jellyscale_transcode_capacity_quota_cores`, `jellyscale_transcode_capacity_unreadable` and `jellyscale_transcode_capacity_below_dearest_row`.

To give workers cores of their own on Kubernetes, run each worker's node with the kubelet's static CPU manager: `cpu-manager-policy=static` and a CPU reservation (`reserved-cpus`, or `kube-reserved` or `system-reserved`). Changing the policy needs the node drained and the kubelet's `/var/lib/kubelet/cpu_manager_state` removed before the kubelet starts again. Make the worker pod Guaranteed, with every container's CPU and memory requests equal to its limits and the worker's CPU in whole cores. The reference install's worker is already made this way: `base/worker.yaml` requests and limits 4 whole CPUs and 4 Gi of memory, so the pod is Guaranteed; on a static-policy node each of its two replicas holds a restricted set of 4 CPUs no other pod uses, and stays Pending until 4 allocatable CPUs are free for it. Its container runs on that restricted CPU set, and its start line gives `quota` that many CPUs. The [feature gate](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/) `DisableCPUQuotaWithExclusiveCPUs` (beta and on by default since Kubernetes 1.33) stops the kubelet enforcing a CPU quota for Guaranteed pods: there the line reads `bound=cpuset`. With the gate off, or on an older kubelet, the container also has a quota of the same CPUs, and the line reads `bound=quota` with the same figures. A worker on the shared pool counts the whole pool and lowers from its jobs when busy neighbours slow them ([workers.md](../engine/workers.md)); give it cores of its own or set `worker.cores`.

`api` and `stream` use `RollingUpdate` with `maxUnavailable: 0, maxSurge: 1` and `terminationGracePeriodSeconds: 40` so restarts, node drains, and compatible updates start a ready replacement before sending `SIGTERM` to the old pod. On `SIGTERM` or `SIGINT`, both roles immediately flip `GET /readyz` to `503`, keep the HTTP listener open for 5 s while endpoints propagate, drain in-flight requests for up to 20 s, stop background loops (with `stream` removing its `transcode_nodes` row), shut down the metrics listener, flush queued failure traces, close Postgres, and exit `0`. `worker` uses `RollingUpdate` with `maxUnavailable: 0, maxSurge: 1` and `terminationGracePeriodSeconds: 60` so a replacement joins before the old worker drains (on tight-capacity clusters, switch to `maxSurge: 0, maxUnavailable: 1`). For an upgrade that includes an incompatible database migration, scale `api`, `worker`, and `stream` to `0` first ([installing.md](installing.md#upgrade)). Films playing during such an upgrade stop, and the apps play them again from where the viewer was. An upgrade that raises the engine's output version also changes every spec hash: already-produced segments of an active rendition keep serving from the made store, draining old-version workers finish their in-progress segment(s), and new-version workers never adopt or splice old-version jobs into the old rendition (skipping mismatched queued jobs with `job_output_version` and `worker_output_version` in logs). Once no non-draining worker of the old output version runs, unlocked HLS playbacks move cleanly to a new stream (`p1`, ...) on the new version (`409 stream-moved` / `reload-playlist`), while other playbacks (those locked to a rendition, or with no compatible delivery) end with `conversion-stopped` / `play-again` and operator cause `no_worker_of_output_version` (logs record `job_output_version`, `replica_output_version`, and `worker_output_versions`). Prepared renditions made before the upgrade become unreferenced orphans, still counted against `made.budget` until the 30-day age-out removes them, so a prepare can log `due_waiting_behind` and count `budget_full` until then, and no stored rendition serves a Play under the new version until it is made again.

The worker removes made pieces nobody has watched for a day, and finished job rows a day after they ended; the sweep of a job's other files stays off. For cached TMDB enrichment, the asset sweep removes unreferenced stills and stills of titles hidden past the 30-day removal window while keeping stills referenced by live enrichment rows, and leaves other files under `metadata/` alone. A copy that falls back to an encode is counted as `jellyscale_copy_fallbacks_total` (see [Metrics](metrics.md)).


## Routing

On the one address: `/api/stream/` to `stream`, the rest of `/api` to `api`, and everything else to your web client (such as Octave Web). Don't rewrite paths. If your web server serves a web client, any address that is not a file must answer `index.html`, or a TV's `/tv` approval page is missing.


## The server image

Every role runs the one image the repository's `Dockerfile` builds, published for `linux/amd64` and `linux/arm64` to `ghcr.io/jellyscale-org/jellyscale`; the non-free Intel VAAPI driver (`intel-media-va-driver-non-free`) is in the `linux/amd64` image only ([GPU decode](scaling-and-gpu.md#gpu-decode-optional)). Pin deployments by digest, never by tag, so every node runs the bytes you checked.

| Tag | Meaning |
|---|---|
| `<version>` (e.g. `1.2.3`, `0.1.0-alpha.1`) | Immutable release image built from a pushed `v*` tag, with a GitHub Release record attached. Pre-release tags matching `vMAJOR.MINOR.PATCH-<prerelease>` are published as GitHub pre-releases. |
| `main-<12-char-sha>` | Immutable image pushed on each push to `main` and then checked with `api` health checks (`/readyz` and `/api`) against disposable Postgres, for client CI or testing a specific `main` commit. |
| `main` | Floating tag promoted to the latest verified `main-<12-char-sha>` digest (never moved if the health check fails or `origin/main` has moved on). |

The image holds what a worker needs to read the text of a PGS subtitle track ([subtitles.md](../engine/subtitles.md#text-read-from-a-pgs-track)): Tesseract 5.5.6 at `/usr/local/bin/tesseract`, and the `tessdata_fast` packs for English, Spanish, German, French, Swedish, Finnish, Danish, Norwegian, Dutch, Italian and Portuguese in `/usr/local/share/tessdata`. The `Dockerfile` builds Tesseract and Leptonica 1.87.0 from upstream's releases and fetches the packs at one upstream commit, each checked by SHA-256: one static binary with no OpenMP, so one thread, no libcurl or libarchive, so it reads no URL or archive, and Leptonica without its image libraries. Together they add about 46 MB to the `linux/amd64` image, 38 MB of packs and an 8 MB binary. Their license texts, Apache-2.0 for Tesseract and the packs and Leptonica's BSD 2-clause, are in `/usr/share/doc/tesseract`, `/usr/share/doc/tessdata-fast` and `/usr/share/doc/leptonica`, each as `copyright`. The `linux/arm64` binary is cross-compiled and was run only under emulation. Nothing moves the pins by itself: a weekly workflow, `tesseract-sources.yml`, fails when upstream has a newer release or pack commit, for a person to review.

**From a release.** A tag `v<version>` publishes the image and attaches four files to that tag's GitHub Release:

| File | Holds |
|---|---|
| `release.json` | `version`, `commit`, `image.digest` (the image index, for every architecture), `image.platforms` (each architecture's digest) and `contract.sha256` |
| `image-index.json` | The image index that `image.digest` names: its SHA-256 is that digest |
| `contract.json` | The exact answer of `GET /api/v1/contract`: its SHA-256 is `contract.sha256` |
| `SHA256SUMS` | The SHA-256 of the other three |

`SHA256SUMS` checks the download; it is not a signature. Download the files, check them and read the digest:

```sh
gh release download v<version> --repo jellyscale-org/jellyscale --dir release
(cd release && sha256sum -c SHA256SUMS)
image=ghcr.io/jellyscale-org/jellyscale
digest=$(jq -r .image.digest release/release.json)   # sha256:…, the image index for every architecture
```

A running server shows which contract it serves: the `api` role answers `GET /api/v1/contract` with the same bytes whatever its configuration, so `curl -fsS https://<your host>/api/v1/contract | sha256sum` gives `contract.sha256` when it runs that release. The answer has no final newline, so the hash of a client's copy of the contract that ends in one differs by that newline.

The workflow refuses a tag whose commit is not on `main` before it builds anything. A repository that publishes should also protect its `v*` tags with a GitHub tag ruleset, so that only its maintainers can create, move or delete one.

**From a commit.** To run a commit that is not published on `ghcr.io/jellyscale-org/jellyscale` (such as a branch or local change), build and push it yourself, then read the digest the registry gave it. A new install of Docker Desktop, or of Docker Engine 29 or later, keeps multi-platform images in its image store, so these commands work on it; an older Engine, or one upgraded from an older version that still uses classic storage drivers, needs the containerd image store or a `docker-container` builder ([Docker's multi-platform guide](https://docs.docker.com/build/building/multi-platform/)). The architecture you are not running is built under emulation, which is slow. A build step that fails with `exec format error` ran a binary of the other architecture on a host with no emulator for it: [install QEMU](https://docs.docker.com/build/building/multi-platform/#install-qemu-manually), or name only your own architecture in `--platform`.

```sh
image=registry.example.org/jellyscale   # where your cluster pulls from
tag=$(git rev-parse --short=8 HEAD)
docker buildx build --platform linux/amd64,linux/arm64 --push --tag "$image:$tag" .
digest=$(docker buildx imagetools inspect "$image:$tag" --format '{{.Manifest.Digest}}')   # sha256:…
```

**Check a release.** `SHA256SUMS` shows the download is whole, not that the release describes what it claims to. To check that, build the recorded commit again from nothing and compare the rebuild with the published image. Build as **From a commit** says (its notes on image stores and emulation apply, and a `docker-container` builder must be created with `--driver-opt network=host` to push to `localhost:5000`), into a throwaway local registry and with the labels the release gives its image, then run the verifier, which needs Go, from that commit's checkout:

```sh
git clone https://github.com/jellyscale-org/jellyscale && cd jellyscale   # beside the release/ you downloaded
git checkout "$(jq -r .commit ../release/release.json)"
version=$(jq -r .version ../release/release.json)
docker run -d --name rebuild-registry --publish 127.0.0.1:5000:5000 registry:3
docker buildx build --platform linux/amd64,linux/arm64 --no-cache --pull --push \
  --label "org.opencontainers.image.revision=$(git rev-parse HEAD)" --label "org.opencontainers.image.version=$version" \
  --tag "localhost:5000/jellyscale-rebuild:$version" .
rebuilt=$(docker buildx imagetools inspect "localhost:5000/jellyscale-rebuild:$version" --format '{{.Manifest.Digest}}')
go run ./tools/release verify -release ../release -postgres postgres:18-alpine -rebuilt "localhost:5000/jellyscale-rebuild@$rebuilt"
docker rm --force --volumes rebuild-registry
cd ..
```

The verifier prints a report of `PASS` and `FAIL` rows and exits non-zero if any row fails. It checks that the release files are what this checkout writes again from what they claim, that the checkout is the recorded commit, unchanged, and that the version tag still names the recorded digest. Then, for each architecture, it checks that the published image and the rebuild each run there and behave alike: labels naming the recorded commit and version, the `jellyscale` entrypoint as UID 1000, FFmpeg and FFprobe 9.1 with the encoders, filter and acceleration the server needs, the same media drivers, and an `api` role that serves the recorded contract. It starts a throwaway Postgres and one `api` container per image, and removes them. `-platforms linux/amd64` checks one architecture, for a host that cannot run the other. Equivalent is not identical: the build installs the packages the Debian archive offers that day, so a rebuild has a digest of its own, and one made long after the release can fail to build, or differ in FFmpeg or its drivers, because the archive has moved on. That is not by itself a fault in the release.

**Pin it.** In Helm, pass `image.digest: $digest` in `values.yaml` ([Install with Helm](installing.md#install-with-helm)). In Kustomize, put `$image` and `$digest` in your overlay's `kustomization.yaml` ([Raw manifests](installing.md#raw-manifests-kustomize)). Record the digest with the deployment ([backup-restore-and-removal.md](backup-restore-and-removal.md)): a rebuild of the same commit may digest differently, so deploy the digest you recorded.

```sh
sed -i "s|^    newName:.*|    newName: $image|; s|^    digest:.*|    digest: $digest|" deploy/kustomize/overlays/filesystem/kustomization.yaml   # or overlays/s3
```
