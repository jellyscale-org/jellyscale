# Metrics

Set `metricsListen` (a host and port, as `listen`) and every role serves Prometheus text exposition at `/metrics` on that address, on a listener of its own: the client port never has `/metrics`, so the ingress cannot reach it. Left out, nothing listens. An address refused at start stops every role: one that is no host and port, one already taken, or one equal to `listen` in any form — `/metrics` never shares the client address.

**The listener has no authentication.** Port 9091 is unauthenticated and must never be published through an Ingress, a Service of type LoadBalancer or NodePort, or a tunnel; bind it only to a trusted operator network, and nothing in it carries a title or a file path. A scrape asks Postgres for the cluster-wide gauges (the active-playback gauge and queue figures, each query bounded by a 2-second timeout), so anyone who can reach the listener can trigger those queries. The reference install sets `metricsListen = 0.0.0.0:9091` and, in the same overlays, declares the `metrics` container port on each role and annotates each pod `prometheus.io/scrape: "true"`, `prometheus.io/path: /metrics`, `prometheus.io/port: "9091"`, for a Prometheus that scrapes pods by those annotations; no Service or Ingress in it exposes the port. Off the reference install, set the key and declare the port and annotations the same way where you want a scrape.

## Prometheus Operator scraping (opt-in)

Prometheus Operator installs such as `kube-prometheus-stack` ignore pod scrape annotations. Both the Helm chart and Kustomize offer an opt-in `PodMonitor` that scrapes the private `metrics` container port directly on `api`, `stream`, and `worker` pods without exposing port 9091 on any Service or Ingress.

With Helm (requires `monitoring.coreos.com/v1` CRDs):

```sh
helm upgrade jellyscale deploy/helm/jellyscale --reuse-values \
  --set metrics.podMonitor.enabled=true
```

If your Prometheus Operator filters `PodMonitor` objects by label (for example `release: kube-prometheus-stack`), add it with `--set metrics.podMonitor.labels.release=kube-prometheus-stack`.

With Kustomize, add the optional component to your overlay's `kustomization.yaml`:

```yaml
components:
  - ../../components/prometheus-operator
```

If your Prometheus Operator filters `PodMonitor` objects by label (for example `release: kube-prometheus-stack`), patch the matching label onto `PodMonitor/jellyscale` in your overlay.

Leaving the option unset keeps default Helm and Kustomize renders unchanged.

## Grafana dashboard

Import [deploy/grafana/jellyscale-dashboard.json](../../deploy/grafana/jellyscale-dashboard.json) in Grafana (**Dashboards → New → Import → Upload dashboard JSON file**), and pick your Prometheus datasource from the dashboard's **Datasource** dropdown if you have more than one. The dashboard uses a portable `${datasource}` variable and an optional `namespace` filter (default `All`), deduplicates cluster-wide gauges per namespace with `max`, and covers viewing, worker capacity and queue, conversion jobs, media storage, library and discovery, and database metrics. Only Jellyscale's own metrics are included (no cluster-specific datasources, namespaces, log panels, or Postgres operator panels).

The dashboard counts events from a 15-second subquery, not with `increase()` or `rate()`, which leave out the first event of a counter that first appears above zero; copy that form into your own queries if you need the first one. It expects a scrape interval of 15 s or more, and reads `jellyscale_db_pool_max_connections` and `process_start_time_seconds` from the same scrape as the counters (same `instance` and `job`), so keep both if you filter what Prometheus stores. An event made while Prometheus was not collecting, on a series it had never seen, by a process running for more than five minutes, is not counted. These queries load far more samples than `increase()`: a graph over weeks with hundreds of live series can pass Prometheus's `--query.max-samples` and show an error; the 24 h totals do not grow with the dashboard's time range.

Limiting who may scrape is opt-in: the reference install applies no NetworkPolicy. [An example NetworkPolicy](../../deploy/networkpolicy-metrics.yaml) allows only port 9091 from a namespace selected by `kubernetes.io/metadata.name: monitoring` — change that value to your monitoring namespace's name — applied only by you, with `kubectl -n jellyscale apply -f deploy/networkpolicy-metrics.yaml`, together with a second policy in the same file that keeps the client port 8420 open from anywhere on `api` and `stream`, as it is without any policy, so applying the file changes nothing except who may reach 9091. Change 9091 in it to match your `metricsListen` port and 8420 to match your `listen` port where those differ. It needs a CNI that enforces NetworkPolicy; one that does not silently allows everything.

