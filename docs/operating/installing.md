# Installing on Kubernetes

How to install jellyscale on Kubernetes: with the [reference install](#reference-install) in `deploy/kustomize/`, or by hand from what this page describes.

## Alpha status and expectations

This is a **pre-release alpha** intended for technically competent early adopters operating Kubernetes who can provision Postgres (CloudNativePG), an OIDC identity provider (PocketID), HTTPS ingress, and read-only media storage, and who are comfortable reading logs and running CLI operator commands. It makes no claim of continuous availability or production readiness.

### Supported capabilities

- **Three horizontally scalable roles** (`api`, `stream`, `worker`) deployed from one multi-arch container image (`linux/amd64`, `linux/arm64`) behind a single HTTPS origin (`/api/stream/` to `stream`, the rest of `/api` to `api`), serving API contract `v1`.
- **Storage backends:** local disk mounts and S3-compatible object storage (path-style requests) for read-only film locations and a separate read-write-delete `made.location`. Originals are never written to or deleted.
- **Sign-in and access control:** OIDC authorization code flow with PKCE (S256) and refresh tokens for web, phone, and TV code-approval sign-in; operator role assignment by group or subject; account, device, and profile CLI management (`jellyscale account`, `jellyscale people`).
- **Library and metadata:** scanning, change fingerprinting, track/chapter/font/sidecar reading, peak-bitrate scanning for data caps, and optional TMDB facts, posters, backdrops, and episode stills (`JELLYSCALE_TMDB_API_KEY`).
- **Playback and transcoding** (engine output version `19`): direct file delivery, stream-copy HLS with mid-play copy fallback disclosure (`Jellyscale-Delivery-Revision`, `getPlaybackDelivery`, `jellyscale playback explain`, and stream warning logs), live transcoding and HDR tone mapping, shared two-worker slow encodes, optional prepared renditions (`1080p` proactive SDR and `4k-hdr` on-demand 10-bit HDR within `made.budget`), viewer data caps, per-account stream limits, automatic higher-fidelity re-encode selection (preserving surround/lossless/immersive audio and language hints), WebVTT text subtitles, PGS-to-text OCR (Tesseract 5.5.6 with 11 Latin `tessdata_fast` packs), bitmap cue image subtitles on direct and copied playback, and playback CLI tools (`list`, `stop`, `trace`, `explain`, `simulate`).
- **Optional Kustomize components:** Intel i915 VAAPI GPU decode (`linux/amd64` image only) and KEDA PostgreSQL-triggered worker autoscaling.
- **Observability:** unauthenticated Prometheus `/metrics` listener (for trusted operator networks only) and the `tools/conformance` contract verification suite.

### Tested clients and versions

- **Identity provider:** PocketID `2.19.3` (version 2 only; `2.19.3` or later supported).
- **Browsers (sign-in, TV approval, reference player):** browsers must send `Sec-Fetch-Site` (Chrome 76+, Firefox 90+, Safari 16.4+). Tested against PocketID `2.19.3` with Chromium 156 (virtual authenticator) and Firefox (virtual passkeys), and Android 16 emulator Chrome 133 (one-time login code, not passkey).
- **Kubernetes dependencies:** CloudNativePG `1.31.0`, Postgres `18.4` (`ghcr.io/cloudnative-pg/postgresql:18.4-minimal-trixie`), and optional KEDA `2.21.1` (with pgx `5.13`).
- **Image media toolchain:** FFmpeg/FFprobe `9.1`, Tesseract `5.5.6`, Leptonica `1.87.0`.
- **Object storage measured:** single-node SeaweedFS `4.50` and Garage `2.1.0`.
- **Not tested / unproven:** passkey sign-in on real Android phones or emulators; sign-in and playback from Octave's apps; Apple devices (Safari, iOS, tvOS); AWS S3; EKS/GKE GPU setup; the `linux/arm64` Tesseract binary beyond emulation; multi-node high availability or production-scale load.

### Known limitations

- **No built-in HA or web UI:** the reference install runs a single Postgres instance and implies no high availability for database, storage, or identity provider. These manifests do not serve Octave Web; serve a compatible Octave Web release separately at `/` on the same origin.
- **No Helm chart or manifest bundle in releases:** GitHub Releases attach the release record and container image digest only; apply `deploy/kustomize/` from a checkout at the release tag.
- **Unplayable media types:** disc images and disc folders (`.iso`, `BDMV`, `VIDEO_TS`) are detected but cannot be played yet. Sidecar sound files (`.mka`, `.ac3`, `.eac3`, `.dts`, `.thd`, `.aac`, `.m4a`, `.flac`) are listed but cannot be played yet.
- **Automatic video-upgrade trade-offs:** optional automatic video upgrades skip a re-encode (`preserves-audio`, an interim limitation until independent media renditions are built) when it would drop or downgrade reproducible surround (>2ch), lossless, or immersive audio, or (`preserves-language`) when it lacks a preferred language hint.
- **Mid-play copy fallback details:** disclosure is implemented on `main` (header `Jellyscale-Delivery-Revision`, `getPlaybackDelivery`, `jellyscale playback explain`, and stream warning log). During a mixed-version upgrade, older `stream` replicas do not disclose a fallback and older `api` replicas omit the header. An open-GOP switch loses frames decoded after the switch keyframe (for example, 2 frames for x265 default at 24 fps), and HDR copy fallbacks lose resolution above 1080p, HDR10+ dynamic metadata, Dolby Vision RPUs, and enhancement layers.
- **Backup and restore limitations:** restoring an older backup can sign people out if sign-in renewal tokens rotated after the backup was taken. Rehearsing a restore beside a live instance with the same seal key risks signing people out of both; use a new seal key instead, which drops provider-group operator status until each person signs in again. Prepared versions restored without the `made.location` copy are not remade automatically (see [backup-restore-and-removal.md](backup-restore-and-removal.md)).
- **Version changes during playback:** playing through a file-version check on an actively playing film is not built yet; `film-changed` ends playback until the new version is ready.
- **GPU and worker process limits:** the `linux/arm64` image carries no Intel VAAPI driver (CPU only unless rebuilt with vendor drivers). The Linux `worker` process is non-dumpable (`prctl(PR_SET_DUMPABLE, 0)`), so it produces no core dumps and cannot be attached by a same-user debugger.
- **Browser and provider limits:** Safari removes script-writable storage after seven days unused (unverified, effectively shortening the 14-day idle web sign-in limit). Jellyscale cannot revoke PocketID browser sessions directly; removals at the provider take up to an hour while it answers. Rare legacy subtitle encodings (e.g., Serbian Latin in Windows-1250, Thai, Cyrillic in Big5) can be misdetected; convert them to UTF-8.

### Upgrade expectations

- During alpha, releases may change behavior and add forward-only database migrations; no backwards-compatibility or zero-downtime upgrade promise is made.
- Database migrations are forward-only. Latest migration is `55`; `minimum_revision` is `35` (raised by migrations 9, 10, 11, 13, 14, 18, 20, 26, 27, 29, and 35). Stop **all** replicas (`api`, `worker`, `stream`) before applying a new image, and roll back only to a release that supports the database's `minimum_revision`.
- Every role and command refuses unknown configuration keys and unknown `prepare` targets: upgrade all roles before adding a new setting, and remove the setting before rolling back.
- An engine output version bump (currently `19`) changes spec hashes: prepared renditions from the previous version become unreferenced orphans still counted against `made.budget` until their 30-day expiry, and are not served until remade.
- Some migrations trigger one-time background rereads (such as peak bitrate, VobSub languages, and MP4/MOV SDH title metadata) while existing films stay playable.
- Pin published releases by image index digest from `release.json`, never by mutable tag.

## What you provide

- Postgres, with its password and, for TLS, its CA certificate.
- An identity provider: set it up first ([sign-in.md](sign-in.md)).
- Where films are kept (a disk mount or an object store), and where made files go (`made.location`).
- One HTTPS address.
- A published release image (`ghcr.io/jellyscale-org/jellyscale`, pinned by digest from `release.json`), or an image built from a commit ([The server image](#the-server-image)); record its digest with the deployment ([backup-restore-and-removal.md](backup-restore-and-removal.md)). The `Dockerfile` builds it with what it needs: `ffmpeg` 9.1 (what CI tests), `fontconfig`, a font and CA certificates, and runs as a non-root user.
- An Octave Web image, if you want the web app.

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
| `JELLYSCALE_LOCATION_<NAME>_ACCESS_KEY_ID`, `..._SECRET_ACCESS_KEY` | `worker`, `stream` |
| `JELLYSCALE_TMDB_API_KEY` (optional) | `worker` |

`JELLYSCALE_TMDB_API_KEY` is never read from the configuration file; a `metadata.tmdbKey` line is refused. Set, it lets the worker cache TMDB facts for films and episodes, posters and wide pictures of films and shows (given only to a title with none of its own), and episode stills in the made location under `metadata/posters/`, `metadata/backdrops/` and `metadata/stills/` ([collection.md](collection.md#tmdb-facts-pictures-and-episode-stills)); the worker then needs outbound HTTPS to `api.themoviedb.org` and `image.tmdb.org`. A v4 Read Access Token is recommended where available: it stays in API `Authorization` headers and is never sent to the image CDN. Only one worker replica enriches at a time through a Postgres advisory lock while standby replicas serve other work; the 4 request/second budget, provider-wide cooldown and request slot are shared in Postgres. Unset, enrichment stays disabled and makes no calls.

`playback.accountLimit` is optional: the most live playbacks one account may hold at once, across its signed-in devices, as a whole number above 0 such as `4`. Unset, there is no limit. The `api` role reads it when it starts, so after a change restart every `api` pod and keep the same value on all of them; it applies to Plays asked after that and ends no playback that is running ([Playing films](playback.md#limiting-playbacks-per-account)). Every role and command that reads the file refuses a key its release doesn't know, so upgrade all of them to a release that knows this setting before you add the line (a pod still on an older release that restarts during the rollout would not start), and remove the line before rolling back to one.

`people.profileLimit` is optional: the most people one account may list, the first included, as a whole number above 0 such as `6`. Unset, it is 10. A person a device removes leaves the list at once but is kept until you purge them, so an account keeps at most four times the limit in all, the removed ones included ([Removed people](sign-in.md#removed-people)). The `api` role reads it when it starts, so after a change restart every `api` pod and keep the same value on all of them; it applies to additions asked after that and removes no one, so an account already over a lowered limit keeps its people and can still rename them, but adds none until it is under it. A limit of 1 lets no account add a person. A device that adds a person over the limit, or past that most kept, is refused with `too-many-people`, which tells the viewer to ask you. Every role and command that reads the file refuses a key its release doesn't know, so upgrade all of them to a release that knows this setting before you add the line (a pod still on an older release that restarts during the rollout would not start), and remove the line before rolling back to one.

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

`location.<name>.prepare` is optional, on a films location only (and requires `made.budget`), accepting `1080p`, `4k-hdr`, or both separated by a comma with no spaces (`1080p,4k-hdr`). Every role and command that reads the configuration file refuses unknown `prepare` targets, so upgrade all roles to a release supporting `4k-hdr` before adding `4k-hdr` to `location.<name>.prepare`, and remove it before rolling back. With `1080p`, its 4K and HDR films are made ahead proactively, one at a time on a worker that is otherwise idle, as 1080p SDR renditions for the default sound and each in-file audio track that a phone, browser or TV then plays without a re-encode while it waits; with `4k-hdr`, its HDR films (PQ or HLG, including HDR10+ and compatible Dolby Vision; never SDR or 4K SDR) are prepared **on demand** in whichever 10-bit HDR codec (`av1` or `hevc`) a viewer's Play selects, capped at the film's own resolution and at most 3840×2160 — unwatched HDR films are never speculatively pre-encoded in the background, while interrupted, preempted, re-demanded, or stale-generation `av1` and `hevc` renditions are completed on idle worker capacity inside `made.budget`, and automatic Play reuses an already-ready equal-resolution compatible HDR rendition instead of encoding a second codec. An explicit alternate audio pick selects its own track's rendition and never another's. Each rendition is kept 30 days from when it was made or last played, and counts in the made location's store like everything made; one removed by 30-day expiry or budget eviction is not re-prepared while unwatched, and is prepared again only when a Play asks for it or the film file changes. When the next due film's remaining bitrate ceiling does not fit inside `made.budget`, the worker logs a warning with `due_waiting_behind`, increments `jellyscale_prepared_outcomes_total{outcome="budget_full"}`, and waits for room to free; on multi-worker clusters where several idle workers may prepare concurrently, size `made.budget` for at least `(idle workers + 1)` rendition ceilings so concurrent in-flight prepare jobs do not trip temporary over-budget evictions. Unset, nothing is prepared. The film files are never written. Where no whole rendition is ready, an eligible Play starts the prepared spec itself as an ordinary conversion, streams it while it is made, and keeps the completed output with the same 30-day clock and shared budget; it is selectable by the next Play without a job. A worker too slow (or with a memory budget below a prepared HDR preset's higher class) streams the ordinary real-time conversion instead, and the background preparer makes the rendition later once demanded; those live segments are never kept as a rendition. This needs no extra setting: the API and stream roles read the same `prepare` from the shared configuration file, while the shared made budget is enforced by the sweep and the background preparer. On small clusters `prepare = 1080p` is also the way to play HDR films whose live 4K tone map the workers cannot hold at 1.2 times real time. Measured on a 20–30 s 4K HDR Dolby Vision tone-map excerpt, a single worker delivered a prepared `faster`/CRF 20 rendition at about 0.85–0.88x (steady state about 0.93x), below the 1.2x admission target, so a prepared 1080p SDR rendition only helps when it is already made ahead of viewing: Play streams the stored rendition, tells the viewer `standard-range` and `range-conversion`, and avoids the live wait. An on-demand prepared conversion started by Play still streams live at that same speed and does not avoid the wait; when no rendition exists, Play starts the conversion and a slow worker falls back to the ordinary live conversion. After an output version bump no stored 1080p SDR rendition exists until it is made again.

The worker's capacity is the CPU request its pod declares. The reference install passes `requests.cpu` to the container through the Downward API as `JELLYSCALE_CPU_REQUEST` (`resourceFieldRef`, divisor `1m`: `1500m` is read as 1.5 cores); point any other install's manifest at that name. The request is the declared capacity because the kubelet reserves at least the request for the container, and when a limit is set without a request Kubernetes copies that limit into the request. A CPU limit is deliberately not read: the kubelet fills an absent `limits.cpu` with the node's entire allocatable CPU, which is not what the pod was given, and with divisor 1 it would round a fractional request up. The declared figure is capped at the CPUs the process may use, so it never exceeds the host or a restricted CPU set. The start-up probe only calibrates each declared CPU against the reference machine, so a slower CPU lowers the figure but never raises it above the declared cores; jobs may lower it further, and an idle gap returns it only to that calibrated start. With no request set the worker keeps today's conservative start from half its processors and warns `transcode capacity is assumed from the processors`: set `requests.cpu`, or `worker.cores`, to say what it holds. A pod with a request but no limit shares its node, so the worker takes no new job while its running jobs are below real time or its cgroup's `cpu.pressure` `some avg10` exceeds 10; where PSI is missing its jobs' speeds are the guard. Copies and prepare jobs are not CPU-bound and do not guard the claim. Jobs then wait for a worker with room rather than being refused.

`worker.cores` is optional: what the worker holds, in reference cores (one saturated logical CPU of the reference machine), such as `2.5`. Set at or below the declared CPUs, it is counted as written and the start-up probe does not run; set at all, the worker is neither held to one dearest job nor rehearsed ([workers.md](../engine/workers.md#admission)); unset, the worker counts its declared CPUs at the speed it probes them. Set it for a worker that is never idle for a minute, whose start reading load beside it may have made slow.

A 4K-to-1080p re-encode needs 1.9 GiB of memory (2.6 GiB prepared AV1), a 1440p 10-bit HDR re-encode 2.3 GiB (3.2 GiB prepared AV1), and a 4K 10-bit HDR re-encode 3.6 GiB (HEVC) or 3.7 GiB (AV1 live) or 5.0 GiB (prepared AV1, steady-state 60s+ lookahead/TPL), each beside the 800 MiB reserve for slotted jobs. The 4 Gi limit above (`3.22 GiB` transcode budget) holds one 4K-to-1080p and one 1080p re-encode at once, or one live 1440p HDR re-encode (stepping down automatically from 4K HDR); raise a worker's memory limit to at least 5 Gi to run live 4K HDR re-encodes, and at least 6 Gi (`5.22 GiB` transcode budget) to run prepared 4K HDR AV1 jobs. A budget of 0 holds nothing: the worker takes no transcode and logs an error, so a worker with no memory limit (on bare metal, say) needs `worker.memory`. Workers that share one filesystem each count its whole free space, so each must set `worker.scratch` to its share.

An operator reads the worker's transcode capacity in its log. At start the `transcode capacity` line gives `cores`, `source` (`declared` from the pod's CPU request in millicores, capped at the CPUs the process may use, times the probed `speed`, `assumed` from half the processors where nothing is declared, `ceiling` when `worker.cores` holds it at or below them, or `learned` from its jobs), `processors`, `speed`, `probe` and `how` (reference cores per CPU, from a 2 to 4 s ffmpeg probe on one SMT sibling pair before the worker is ready, at most 10 s, and again hourly while idle, keeping the lowest score; its CPU-seconds per film-second; and whether it ran pinned or, where pinning is refused, as one unpinned process; `transcode capacity probe failed` when it cannot run, and each CPU then counts at the reference speed). A worker never idle for a minute keeps its start reading, which load beside it makes slow; `worker.cores`, in reference cores, sets what it holds instead, `quota`, the CPU limit counted whole before the speed (0 when none bounds the worker and it started from half its processors), and `bound`, what that limit is: `quota` (a `cpu.max`), `cpuset` (CPUs the process may run on, fewer than the machine's) or `none`. A quota is read only from cgroup v2: on a cgroup v1 host the worker sees no quota, so set `worker.cores` there unless a CPU set bounds it. A later change logs `transcode capacity moved` with `before`, `after` and `source`; a class rating's change of more than a fifth logs `transcode capacity class moved` with `class`, `before`, `after` and `source`, and a class timed rise refuted by a slow job logs `transcode capacity class timed rise failed` with `class`, `before`, `after` and `refuted`. The overall figure is served as `jellyscale_transcode_cores`; per-class ratings are served as `jellyscale_transcode_class_cores{class}`, and admission reads the class ratings in `transcode_nodes.class_cores` (prepared/live, tone mapped or not, 4K/HD), fitting a classed job against the smaller of its class rating and the overall figure, so a worker can rate lower for one kind of job without lowering the others. The same column carries what restricts a worker for now ([workers.md](../engine/workers.md#admission)): `unconfirmed`, the cores its start is held to, and `rehearsal`, how many times real time a 4K HDR tone map is taken to run, kept while below one. The start line's `rehearsal` is the rehearsal's own speed; `transcode tone-map rehearsal below real time` warns with `speed`, the film's (0.6 of it), and `transcode tone-map rehearsal failed` says it could not run. Where `metricsListen` is set (see [Metrics](#metrics)), these figures are served as `jellyscale_transcode_cores`, `jellyscale_transcode_class_cores{class}`, `jellyscale_transcode_capacity_assumed`, `jellyscale_transcode_capacity_source`, `jellyscale_transcode_capacity_quota_cores`, `jellyscale_transcode_capacity_unreadable` and `jellyscale_transcode_capacity_below_dearest_row`.

To give workers cores of their own on Kubernetes, run each worker's node with the kubelet's static CPU manager: `cpu-manager-policy=static` and a CPU reservation (`reserved-cpus`, or `kube-reserved` or `system-reserved`). Changing the policy needs the node drained and the kubelet's `/var/lib/kubelet/cpu_manager_state` removed before the kubelet starts again. Make the worker pod Guaranteed, with every container's CPU and memory requests equal to its limits and the worker's CPU in whole cores. The reference install's worker is already made this way: `base/worker.yaml` requests and limits 4 whole CPUs and 4 Gi of memory, so the pod is Guaranteed; on a static-policy node each of its two replicas holds a restricted set of 4 CPUs no other pod uses, and stays Pending until 4 allocatable CPUs are free for it. Its container runs on that restricted CPU set, and its start line gives `quota` that many CPUs. The [feature gate](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/) `DisableCPUQuotaWithExclusiveCPUs` (beta and on by default since Kubernetes 1.33) stops the kubelet enforcing a CPU quota for Guaranteed pods: there the line reads `bound=cpuset`. With the gate off, or on an older kubelet, the container also has a quota of the same CPUs, and the line reads `bound=quota` with the same figures. A worker on the shared pool counts the whole pool and lowers from its jobs when busy neighbours slow them ([workers.md](../engine/workers.md)); give it cores of its own or set `worker.cores`.

Use the `Recreate` strategy: an upgrade that changes the database needs every old pod stopped first. Films playing then stop, and the apps play them again from where the viewer was. An upgrade that raises the engine's output version also changes every spec hash: prepared renditions made before the upgrade become unreferenced orphans, still counted against `made.budget` until the 30-day age-out removes them, so a prepare can log `due_waiting_behind` and count `budget_full` until then, and no stored rendition serves a Play under the new version until it is made again.

Database migration 35 (prepared renditions) raises `minimum_revision` to 35, so no older release starts against the upgraded database, and requires every old pod stopped first: `minimum_revision` is checked only at start, so an already-running old worker or sweep is not stopped by that check and must be stopped before applying the new image (see [Deploy](#deploy) below). Database migration 36 (cached TMDB enrichment) adds only the `title_enrichment` and `enrichment_provider` tables, which older binaries ignore, so it does not raise `minimum_revision`; stop old pods before applying it like any migration. Cached stills use space in the made location under `metadata/stills/`; the asset sweep removes unreferenced stills and stills of titles hidden past the 30-day removal window while keeping stills referenced by live enrichment rows, and leaves other files under `metadata/` alone. The worker removes made pieces nobody has watched for a day, and finished job rows a day after they ended; the sweep of a job's other files stays off. A copy that falls back to an encode is counted as `jellyscale_copy_fallbacks_total` (see [Metrics](#metrics)). Database migration 39 (reported playback positions) and 40 (whether a playback's latest live report was paused) add only columns that older releases ignore, with defaults that keep older inserts working, so neither raises `minimum_revision`; stop old pods before applying them like any migration. Migration 40 defaults existing rows and an old release's inserts to `false`; a live report after the upgrade writes the pause state the app sent. Database migration 47 (peak bitrate) adds only columns on `readings` and a `peak_scans` table that older releases ignore, so it does not raise `minimum_revision`; stop old pods before applying it like any migration. After it every film is read once more, and a Matroska film is read whole only when a viewer's Play needs its peak (see [Reading files](collection.md#reading-files)). Database migration 50 (VobSub languages) changes only the reader version recorded on stored readings, so it does not raise `minimum_revision`; stop old pods before applying it like any migration. After it every VobSub pair is read once more, and no film (see [Reading files](collection.md#reading-files)). Database migration 51 adds `transcode_nodes.class_cores` (JSONB, default `{}`) and `transcode_jobs.shared` (boolean, default `false`), both additive with defaults that keep older releases' inserts working, so it does not raise `minimum_revision`; stop old pods before applying it like any migration. An older worker's row reads `class_cores = '{}'` and counts its `cores` for every class. Database migration 53 adds `subtitle_jobs.wanted` (integer[], default `{}`), additive with a default that keeps older releases' inserts working, so it does not raise `minimum_revision`; stop old pods before applying it like any migration. An older release's job leaves the list empty, wanting no window. Database migration 54 adds `delivery_revision`, `delivered_how`, `fallback_reason`, and `fallback_lost` on `playbacks` for mid-play copy fallback disclosure; all are additive with defaults or nullable, so it does not raise `minimum_revision` (until every replica is upgraded, an earlier `stream` does not disclose a fallback and an earlier `api` omits the header). Database migration 55 records reader version 8 on non-MP4/MOV readings so only existing MP4/MOV video readings are read once more for subtitle SDH title metadata; it does not raise `minimum_revision`.

## Metrics

Set `metricsListen` (a host and port, as `listen`) and every role serves Prometheus text exposition at `/metrics` on that address, on a listener of its own: the client port never has `/metrics`, so the ingress cannot reach it. Left out, nothing listens. An address refused at start stops every role: one that is no host and port, one already taken, or one equal to `listen` in any form — `/metrics` never shares the client address.

**The listener has no authentication.** Port 9091 is unauthenticated and must never be published through an Ingress, a Service of type LoadBalancer or NodePort, or a tunnel; bind it only to a trusted operator network, and nothing in it carries a title or a file path. A scrape asks Postgres for the cluster-wide gauges (the active-playback gauge and queue figures, each query bounded by a 2-second timeout), so anyone who can reach the listener can trigger those queries. The reference install sets `metricsListen = 0.0.0.0:9091` and, in the same overlays, declares the `metrics` container port on each role and annotates each pod `prometheus.io/scrape: "true"`, `prometheus.io/path: /metrics`, `prometheus.io/port: "9091"`, for a Prometheus that scrapes pods by those annotations; no Service or Ingress in it exposes the port. Off the reference install, set the key and declare the port and annotations the same way where you want a scrape.

Limiting who may scrape is opt-in: the reference install applies no NetworkPolicy. [An example NetworkPolicy](../../deploy/networkpolicy-metrics.yaml) allows only port 9091 from a namespace selected by `kubernetes.io/metadata.name: monitoring` — change that value to your monitoring namespace's name — applied only by you, with `kubectl -n jellyscale apply -f deploy/networkpolicy-metrics.yaml`, together with a second policy in the same file that keeps the client port 8420 open from anywhere on `api` and `stream`, as it is without any policy, so applying the file changes nothing except who may reach 9091. Change 9091 in it to match your `metricsListen` port and 8420 to match your `listen` port where those differ. It needs a CNI that enforces NetworkPolicy; one that does not silently allows everything.

To read one pod without a Prometheus server, forward the pod's port (not the Deployment's, which would land on an arbitrary pod):

```sh
kubectl -n jellyscale port-forward pod/<pod> 9091:9091 &
curl -s localhost:9091/metrics | grep ^jellyscale_
```

Each process serves only itself: a job's speed and paused state exist only on the worker running it; the queue figures and active-playback gauge are read from Postgres at scrape time, the store bytes come from the last sweep, and the made location's configured store budget is the same on every worker, so every replica reports the same cluster-wide number — take one, don't sum them. The `job` label on `jellyscale_transcode_job_speed_ratio` and `jellyscale_transcode_job_paused` is a numeric job id shown only while the job runs, so stored series grow with jobs processed until retention drops them. Counters count from the process's start and reset on restart; a labelled series appears once it is first counted, only on the role that did the work, so an uncounted counter reads 0 or is absent. Database outage figures are each process's own view and reset on restart; store upload failures are counted per process on the role that handled the upload.

Every role, where `metricsListen` is set, also serves the Go runtime (`go_*`) and process (`process_*`) metrics.

The Postgres pool and outage state, every role (the outage figures are this process's view of Postgres, and reset when it restarts):

| Metric | Meaning |
|---|---|
| `jellyscale_db_pool_connections{state}` | Pool connections `acquired`, `idle` and `total`. |
| `jellyscale_db_pool_max_connections` | The pool's size limit. |
| `jellyscale_db_pool_acquires_total` | Connections acquired from the pool. |
| `jellyscale_db_pool_acquire_wait_seconds_total` | Time spent waiting to acquire a connection. |
| `jellyscale_db_outage_active` | 1 while this process has found Postgres away, 0 otherwise. |
| `jellyscale_db_outages_total` | Times this process found Postgres away since it started. |
| `jellyscale_db_recoveries_total` | Times this process saw Postgres back after being away since it started. |
| `jellyscale_db_outage_seconds_total` | Seconds this process has known Postgres to be away since it started, the present outage included. |
| `jellyscale_db_last_outage_seconds` | Seconds the last outage this process saw Postgres away lasted; 0 before one has ended. |

The transcode counters, every role (each process counts the events it handles, from its start):

| Metric | Meaning |
|---|---|
| `jellyscale_transcode_jobs_started_total` | Transcode jobs a worker began. |
| `jellyscale_transcode_jobs_ended_total{result,cause}` | Transcode jobs that ended, by `result` (`done`, `failed`, `interrupted` for cut short, or `helper_left_behind`) and bounded `cause`; see below. |
| `jellyscale_transcode_reaped_total{what}` | Recovery after a worker's liveness lock was gone: workers forgotten (`workers`) and jobs cut short (`jobs`). |
| `jellyscale_extraction_jobs_running{kind}` | Subtitle extractions (a text derivation counts as one) and chapter-picture jobs running. |
| `jellyscale_segment_wait_seconds{source,kind,outcome}` | Histogram of how long a segment request took. `source`: `store`, `waited`, `started`, `none`. `kind`: `reencode` or `copy`. `outcome`: `ok`, `timeout`, `failed`, `refused`, `canceled` (the client left, or the viewer asked for another segment than the request's), `error`. |
| `jellyscale_segment_stalls_total{kind}` | Segment requests that took longer than 5 seconds, whatever their outcome. |
| `jellyscale_segment_requests_refused_total{reason}` | Requests refused: `stopped`, `no_worker`, `other_version`, `busy`. |
| `jellyscale_copy_fallbacks_total` | Streams sent with their picture as it is that went on as an encode of the same codec, one per stream. |
| `jellyscale_conversion_stalls_total{counted}` | Re-encodes that made no segment for the stall limit while their worker lived, by `counted`: `true` when the stall is the film's own (three at one place refuse the film), `false` when it is not, and the viewer who waited gets one fresh job, unless a job of the spec stood still at the same place within five minutes. |
| `jellyscale_conversion_early_starts_total` | Viewers' conversion jobs queued before their ask for the piece, because no worker had room for a helper and the film made ended within 20 seconds of the viewer. |
| `jellyscale_transcode_check_opens_total{location,result}` | Made-store checks by a chunk check (`ok`, `not_found`, `failed`). |
| `jellyscale_playback_fall_behind_total{cause}` | Converted playbacks ended because the film fell behind real time, by `machine` or `store`. |
| `jellyscale_prepared_outcomes_total{outcome}` | Prepared rendition outcomes on this worker: `queued`, `ready`, `failed` or `preempted` (once per job or completion), and `budget_full` or `no_idle_worker` (once per prepare pass that waits). |
| `jellyscale_text_derivations_total{path,result}` | Text derivations of a PGS subtitle track that ended, by `path` (`ranged`: the film's cue points led to the track; `fallback`: ffmpeg copied the track out; `none`: the run ended before it read the film) and `result` (`stored`; `refused` for the film's own sake, such as a damaged or cut-short film or too many cues lost; `canceled`; `failed`). |
| `jellyscale_text_derivation_film_bytes_total{path}` | Bytes of films read to derive text, by `path` (`ranged` or `fallback`). |

`cause` on `jellyscale_transcode_jobs_ended_total` is one of: `completed`, `viewers_left` (a helper cancelled because no viewer was left), `preempted` (a prepare job starved by the viewers' jobs), `store` (a store read or write failed other than a missing object, or the made location was too slow), `database` (Postgres was away, or aborted the job for another transaction's sake: a deadlock or serialization failure), `interrupted` (the job was given up as cut short), `stopped` (the worker or request stopped it), `worker` (the worker's own machine, or the first stall at a place that was not the film's), `film` (the film's data), or `other`. This metric gained the `cause` label so each `result` can have several series: queries or alerts that expect one series per `result` should aggregate with `sum by (result)` or filter on `cause`.

The playback counters and active gauge, every role (counters are process-local; the active gauge is read from Postgres at scrape time and every role reports the same cluster-wide number — take one, not a sum):

| Metric | Meaning |
|---|---|
| `jellyscale_play_refusals_total{reason,cause}` | Refused Plays, by published refusal `reason` and `cause` (below). |
| `jellyscale_play_capped_total{result}` | Started Plays under a viewer's data cap that left the delivery to the server (not one that chose a rendition), by what was delivered: `file` (the film as it is), `copy` (its own picture copied over HLS), `prepared` (a prepared rendition), or a live re-encode and why the film's own picture was not sent: `unmeasured` (its peak bitrate was never measured), `counting` (a Matroska film whose Cues bound its peak over the cap, its packets queued to be counted), `over_cap` (its measured peak is over the cap) or `no_copy` (this device does not play the file as it is, and no copy of its picture is kept under a cap: none can be made, or it is AV1). |
| `jellyscale_playback_ended_total{reason,cause}` | Playbacks that ended mid-film, by published `reason` and `cause` (below). |
| `jellyscale_playbacks_active{state,delivery}` | Live playbacks read from Postgres at scrape time: not ended and reported within the two-minute silence, by `state` (`playing` or `paused`, the latest live report's pause flag) and `delivery` (`file` when the plan's delivery is absent or `file`, `converted` when HLS sends the picture as it is, `reencoded` when HLS re-encodes the picture). All six combinations are emitted, zeros included; absent from a scrape that cannot read Postgres. |
| `jellyscale_playback_trace_records_total{result}` | Failure-trace records the background writer handled: `saved` (written), `failed` (write failed) or `dropped` (its queue was full). |
| `jellyscale_playback_trace_recoveries_total` | Times the failure-trace writer saved a record again after its writes had failed. |
| `jellyscale_playback_database_retries_total` | Times a request for a film's file or segment read Postgres again after Postgres went away: the link check, and the keyframe index a segment is cut on. Each read made again is counted. A request that has waited a second for Postgres is answered `unavailable` and makes no read then, so one that Postgres stays away for may count none. |
| `jellyscale_playback_report_film_ahead_seconds{event,held}` | Histogram of the film made ahead of the viewer, in seconds, that each report of a re-encoded playback found: the `film_ahead_s` of the fall-behind warning and end lines, for every report. `event` is what the report brought: `ok` (neither), `warned` or `ended`. `held` is `true` when a segment ask of the playback waited a second or more since the report before. Counted by the `api` replica that took the report; a series is absent until its first count. |
| `jellyscale_playback_held_after_warning_total` | Stalls whose fall-behind warning was followed by a segment ask of the playback held for more than 4 s (one segment). Counted once per stall, however many reports it outlasts, by the `stream` replica holding the ask. |
| `jellyscale_playback_recoveries_total{event,cause}` | Incidents of a playback waiting out what the server cannot give it yet, by `event` and `cause`: `started` (a refused segment ask began an incident, counted once however often the player asks again), `exhausted` (its 20-second recovery budget could not pay for the next wait and the playback ended at the viewer's place) or `reset` (forty seconds of playback at real time forgave it; `cause` is `none`). `cause` is `no_worker_took` or `store_failing`, as below. Counted by the `stream` replica that refused the ask, or the `api` replica that took the report. |
| `jellyscale_playback_recovery_spent_seconds{event}` | Histogram of the recovery budget an incident had spent when it ended, by `event`: `exhausted` or `reset`. |

`reason` on `jellyscale_play_refusals_total` is the refusal `playback.Service.Start` answered: `not-ready`, `cannot-play-yet`, `device-cannot-play`, `film-unreadable`, `version-not-found`, `track-not-found`, `track-unavailable`, `rendition-unavailable`, `film-gone`, `machines-busy`, `machines-too-slow`, `cannot-convert-now`, `data-cap-not-met`, `account-stream-limit` or `unavailable`. Refusals answered by HTTP validation, title lookup or a non-playable title before `playback.Service.Start` are not counted. `reason` on `jellyscale_playback_ended_total` is `conversion-stopped`, `film-changed` or `film-gone`. Any other reason is counted as `unknown`. `cause` on either counter is the short identifier of the cause (the operator log carries its full phrase and `fix`), one of `role_cannot_convert`, `workers_busy`, `capacity_joining`, `machines_too_slow`, `store_slow`, `last_failed`, `no_worker`, `no_worker_took`, `job_failed`, `store_failing`, `index_changed`, `fell_behind_machine`, `fell_behind_store`, `database_away`, `cap_too_low`, `cap_sound_not_played`, `cap_not_reencoded`, `cap_rendition_not_met`, `cap_original_unmeasured`, `cap_original_counting`, `rendition_unavailable`, `lock_wait_expired`, `request_wait_ran_out`, `timed_out_starting`, `workers_memory_busy`, `workers_scratch_busy`, `no_worker_has_memory`, `no_worker_has_scratch`, `job_not_priced`, `no_worker_of_output_version`, `transcode_store_mismatch`, `no_transcode_store`, `admission_other`, `film_unreadable`, `film_gone`, `film_changed` or `account_stream_limit`; any other cause is `other`.

Playback trace records are kept seven days after the event and then deleted by the hourly cleanup (see [Playing films](playback.md#records)); the counters count from the process's start. A playback's row is deleted seven days after it ended or fell silent, and the active gauge counts only live rows. A playback ended for falling behind real time is also counted in `jellyscale_playback_fall_behind_total{cause}`. No playback metric label carries a title, viewer, device, link, path or record content.

Store traffic, `stream` and `worker` (each process counts the requests it handles, from its start):

| Metric | Meaning |
|---|---|
| `jellyscale_store_requests_total{location,operation,result}` | Calls to a store location by operation (`get`, `put`, `stat`, `list`, `delete`) and result (`ok`, `not_found`, `failed`, or `canceled` when the caller gave up: a viewer who left or a job that was stopped). |
| `jellyscale_store_bytes_total{location,operation}` | Bytes read by `get` and written by `put` on a store location. |
| `jellyscale_store_retries_total{location}` | Requests to a store location sent again after a failure that may pass, by location: object storage requests, and a disk location's `stat` and `get`. |
| `jellyscale_store_upload_failures_total{location,cause}` | Failed `put` calls by location and `cause`: `bad_key` (key rules refused the key), `unreachable` (the store could not be reached), `timeout` (the store timed out), `refused` (the store refused access), `interrupted` (the body or answer was cut short), `changed` (the object changed during the upload), `canceled` (the caller's deadline passed) or `failed` (any other store failure). A `put` its caller canceled is not an upload failure: it is counted `canceled` in `jellyscale_store_requests_total`. |

The worker's own gauges, `worker` only (read at scrape time; busy figures follow the jobs the worker runs and reset when it restarts):

| Metric | Meaning |
|---|---|
| `jellyscale_transcode_jobs_running{kind}` | Jobs this worker runs, paused ones included, by `reencode` or `copy`. |
| `jellyscale_transcode_job_speed_ratio{job,kind}` | Seconds of film a running job encodes per second of its own running time, over its last 10 seconds; absent until the job has run a second, gone when it ends. |
| `jellyscale_transcode_job_paused{job}` | 1 while a job's ffmpeg is paused at its lead limit. |
| `jellyscale_transcode_cores` | This worker's overall capacity, in reference cores. Admission fits a classed job against the smaller of its class rating and this overall figure. |
| `jellyscale_transcode_class_cores{class}` | This worker's capacity rating for each kind of job (`prepared`/`live`, tone mapped or not, 4K/HD), from `transcode_nodes.class_cores`; admission fits a classed job against the smaller of this and `jellyscale_transcode_cores`. |
| `jellyscale_transcode_capacity_assumed` | 1 while capacity is its assumed start (whole CPU quota or CPU set, or half the processors without one) and nothing has moved it. |
| `jellyscale_transcode_capacity_source{source}` | 1 for where capacity comes from: `declared`, `assumed`, `ceiling` or `learned`. |
| `jellyscale_transcode_capacity_quota_cores` | The CPUs that bound this worker: its CPU quota (cgroup v2 `cpu.max`) or its CPU set when that is smaller, whichever is less; 0 when neither bounds it. The start line's `bound` says which. |
| `jellyscale_transcode_capacity_unreadable` | 1 when the kernel's scheduler figures cannot be read and capacity stays at its start. |
| `jellyscale_transcode_capacity_below_dearest_row` | 1 when capacity is below the dearest row of the price table (4.0 cores). |
| `jellyscale_transcode_unhelped_jobs_total{reason,capacity}` | Re-encodes under 1.2 times real time that got no helper, by reason and capacity source. |
| `jellyscale_transcode_cores_busy` | Cores the jobs this worker runs cost, paused jobs included. |
| `jellyscale_transcode_memory_budget_bytes` | This worker's memory budget for transcodes, in bytes, after the reserve its slotted jobs keep; 0 holds nothing. |
| `jellyscale_transcode_memory_busy_bytes` | Bytes of that memory budget the jobs this worker runs hold now; the same figure admission counts. |
| `jellyscale_transcode_scratch_budget_bytes` | This worker's scratch budget for transcodes, in bytes; 0 holds nothing. |
| `jellyscale_transcode_scratch_busy_bytes` | Bytes of that scratch budget the jobs this worker runs hold now; the same figure admission counts. |
| `jellyscale_transcode_store_budget_bytes` | The made location's configured storage budget in bytes, the same on every worker: take one, not a sum; 0 when none is set. |
| `jellyscale_prepared_renditions{state}` | Prepared renditions in the cluster, by `state` (`ready`, `in_progress`, `failed`, `evicted`); every worker reports the same number. |
| `jellyscale_transcode_queue_cores` | Cores the queued jobs cost in the whole cluster: every worker reports the same number, so take one, not a sum. The signal [the optional autoscaler](#add-workers-as-viewing-grows-optional) scales workers on. |
| `jellyscale_metadata_enrichment_state{state}` | TMDB enrichment state shared through Postgres: `disabled` without `JELLYSCALE_TMDB_API_KEY`, `enabled` while working, or `unavailable` while the provider is refused, rate-limited, failing or timed out. The key is never a label. |
| `jellyscale_transcode_store_bytes` | Bytes the transcode store held when a sweep last listed it, in the whole cluster; absent until a sweep has listed it. |
| `jellyscale_transcode_queue_depth` | Transcode jobs waiting for a worker in the whole cluster; every worker reports the same number. |

## Routing

On the one address: `/api/stream/` to `stream`, the rest of `/api` to `api`, and everything else to Octave Web. Don't rewrite paths. If your web server serves Octave Web, any address that is not a file must answer `index.html`, or a TV's `/tv` approval page is missing.

## Check it

1. Each role's log says `Ready: jellyscale <role>.`, and each location says it answers.
2. The worker logs `Scan … finished:` with the numbers you expect.
3. Play a film that converts. The log carries one conversion's life by its job: queued by the stream replica that made it (`a conversion job was queued`, naming no worker), then active on its worker (`transcode started`), reused instead when its delivery is already made, and falling behind by name before a playback ends for it.
4. Sign in on Octave Web and open Films and Shows. Check that a person you didn't let in can't.

## Reference install

`deploy/kustomize/` installs one pilot instance with Kustomize: `base/` holds the three roles (one `api`, two workers, one `stream`, all `Recreate`), one Postgres instance and the Ingress, and each overlay adds a storage topology:

- `overlays/filesystem`: films on a share you already have, mounted read-only at `/films`; made files on a volume every worker and stream pod writes, at `/made`.
- `overlays/s3`: films in an S3-compatible bucket read with a read-only key; made files in a bucket of their own.

Nothing in it is highly available: not the database, the storage or the identity provider.

### GPU decode (optional)

The reference install requests no GPU. Each worker probes the render devices it finds at start and decodes on the GPU only the profiles that pass a real decode test ([workers.md](../engine/workers.md)); with no usable device it logs one line and runs as before. A job the worker will GPU-decode is priced at the measured saving, so admission counts what that worker really holds; a worker with no GPU, or a job that restarts partway through a film, keeps the CPU price.

**Homelab Intel (the tested example).** Install a device plugin that advertises your i915 render node, set the resource name in `deploy/kustomize/components/gpu/worker-gpu.yaml` to that name (`gpu.intel.com/i915` is only an example; no part of jellyscale reads it), then add the component to your storage overlay's `kustomization.yaml`:

```yaml
components:
  - ../../components/gpu
```

The component adds a device request and limit to the worker container and leaves its CPU, memory and scratch settings alone. This is the path the reference manifests and the free VAAPI driver were tested on.

**Other clusters and vendors.** The component is only an example patch: any device plugin works as long as the worker pod gets a VAAPI render node (a `/dev/dri/renderD*` device) readable by UID 1000, the user every role runs as, and the image carries the matching free VAAPI driver. A different vendor needs its own driver added to the image, which means rebuilding it — the reference `Dockerfile` installs `intel-media-va-driver` on amd64 only. Without both a readable node and its driver, the worker logs one line at start and takes the CPU path. Nothing here assumes a node label, a particular device-plugin resource name, a fixed render-node number, k3s, or an Intel GPU. Jellyscale advertises the profiles it actually found in the worker's row and in `jellyscale_worker_gpu_decode_profile{profile}`; check those to see what a worker can decode.

The portable parts — device discovery, CPU fallback, pricing and admission — are the same on every Kubernetes. The device-plugin setup, driver image and node preparation for EKS and GKE are **not tested** by this project; the homelab i915 component above is the only tested overlay. Treat managed Kubernetes as your own setup: confirm the render node is present and readable in the worker container before relying on a GPU price.

### Add workers as viewing grows (optional)

The reference install runs two fixed worker replicas. [KEDA](https://keda.sh) can size that Deployment from demand: install its released operator and CRDs (the `postgresql` scaler is part of it, no add-on; tested with 2.21.1), then add the opt-in component to your storage overlay's `kustomization.yaml` and apply the overlay as [Deploy](#deploy) says:

```yaml
components:
  - ../../components/autoscaling
```

Nothing else in the install changes, and no jellyscale process knows about KEDA: its operator reads the same Postgres the roles use, through a `postgresql` trigger on the worker `ScaledObject`. The query returns one number and no title, viewer or device leaves the database. No extra service, metrics scraper or cloud API is needed, so the same component applies on a homelab, EKS or GKE. Leaving the component out, or a cluster without KEDA, runs exactly as before: KEDA is optional cluster tooling, not a jellyscale dependency.

**KEDA's login and TLS.** KEDA never uses the database owner's secret `jellyscale-db-app`. The component adds a CloudNativePG `DatabaseRole` that makes the login role `jellyscale_scaler`, generates its password into the secret `jellyscale-scaler-password` and caps it at three connections; no credential is written into a manifest. The role reads only the columns the query reads, and writes nothing. The trigger uses `sslmode: verify-full`, so KEDA checks the database's certificate and its `jellyscale-db-rw.jellyscale.svc` name against the CloudNativePG CA. KEDA's `postgresql` scaler has no CA parameter of its own: it hands its connection string to pgx, which reads the CA file named by `PGSSLROOTCERT` in the KEDA operator's own environment. That is how KEDA 2.21.1 and its pgx 5.13 behave; check it again before running another KEDA release. Until both steps below are done the trigger cannot read its number, and `kubectl -n jellyscale describe scaledobject jellyscale-worker` says why.

1. Before applying the component, give the KEDA operator the CA certificate. Copy `ca.crt` alone: `jellyscale-db-ca` also holds `ca.key`, the key that signs the database's certificates, which must not leave the namespace.

   ```sh
   kubectl -n keda create secret generic jellyscale-db-ca-cert \
     --from-file=ca.crt=<(kubectl -n jellyscale get secret jellyscale-db-ca -o jsonpath='{.data.ca\.crt}' | base64 -d)
   ```

   Mount it in the `keda-operator` container and point `PGSSLROOTCERT` at it. With KEDA's Helm chart these values do that; installed from its YAML, add the same volume, mount and variable to the `keda-operator` Deployment.

   ```yaml
   operator:
     env:
       - name: PGSSLROOTCERT
         value: /etc/jellyscale-db-ca/ca.crt
   volumes:
     keda:
       extraVolumes:
         - name: jellyscale-db-ca
           secret:
             secretName: jellyscale-db-ca-cert
       extraVolumeMounts:
         - name: jellyscale-db-ca
           mountPath: /etc/jellyscale-db-ca
           readOnly: true
   ```

2. After applying the component, grant the role its columns once CloudNativePG has made it. `scaler-grants.sql` grants `CONNECT` on the database, `USAGE` on the `public` schema and `SELECT` on the query's columns of `transcode_nodes`, `transcode_jobs`, `playbacks`, `transcode_viewers`, `spec_generations` and `playback_failures`, and nothing else. It is idempotent; run it again after an upgrade that changes the query. The database owner cannot create roles, which is why the role is CloudNativePG's and this step is yours rather than a migration's.

   ```sh
   kubectl -n jellyscale wait databaserole/jellyscale-scaler --for=jsonpath='{.status.applied}'=true
   kubectl -n jellyscale exec -i -c postgres \
     "$(kubectl -n jellyscale get pod -l cnpg.io/cluster=jellyscale-db,cnpg.io/instanceRole=primary -o name)" \
     -- psql -v ON_ERROR_STOP=1 -d jellyscale < deploy/kustomize/components/autoscaling/scaler-grants.sql
   ```

What is left to you:

- `PGSSLROOTCERT` applies to every `postgresql` trigger in that KEDA install that names no CA of its own. On a KEDA shared with other databases, put all their CAs in the one file, or give this trigger a full `connection` string with its own `sslrootcert` in a secret you compose from the generated password.
- The copy in `keda` is yours to refresh. CloudNativePG renews its CA 7 days before the end of its 90-day validity; once the CA in the copy expires, KEDA stops trusting the database until you copy `ca.crt` again. A long-lived CA of your own in the cluster's `spec.certificates` avoids that.
- A query that reads a new column fails with `permission denied` until `scaler-grants.sql` from that release has run.
- The generated password never changes: with no `password.duration`, CloudNativePG 1.31 generates it once. If it leaks, `kubectl -n jellyscale annotate databaserole jellyscale-scaler cnpg.io/rotatePassword=true` has CloudNativePG generate a new one; then `kubectl -n keda rollout restart deployment/keda-operator`, since KEDA 2.21.1 does not watch the secret and reads it again only when it builds the trigger anew.

**The signal.** The query in `deploy/kustomize/components/autoscaling/scaledobject.yaml` returns the number of workers wanted: the two warm replicas plus one for each worker's worth of demand, which is read in reference cores:

- the stored cost of queued jobs in `transcode_jobs` within the queue's 6-second window and of running jobs whose lease lives — the figure behind [`jellyscale_transcode_queue_cores`](#metrics) plus the room admitted jobs occupy, so scale-down cannot take a worker that is still transcoding;
- a playback that waits: a report found its made film spent (`playbacks.spent_at`, of the span now running) and a segment ask of it was noted held in the last 15 seconds (`playbacks.held_at`). An end needs the same mark, so the signal rises before one. It does not while the made location fails to answer (`playbacks.store_failing_since`) or a store-caused job (`transcode_jobs.slow_cause = 'store'`) runs for the viewer or ended in the last 20 seconds, since more workers do not mend that;
- a machine-caused fall-behind record (`spec_generations.slow_cause = 'machine'`), never a store-caused one;
- a refused Play (`playback_failures`) whose reason is `machines-busy` or `machines-too-slow` — cores, memory, scratch or copy-bound capacity.

A fall-behind warning asks for nothing: `playbacks.behind_warned_at` only remembers that a stall was warned about, and the scaler may not read it (a resumed playback warned with 46 s already made ahead added a worker here before). Nor does a held ask beside film that stays ahead of the viewer: a player that buffers ahead holds asks while it plays well. Genuine shortfall — the made film spent and the conversion still behind — shows first as the waiting playback above, and after the end as the machine-caused record above, with the slow job's own running cost while it runs.

Each of the last three asks for one worker's capacity, taken from the live workers' own `transcode_nodes.cores`: the figure admission counts and [`jellyscale_transcode_cores`](#metrics) reports, which starts from the CPUs a worker was given. A worker given more CPUs is worth more, with no `worker.cores` hand tuning and no cores withheld from a new viewer. With no live worker row the query falls back to the reference install's 4 CPUs, so it still answers while workers start. The reasons are a fixed vocabulary: a slow made location, a viewer's cap, a database outage, `cannot-convert-now` and every other viewer or network health cause adds nothing, so the signal is meant to ask for capacity where the machines, not the made location or the viewer, are the bottleneck. That is intent, not a guarantee: repeated refusals and a too-slow job that cannot be shared can still ask for more workers. Queued work is read in the queue's 6-second window, running work while its lease lives, a waiting playback while its ask was noted held in the last 15 seconds (about the HPA's sync period, and a viewer who waits is noted every few seconds), and the other terms in a 60-second window, so demand that ends decays and the HPA scales back down. This is a scaling signal, not a capacity promise: it says nothing about how many streams one worker holds.

`targetQueryValue: 1` makes the query's value the HPA's desired replica count (the trigger's `metricType: AverageValue` is what makes that independent of how many replicas run now), and `minReplicaCount: 2` keeps the warm spare and is what prevents scale-to-zero: KEDA's activation threshold is ignored when `minReplicaCount` is set. Scale-up has no stabilization delay and scale-down has a five-minute one, one pod per minute. A new pod cannot be scheduled and ready inside the 20-second fall-behind window; the warm spare and the slow scale-down are the headroom that protects active playbacks, and the autoscaler replaces that spare after demand grew. Scale-to-zero and node autoscaling are out of scope: a new worker stays Pending until its node has the CPUs the manifest asks for, which is the cluster's own concern.

**Limits, measured and inferred.** These limits were measured on one disposable, single-node cluster driven with synthetic 4K HDR films, not proved on every cluster; the p50/p95 times below are inferred from the HPA's sync phase rather than measured over a full phase distribution.

- A new worker is replacement capacity, not a rescue for the viewer who caused the scale-up. At the HPA's worst sync phase it was counted about 16 s after demand appeared, and a fresh viewer's first stored segment came about 20 s in, while a queued job is given up after 6 s, or about 12 s if requeued. Over a uniform phase the times infer to p50 ≈ 11 s and p95 ≈ 17.5 s to a counted worker, and ≈ 14 s and ≈ 21 s to that first segment.
- A viewer who waits raises the signal only once a report has found its film spent, and a report judges only a span of 20 s or more, so the earliest is about 20 s after the playback's first report. That is at least a report interval (10 s) before an end, and longer for a conversion nearer real time, as an end also waits for 4 s of film lost since the mark and for production 12 s behind real time over the span: at 0.8x a span of more than 60 s, so about 40 s after the signal can rise. A held ask alone does not raise it, as a player that buffers ahead holds asks while it plays well. A viewer whose film recovered keeps the spent mark until a report finds 20 s ahead or its span begins afresh, and a film made to its last segment is not judged again, so its mark stays; an ask of such a viewer held meanwhile, as by a slow read of the made location that does not fail, asks for a worker. Each waiting playback asks for one worker's capacity, so two viewers of one film ask for two. The replica count follows only up to `maxReplicaCount`, and a running job's own cost already asks for a worker: beside one, a waiting playback adds a replica only where the maximum leaves room for it, and with none running or queued within the window it is the whole ask. The five-minute scale-down takes back what it adds. The rig tests show the rise in the signal, not the time to a counted worker on a cluster.
- A worker started beside busy siblings on the same CPU package can count fewer cores than its CPU allotment — 2.6 to 3.5 of its 4 cores on that host — and may not hold a 4K HDR job on its own. Check the new pod's `transcode capacity` line before assuming it can.
- Lowering `maxReplicaCount`, draining or rolling a node can stop a running job. It is cancelled, not handed to another worker, and production restarts only on the viewer's next request for a segment that was not made yet.

`maxReplicaCount: 3` is the connection budget of a stock Postgres (`max_connections=100`), and the sum is an estimate: each worker pod opens up to its pool's 16 connections plus three direct ones (its liveness lock, its lease keeper, and its liveness looks), and takes further direct connections intermittently for sweep locks and outage probes. The `api` and `stream` pools take 16 each, and each of those roles may open a failure writer's connection of its own — `stream` builds a `playback.Service` too — beside KEDA's query connection. To go higher, raise `spec.postgresql.parameters.max_connections` on the CNPG cluster first and leave headroom for the intermittent connections when recomputing; a worker that cannot take its lock or lease-keeper connection says so in its log and claims nothing.

**Check it.** Read the scaler and the HPA it owns, then the workers themselves:

```sh
kubectl -n jellyscale get scaledobject jellyscale-worker
kubectl -n jellyscale describe hpa keda-hpa-jellyscale-worker   # the external metric and desired replicas
kubectl -n jellyscale get pods -l app.kubernetes.io/component=worker
```

A new worker says `Ready: jellyscale worker.` and logs one `transcode capacity` line with its `cores`, `source`, `bound`, `quota` and `speed` — the capacity it found from its CPU allotment, also served as `jellyscale_transcode_cores`. That it takes load shows in its own `transcode started` lines naming jobs, `jellyscale_transcode_jobs_started_total`, `jellyscale_transcode_jobs_running{kind}` and `jellyscale_transcode_cores_busy` rising, while the cluster-wide `jellyscale_transcode_queue_cores` and `jellyscale_transcode_queue_depth` fall (take one worker's queue figures, never a sum). `a Play was refused` with `reason=machines-busy` or `machines-too-slow` should stop recurring, and `jellyscale_playback_fall_behind_total{cause="machine"}` should not rise. Where a playback does fall behind, the warning `a conversion is falling behind real time; its playback ends if it stays behind` and the end line's `cause`, plus `a Play was refused`'s `cause` and `fix`, say whether the machines or the made location are at fault: only `machine` is an add-worker instruction. A store-caused `cause` on `jellyscale_playback_fall_behind_total` or in those logs is a reason to investigate the made location, not to grow the worker count.

### Before you install

The identity provider is a prerequisite, set up on its own before this install, which neither deploys nor manages it ([sign-in.md](sign-in.md)). Tested with PocketID 2.19.3; supported: PocketID 2.19.3 or later, version 2 only. It must be on its own `https://` address, and its client's redirect address is `https://<your host>/api/v1/sign-in/return`.

You also provide:

- The [CloudNativePG](https://cloudnative-pg.io) operator, which runs the Postgres instance. Tested with 1.31.0. Install that exact release:

  ```sh
  kubectl apply --server-side -f https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v1.31.0/cnpg-1.31.0.yaml
  ```
- A host name of jellyscale's own, its TLS certificate, and an ingress controller as the cluster's default class. The controller must not rewrite paths or cache `/api`, and must pass the headers [sign-in.md](sign-in.md#addresses-https-and-reverse-proxies) lists unchanged.
- For `filesystem`: a PersistentVolume named `jellyscale-films` for your films share, `ReadOnlyMany`, with `persistentVolumeReclaimPolicy: Retain`. It must bind to the claim in `overlays/filesystem/volumes.yaml`: its `storageClassName` empty, like the claim's, or the same as the claim's if you change the claim's; its capacity at least the claim's request (1 Gi); and an access mode the claim asks for. The share must be readable by UID 1000, which every role runs as. A root-owned NFS share ignores the pods' `fsGroup`: make the share readable by everyone, or owned by UID 1000, rather than relying on group access. And a default storage class that offers `ReadWriteMany`, for made files.
- For `s3`: two buckets and a key for each: `films`, read-only — `s3:ListBucket` and `s3:GetObject`, nothing that writes or deletes; and `made`, read-write-delete — `s3:ListBucket`, `s3:GetObject`, `s3:PutObject` and `s3:DeleteObject`. The delete matters: the worker's sweep removes made pieces nothing has watched for a day, and without it that sweep fails on every delete. jellyscale uses path-style S3 requests (`UsePathStyle: true`).
- Compute capacity: `base/worker.yaml` requests and limits 4 CPUs and 4 GiB memory per replica with 2 replicas by default (8 CPUs and 8 GiB RAM for workers alone, plus ~300m CPU and 1.5 GiB across `api`, `stream`, and Postgres). Lower `replicas` or CPU/memory requests in your copied overlay if your cluster has less allocatable capacity.
- The server image, pulled from a release or pushed where your cluster pulls from, pinned by digest as [The server image](#the-server-image) says ([backup-restore-and-removal.md](backup-restore-and-removal.md#the-image-and-its-digest)).

These manifests don't serve Octave Web. To serve it, run your Octave Web release and add a `/` path for it to the Ingress, as [Routing](#routing) says.

### The server image

Every role runs the one image the repository's `Dockerfile` builds. A release publishes it for `linux/amd64` and `linux/arm64` as `ghcr.io/jellyscale-org/jellyscale:<version>`; the Intel VAAPI driver is in the `linux/amd64` image only ([GPU decode](#gpu-decode-optional)). Pin it by digest, never by tag, so every node runs the bytes you checked. Pre-release tags matching `vMAJOR.MINOR.PATCH-<prerelease>` (such as `v0.1.0-alpha.1`) are published as GitHub pre-releases.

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

**From a commit.** To run a commit no release names (every commit, until the first tag), build and push it yourself, then read the digest the registry gave it. A new install of Docker Desktop, or of Docker Engine 29 or later, keeps multi-platform images in its image store, so these commands work on it; an older Engine, or one upgraded from an older version that still uses classic storage drivers, needs the containerd image store or a `docker-container` builder ([Docker's multi-platform guide](https://docs.docker.com/build/building/multi-platform/)). The architecture you are not running is built under emulation, which is slow. A build step that fails with `exec format error` ran a binary of the other architecture on a host with no emulator for it: [install QEMU](https://docs.docker.com/build/building/multi-platform/#install-qemu-manually), or name only your own architecture in `--platform`.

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

**Pin it.** Put `$image` and `$digest` in your overlay's `kustomization.yaml` ([Deploy](#deploy), step 1), and record the digest with the deployment ([backup-restore-and-removal.md](backup-restore-and-removal.md)): a rebuild of the same commit may digest differently, so deploy the digest you recorded.

```sh
sed -i "s|^    newName:.*|    newName: $image|; s|^    digest:.*|    digest: $digest|" deploy/kustomize/overlays/filesystem/kustomization.yaml   # or overlays/s3
```

### Deploy

1. Copy `deploy/kustomize/`, and replace every placeholder (`grep -rnE 'example|your-client-id|0000000000000000' deploy/kustomize` lists them): the host in `base/ingress.yaml`; in your overlay's `jellyscale.conf`, `publicAddress`, the `identity.` keys (including `identity.operatorGroup`, or replace it with `identity.operators`), and for `s3`, each location's endpoint, bucket and region; in its `kustomization.yaml`, the image's name and the digest you recorded.
2. Make the namespace and the secrets. Keep the seal key in your secret store as well, apart from your backups.

   ```sh
   kubectl create namespace jellyscale
   kubectl -n jellyscale create secret generic jellyscale-identity \
     --from-literal=client-secret=<the client's secret> \
     --from-literal=seal-key="$(head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=')"
   kubectl -n jellyscale create secret tls jellyscale-tls --cert=<certificate file> --key=<key file>
   # s3 only:
   kubectl -n jellyscale create secret generic jellyscale-films-key \
     --from-literal=access-key-id=<id> --from-literal=secret-access-key=<secret>
   kubectl -n jellyscale create secret generic jellyscale-made-key \
     --from-literal=access-key-id=<id> --from-literal=secret-access-key=<secret>
   ```

3. Apply your overlay and wait for it. On the first apply the roles restart, saying `Not started: cannot reach Postgres`, until Postgres is ready.

   ```sh
   kubectl apply -k deploy/kustomize/overlays/filesystem    # or overlays/s3
   kubectl -n jellyscale wait cluster/jellyscale-db --for=condition=Ready --timeout=10m
   for role in api worker stream; do kubectl -n jellyscale rollout status deploy/jellyscale-$role --timeout=10m; done
   ```

To upgrade, stop every old pod first, then apply the new image. `Recreate` stops only a Deployment's own old pods, so applying while another role's old pods still run would let a new `api` pod migrate the database under them; migrations 26, 27, 29 and 35 raise `minimum_revision` (currently 35) so older releases refuse the upgraded database at start, but an already-running old pod is not stopped by that check (see [Roles](#roles)):

```sh
kubectl -n jellyscale scale deployment/jellyscale-api deployment/jellyscale-worker deployment/jellyscale-stream --replicas=0
kubectl -n jellyscale wait --for=delete pod -l app.kubernetes.io/name=jellyscale --timeout=5m
sed -i 's/^    digest:.*/    digest: sha256:<new digest>/' deploy/kustomize/overlays/filesystem/kustomization.yaml   # or overlays/s3
kubectl apply -k deploy/kustomize/overlays/filesystem    # or overlays/s3
kubectl -n jellyscale wait cluster/jellyscale-db --for=condition=Ready --timeout=10m
for role in api worker stream; do kubectl -n jellyscale rollout status deploy/jellyscale-$role --timeout=10m; done
```

Films playing then stop, and the apps play them again from where the viewer was.

### Smoke check

The steps of [Check it](#check-it), with these manifests:

```sh
kubectl -n jellyscale logs deploy/jellyscale-api        # Ready: jellyscale api, …
kubectl -n jellyscale logs deploy/jellyscale-stream     # Location films answers. … Ready: jellyscale stream.
kubectl -n jellyscale logs -l app.kubernetes.io/component=worker --prefix   # each worker: Location films answers. … Scan … finished:
kubectl -n jellyscale exec deploy/jellyscale-worker -- jellyscale scan report --config /etc/jellyscale/jellyscale.conf
curl -fsS https://<your host>/api                       # 200, with "service":"jellyscale"
```

Then sign in on Octave Web, as step 3 says.

### Remove

Back up first if you may want the instance back ([Back up](backup-restore-and-removal.md#back-up)), then remove it as [Remove an instance](backup-restore-and-removal.md#remove-an-instance) says. With these manifests, steps 1, 2 and 4, and step 3 for `filesystem`, are:

```sh
kubectl delete -k deploy/kustomize/overlays/filesystem    # or overlays/s3: the roles, the Ingress, the database and its volume, the made volume
kubectl delete namespace jellyscale                       # the secrets
```

If your storage class keeps volumes after their claims are deleted (`persistentVolumeReclaimPolicy: Retain`), the database and made volumes are left behind, `Released`, when the claims go. Check, and remove those two only — never the `jellyscale-films` volume, which is your own definition for your share:

```sh
kubectl get pv
kubectl delete pv <the released database volume> <the released made volume>
```

For `s3`, delete the made bucket's objects yourself. Films are never deleted: the `jellyscale-films` volume is kept and was only ever mounted read-only, and the films bucket was read with a key that cannot write. To install again on the same films volume, free it first: `kubectl patch pv jellyscale-films --type json -p '[{"op":"remove","path":"/spec/claimRef"}]'`.

## Replacing the earlier server

Nothing is carried over: accounts and watch history start fresh. Point the new server at the same film folders, read-only. Keep the old database until you are sure, then remove it.