To read one pod without a Prometheus server, forward the pod's port (not the Deployment's, which would land on an arbitrary pod):

```sh
kubectl -n jellyscale port-forward pod/<pod> 9091:9091 &
curl -s localhost:9091/metrics | grep ^jellyscale_
```

Each process serves only itself: a job's speed and paused state exist only on the worker running it; the queue figures and active-playback gauge are read from Postgres at scrape time, the store bytes come from the last sweep, and the made location's configured store budget is the same on every worker, so every replica reports the same cluster-wide number — take one, don't sum them. The `job` label on `jellyscale_transcode_job_speed_ratio` and `jellyscale_transcode_job_paused` is a numeric job id shown only while the job runs, so stored series grow with jobs processed until retention drops them. Counters count from the process's start and reset on restart; except where noted as pre-initialized below, a labelled series appears once it is first counted, only on the role that did the work, so an uncounted counter reads 0 or is absent. Database outage figures are each process's own view and reset on restart; store failure and upload failure counters are per process on the role that handled the call.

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
| `jellyscale_copy_fallbacks_total` | Streams sent with their picture as it is that went on as an encode of the same codec, one per stream. |
| `jellyscale_conversion_stalls_total{counted}` | Re-encodes that made no segment for the stall limit while their worker lived, by `counted`: `true` when the stall is the film's own (three at one place refuse the film), `false` when it is not, and the viewer who waited gets one fresh job, unless a job of the spec stood still at the same place within five minutes. |
| `jellyscale_conversion_early_starts_total` | Viewers' conversion jobs queued before their ask for the piece: a sound track's where its stored pieces end within the lead of the viewer, and a picture's where no worker had room for a helper and the film made ended within 20 seconds of the viewer. |
| `jellyscale_transcode_check_opens_total{location,result}` | Made-store checks by a chunk check (`ok`, `not_found`, `failed`). |
| `jellyscale_playback_fall_behind_total{app,cause}` | Converted playbacks ended because the film fell behind real time, by `machine`, `store` (the made location) or `film` (the film's storage). `film` is said only where the worker's read of the film was in flight for most of a 10 s window in which the conversion was below real time; a mixed or unclear case is `machine`. |
| `jellyscale_prepared_outcomes_total{outcome}` | Prepared rendition outcomes on this worker: `queued`, `ready`, `failed`, `preempted`, `evicted` or `regenerated` (once per job, completion, eviction or regeneration), `budget_full` (when the first rendition this worker finds without room is another than it last counted, or has had room since; not once per pass) and `no_idle_worker` (once per prepare pass that waits). |
| `jellyscale_text_derivations_total{path,result}` | Text derivations of a PGS subtitle track that ended, by `path` (`ranged`: the film's cue points led to the track; `fallback`: ffmpeg copied the track out; `none`: the run ended before it read the film) and `result` (`stored`; `refused` for the film's own sake, such as a damaged or cut-short film or too many cues lost; `canceled`; `failed`). |
| `jellyscale_text_derivation_film_bytes_total{path}` | Bytes of films read to derive text, by `path` (`ranged` or `fallback`). |
| `jellyscale_subtitle_delivery_total{kind,readiness}` | Subtitle delivery lookups by `kind` (`webvtt`, `derived`, or `bitmap`) and `readiness` (`prepared`: deliverable asset served immediately without extraction wait; `warming`: promoted an active proactive job or began rendering a bitmap manifest from already-indexed cues or a stored image track, counted once; `cold`: started a fresh full-source extraction on a miss, excluding refused tracks and repeated 503 polls of an active job). |

`cause` on `jellyscale_transcode_jobs_ended_total` is one of: `completed`, `viewers_left` (a helper cancelled because no viewer was left), `preempted` (a prepare job starved by the viewers' jobs), `store` (a store read or write failed other than a missing object, or the made location was too slow), `database` (Postgres was away, or aborted the job for another transaction's sake: a deadlock or serialization failure), `interrupted` (the job was given up as cut short), `stopped` (the worker or request stopped it), `worker` (the worker's own machine, or the first stall at a place that was not the film's), `film` (the film's data), or `other`. This metric gained the `cause` label so each `result` can have several series: queries or alerts that expect one series per `result` should aggregate with `sum by (result)` or filter on `cause`.

The playback counters and active gauge, every role (counters are process-local; the active gauge is read from Postgres at scrape time and every role reports the same cluster-wide number — take one, not a sum):

| Metric | Meaning |
|---|---|
| `jellyscale_play_refusals_total{app,reason,cause}` | Refused Plays, by published refusal `reason` and `cause` (below). |
| `jellyscale_play_capped_total{result}` | Started Plays under a viewer's data cap that left the delivery to the server (not one that chose a rendition), by what was delivered: `file` (the film as it is), `copy` (its own picture copied over HLS), `prepared` (a prepared rendition), or a live re-encode and why the film's own picture was not sent: `unmeasured` (its peak bitrate was never measured), `counting` (a Matroska film whose Cues bound its peak over the cap, its packets queued to be counted), `over_cap` (its measured peak is over the cap) or `no_copy` (this device does not play the file as it is, and no copy of its picture is kept under a cap: none can be made, or it is AV1). |
| `jellyscale_playback_ended_total{app,reason,cause}` | Playbacks that ended mid-film, by published `reason` and `cause` (below). |
| `jellyscale_playbacks_active{app,state,delivery}` | Live playbacks read from Postgres at scrape time: not ended and reported within the two-minute silence, by `state` (`playing` or `paused`, the latest live report's pause flag) and `delivery` (`file` when the plan's delivery is absent or `file`, `converted` when HLS sends the picture as it is, `reencoded` when HLS re-encodes the picture). Every combination of `app`, `state` and `delivery` is emitted, zeros included; absent from a scrape that cannot read Postgres. |
| `jellyscale_playback_trace_records_total{result}` | Failure-trace records the background writer handled: `saved` (written), `failed` (write failed) or `dropped` (its queue was full). |
| `jellyscale_playback_trace_recoveries_total` | Times the failure-trace writer saved a record again after its writes had failed. |
| `jellyscale_playback_database_retries_total` | Times a request for a film's file or segment read Postgres again after Postgres went away: the link check, and the keyframe index a segment is cut on. Each read made again is counted. A request that has waited a second for Postgres is answered `unavailable` and makes no read then, so one that Postgres stays away for may count none. |
| `jellyscale_playback_report_film_ahead_seconds{event,held}` | Histogram of the film made ahead of the viewer, in seconds, that each report of a re-encoded playback found: the `film_ahead_s` of the fall-behind warning and end lines, for every report. `event` is what the report brought: `ok` (neither), `warned` or `ended`. `held` is `true` when a segment ask of the playback waited a second or more since the report before. Counted by the `api` replica that took the report; a series is absent until its first count. |
| `jellyscale_playback_held_after_warning_total` | Stalls whose fall-behind warning was followed by a segment ask of the playback held for more than 4 s (one segment). Counted once per stall, however many reports it outlasts, by the `stream` replica holding the ask. |
| `jellyscale_playback_recoveries_total{app,event,cause}` | Incidents of a playback waiting out what the server cannot give it yet, by `event` and `cause`: `started` (a refused segment ask began an incident, counted once however often the player asks again), `escalated` (the playback moved to a sustainable alternative rendition), `exhausted` (its 20-second recovery budget could not pay for the next wait and the playback ended at the viewer's place) or `reset` (forty seconds of playback at real time forgave it; `cause` is `none`). `cause` is `no_worker_took`, `store_failing`, `store_slow`, `job_failed` or `rendition_locked_unsustainable`, as below. Counted by the `stream` replica that refused the ask or applied the move, or the `api` replica that took the report. |
| `jellyscale_playback_recovery_spent_seconds{event}` | Histogram of the recovery budget an incident had spent when it ended, by `event`: `exhausted` or `reset`. |

`reason` on `jellyscale_play_refusals_total` is the refusal `playback.Service.Start` answered: `not-ready`, `cannot-play-yet`, `device-cannot-play`, `film-unreadable`, `version-not-found`, `track-not-found`, `track-unavailable`, `rendition-unavailable`, `film-gone`, `machines-busy`, `machines-too-slow`, `cannot-convert-now`, `data-cap-not-met`, `picture-limit-not-met`, `server-picture-limit-not-met`, `account-stream-limit` or `unavailable`. Refusals answered by HTTP validation, title lookup or a non-playable title before `playback.Service.Start` are not counted. `reason` on `jellyscale_playback_ended_total` is `conversion-stopped`, `film-changed` or `film-gone`. Any other reason is counted as `unknown`. `cause` on either counter is the short identifier of the cause (the operator log carries its full phrase and `fix`), one of `role_cannot_convert`, `workers_busy`, `capacity_joining`, `rehearsal_unconfirmed`, `machines_too_slow`, `store_slow`, `last_failed`, `no_worker`, `no_worker_took`, `job_failed`, `store_failing`, `index_changed`, `fell_behind_machine`, `fell_behind_store`, `fell_behind_film`, `database_away`, `cap_too_low`, `cap_sound_not_played`, `cap_not_reencoded`, `cap_rendition_not_met`, `cap_original_unmeasured`, `cap_original_counting`, `rendition_unavailable`, `rendition_locked_unsustainable`, `lock_wait_expired`, `request_wait_ran_out`, `timed_out_starting`, `workers_memory_busy`, `workers_scratch_busy`, `no_worker_has_memory`, `no_worker_has_scratch`, `job_not_priced`, `no_worker_of_output_version`, `transcode_store_mismatch`, `no_transcode_store`, `admission_other`, `film_unreadable`, `film_gone`, `film_changed`, `account_stream_limit`, `subtitle_bitmap_unsupported`, `subtitle_webvtt_unsupported`, `subtitle_unreadable`, `subtitle_not_webvtt`, `audio_not_played_over_hls`, `audio_not_converted`, `beside_track_not_delivered` or `track_missing_on_copy`; any other cause is `other`.

Playback trace records are kept seven days after the event and then deleted by the hourly cleanup (see [Playing films](playback.md#records)); the counters count from the process's start. A playback's row is deleted seven days after it ended or fell silent, and the active gauge counts only live rows. A playback ended for falling behind real time is also counted in `jellyscale_playback_fall_behind_total{app,cause}`.

`app` on these playback metrics is the kind of app the playback's device signed in as: `web`, `android-tv`, `android-mobile`, `apple-mobile`, or `other` for an app of no known kind and for a device that has since signed out. Several series share every other label, so add them up: over replicas, take `max by (app, state, delivery)` of the active gauge before any `sum`. No playback metric label carries a title, viewer, device, link, path or record content.

Store traffic, `stream` and `worker` (each process counts the requests it handles, from its start):

| Metric | Meaning |
|---|---|
| `jellyscale_store_requests_total{location,operation,result}` | Calls to a store location by operation (`get`, `put`, `stat`, `list`, `delete`) and result (`ok`, `not_found`, `failed`, or `canceled` when the caller canceled or its deadline passed: a viewer who left or a job that was stopped). |
| `jellyscale_store_bytes_total{location,operation}` | Bytes read by `get` and written by `put` on a store location. |
| `jellyscale_store_retries_total{location}` | Requests to a store location sent again after a failure that may pass, by location: object storage requests, and a disk location's `stat` and `get`. |
| `jellyscale_store_failures_total{location,operation,cause}` | Failed calls across all store operations (`get`, `put`, `stat`, `list`, `delete`) by location and `cause`: `bad_key` (key rules refused the key), `unreachable` (the store could not be reached), `timeout` (the store timed out), `refused` (the store refused access), `interrupted` (the body or answer was cut short), `changed` (the object changed during the call) or `failed` (any other store failure). Calls a caller canceled or whose caller deadline passed are not included: they are counted `canceled` in `jellyscale_store_requests_total`. |
| `jellyscale_store_upload_failures_total{location,cause}` | Failed `put` calls by location and `cause`: `bad_key` (key rules refused the key), `unreachable` (the store could not be reached), `timeout` (the store timed out), `refused` (the store refused access), `interrupted` (the body or answer was cut short), `changed` (the object changed during the upload) or `failed` (any other store failure). A `put` its caller canceled or whose caller deadline passed is not an upload failure: it is counted `canceled` in `jellyscale_store_requests_total`. |

Stream segment refusal counter, `stream` only (each replica counts post-route `getPlaybackSegment` handler refusals, matching `jellyscale_play_refusals_total`'s boundary; pre-route refusals such as unknown addresses or readiness probes are not counted):

| Metric | Meaning |
|---|---|
| `jellyscale_segment_requests_refused_total{reason}` | Post-route `getPlaybackSegment` requests refused (at most once per HTTP response; zero when a retry succeeds or the client cancels), by bounded `reason`: `stopped`, `no_worker`, `other_version`, `busy`, `unavailable`, `playback_ended`, `stream_moved`, `not_offered`, `too_busy`, `failed`, or `other`. All eleven series are pre-initialized to `0` at startup so `increase()` and `rate()` see the first refusal after a rollout. |
| `jellyscale_subtitle_wait_seconds{kind,outcome}` | Histogram of viewer wait time for subtitle delivery requests on `stream`, by `kind` (`webvtt`, `derived`, or `bitmap`) and `outcome` (`served`, `pending`, or `failed`). |

The worker's own gauges, `worker` only (read at scrape time; busy figures follow the jobs the worker runs and reset when it restarts):

| Metric | Meaning |
|---|---|
| `jellyscale_transcode_jobs_running{kind}` | Jobs this worker runs, paused ones included, by `reencode`, `copy` or `audio`. |
| `jellyscale_transcode_jobs_hardware_total{kind,decode,encode}` | Transcode job ffmpeg runs started on this worker, by `kind` (`reencode`, `copy`, `audio`), `decode` (`vaapi`, `cpu`), and `encode` (`cpu`, `copy`; audio-copy jobs report `audio`/`cpu`/`copy`). Counted only after ffmpeg starts; a job that falls back from GPU decode to CPU counts once under each decode mode. Pre-initialized at `0` for `reencode`/`cpu`/`cpu`, `reencode`/`vaapi`/`cpu`, `copy`/`cpu`/`copy`, `audio`/`cpu`/`cpu`, and `audio`/`cpu`/`copy`. |
| `jellyscale_proactive_subtitle_jobs_total{kind,result}` | Proactive background preparation jobs (`priority > 0`), of subtitles and pictures, that ended on this worker, by `kind` (`text`, `beside`, `images`, `chapters`, or `pictures`) and `result` (`completed`, `failed`, or `yielded`). Pre-initialized at `0` for all fifteen combinations on worker startup. |
| `jellyscale_transcode_jobs_running_by_hardware{kind,decode,encode}` | Jobs this worker runs, paused ones included, by `kind` (`reencode`, `copy`, `audio`), `decode` (`vaapi`, `cpu`), and `encode` (`cpu`, `copy`; audio-copy jobs report `audio`/`cpu`/`copy`). Switches from `vaapi` to `cpu` immediately when a job falls back to CPU decode. |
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
| `jellyscale_prepared_4k_files{state}` | 4K films and episodes that keep a 1080p copy, by `state` (`ready`, `remaining`), as the last preparer pass found; every worker reports the same number. Absent where no location sets `prepare` with `1080p`. |
| `jellyscale_prepared_4k_needed_budget_bytes` | About the `made.budget` that would hold every 4K file's 1080p copy; above `jellyscale_transcode_store_budget_bytes`, some are not made. Every worker reports the same number. |
| `jellyscale_transcode_queue_cores` | Cores the queued jobs cost in the whole cluster: every worker reports the same number, so take one, not a sum. The signal [the optional autoscaler](scaling-and-gpu.md#add-workers-as-viewing-grows-optional) scales workers on. |
| `jellyscale_metadata_enrichment_state{state}` | TMDB enrichment state shared through Postgres: `disabled` without `JELLYSCALE_TMDB_API_KEY`, `enabled` while working, or `unavailable` while the provider is refused, rate-limited, failing or timed out. The key is never a label. |
| `jellyscale_watch_state{location,state}` | Local filesystem watcher health per films location on this worker: 1 for the active state (`healthy`, `degraded`, `partial`, `unsupported`, `disabled`, or `standby`), 0 for others. |
| `jellyscale_watch_discovery_mode{location,mode}` | Effective discovery mode per films location on this worker: 1 for the active mode (`inotify`, `scheduled-only`, or `none`), 0 for others. |
| `jellyscale_watch_directories{location}` | Number of active `inotify` directory watches held by this worker for a location. |
| `jellyscale_watch_overflows_total{location}` | Total `inotify` queue overflow (`IN_Q_OVERFLOW`) events observed for a location on this worker. |
| `jellyscale_watch_retries_total{location}` | Total times this worker retried watching a location after `ENOSPC`, unmount, or watcher failure. |
| `jellyscale_watch_missed_events_needs_scan{location}` | Whether filesystem events may have been missed for a location with no scheduled scan to recover them (`1` yes, `0` no). Read from Postgres at scrape time, so every worker reports the same value: take one, not a sum. |
| `jellyscale_watch_last_reconciliation_timestamp_seconds{location}` | Unix timestamp of the last successful full reconciliation for a location. Absent until a full scan finishes for that location. Read from Postgres at scrape time, so every worker reports the same value: take one, not a sum. |
| `jellyscale_transcode_store_bytes` | Bytes the transcode store held when a sweep last listed it, chapter pictures included, in the whole cluster; absent until a sweep has listed it. |
| `jellyscale_transcode_queue_depth` | Transcode jobs waiting for a worker in the whole cluster; every worker reports the same number. |
| `jellyscale_worker_gpu_decode_profile{profile}` | 1 for each VAAPI decode profile this worker can currently use (`h264`, `hevc`, `hevc10`); absent without a usable render device or while temporarily disabled in cooldown after a GPU decode fault. |
| `jellyscale_worker_draining` | 1 while this worker is draining after `SIGTERM` or `SIGINT` and accepting no new work, 0 otherwise. |

Remote watcher hint endpoint counters, `api` only (each replica counts the requests it handles, from its start; no label carries a title, folder path, reason text, or credential):

| Metric | Meaning |
|---|---|
| `jellyscale_discovery_hint_requests_total{endpoint,result}` | Remote discovery requests handled on this `api` replica by `endpoint` (`hints`, `catch-up`, or `heartbeat`) and `result` (`accepted`, `coalesced`, `missed_events`, or `error`). |
| `jellyscale_discovery_hints_accepted_total{location}` | Folder hints accepted by this `api` replica from remote watchers, by declared films location. |
| `jellyscale_discovery_hint_refusals_total{reason}` | Remote discovery requests refused on this `api` replica by `reason`: `disabled`, `method_not_allowed`, `unknown_endpoint`, `unauthorized`, `unsupported_version`, `body_too_large`, `invalid_request`, `unknown_location`, `invalid_path`, `too_many_hints`, `rate_limited`, or `unavailable`. |

Remote watcher process metrics, `jellyscale watch --metrics-listen <addr>` only (unauthenticated operator listener with no database access; no label carries a title, file path, reason text, or credential):

| Metric | Meaning |
|---|---|
| `jellyscale_remote_watch_state{location,state}` | Current remote watcher health per mapped location: `1` for the active state (`healthy`, `degraded`, `partial`, or `unsupported`), `0` for others. |
| `jellyscale_remote_watch_directories{location}` | Number of active `inotify` directory watches held by this remote watcher for a location. |
| `jellyscale_remote_watch_backlog_folders{location}` | Number of deduplicated folder hints currently queued for delivery or retry for a location. |
| `jellyscale_remote_watch_hints_sent_total{location}` | Folder hints accepted by Jellyscale `api` from this remote watcher, by location. |
| `jellyscale_remote_watch_hints_retried_total{location}` | Folder hint delivery attempts kept for retry after a transient failure, by location. |
| `jellyscale_remote_watch_hints_dropped_total{location,reason}` | Folder hints dropped by this remote watcher, by location and bounded `reason` (`backlog_overflow`, `invalid_path`, or `rejected`). |
| `jellyscale_remote_watch_overflows_total{location}` | Total `inotify` queue overflow (`IN_Q_OVERFLOW`) events observed by this remote watcher, by location. |
| `jellyscale_remote_watch_retries_total{location}` | Total times this remote watcher retried watching a location after `ENOSPC`, overflow, unmount, probe failure, or watcher error. |
| `jellyscale_remote_watch_requests_total{endpoint,result}` | HTTP requests completed by this remote watcher, by `endpoint` (`hints`, `catch-up`, or `heartbeat`) and `result` (`accepted`, `retryable_error`, or `refused`). |
