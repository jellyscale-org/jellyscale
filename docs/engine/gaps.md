# What the engine does not do yet

Known gaps of the carried-over code, as facts for whoever plans and designs. Nothing here is a plan or a priority: the product manager decides what is closed and when. See [README.md](README.md) for how to read this.

## Against the product

- **No lighter steps.** A re-encode makes one output: H.264, SDR, at most 1080 lines. There is no ladder of qualities, no stepping with the connection, and nothing lighter to fall back to when a worker falls behind. A viewer on a 4K or HDR screen gets 1080p SDR from any film that must be re-encoded.
- **Audio is not its own stream.** Each audio track is a spec of its own with the picture, so a language switch makes the picture again. The join proof for separate audio has not been made.
- **A subtitle can still cost the picture.** An image track is drawn into the picture for any player that can't draw it, and a styled or plain text track too when the player shows none.
- **Software only.** No GPU decode, tone map or encode; HEVC and AV1 are encoded only as a copy's fallback, never as a first choice.
- **One x264 preset, `veryfast`**, not part of the spec.
- **Disc images and disc folders** are not read. Format support is unresearched.
- **Nothing is made before it is asked for:** no next episode ready before Play, no versions made ahead.
- **Nobody is told why a film stalls.** A film that runs under real time shows as freezes; the viewer gets no reason.

## Still shaped by the earlier server

- **A spec is built from a request's query string** (`playback.ParseParams`, `Query`, `MasterURL`), validated every time. The product wants it built from a stored plan.
- **The decision reads another server's device statement** (`playback.ParseRequest`, `Decide`) and answers in its shapes and reason names.
- **Viewers and stops are keyed by a play session, a user and a device** as the earlier API named them (`transcode_viewers`, `play_session_id`).
- **The 100-nanosecond clock remains on playback-internal indices** (`readings.keyframes`, `video_end`, `dropped_keyframes`, `image_cues`), owned by the playback tasks.
- **Inherited table and column nouns remain in Postgres** (`items`, `media_sources`, `play_session_id`), owned by the playback tasks.
- **The engine's in-memory `MediaStream` shape remains** (`internal/media`, built from stored readings in `Reading.Streams()` and `Besides.Streams()` for `internal/spec`, `internal/subtitles` and `internal/transcode`), owned by the playback tasks.
- **Tests replay recorded observations in `compat/captures/`**, including the device statement most transcode tests use.
- **The engine's log lines, metrics and refusal reasons** use the earlier API's words.
- A database of the earlier server is not migrated.

## Playback work is not wired

The new worker role scans films and reads their facts in the background. It does not yet run the carried-over transcode, subtitle or chapter-picture jobs: registering and showing a transcode worker (`Worker.Present`, `Run`, `RunSubtitles`, `RunChapterImages`), the liveness connection's own URL, serving metrics, pool size, capacity and budget settings, and choosing when chapter pictures are wanted are not wired. The tag `pre-rebuild` has the earlier command (`cmd/jellyscale/main.go`).

Some of the engine now has **no caller and no test**, because only the earlier server called it: `transcode.Register` (a process that is no worker showing itself), `LivenessHeartbeat`, `WorkerAlive` and `ReadWorkers` (what a play can be offered), and `Jobs.Init` and `playback.CanRecode` (the fallback of a copy).

## Behaviour whose proof went with the earlier server

These were proven only through the earlier server's routes, command or scanner, or against an earlier release. **No test proves them now.** Where the engine has a part of one, it is named. The task named has to prove it again, or say why it no longer holds; the tag `pre-rebuild` has the old tests, named here by file.

| Behaviour | What the engine still has and proves | To be proven by | Old tests (`internal/api` unless named) |
|---|---|---|---|
| While Postgres is away, stored segments, ranges of the film, and stored subtitles and fonts go on being sent to viewers seen in the last 10 minutes, to nobody else, with no job started and no row written; a store failure waits; probes stay healthy; on return Postgres decides every request | `Jobs.Stored` reads without Postgres; jobs and workers survive an outage | JS-321 | `outage*`, `oneroute`, `access_forced`, `snapshot_read`, `image_outage`, the outage half of `store_refused` and of `segment_stream` |
| Sending a film as it is: ranges, `If-Range`, HEAD, the content type (WebM apart from Matroska), 404 before any body for a missing object, and a client that leaves ending the store read | `store.Reader` resumes and cancels | JS-308 | `playback_integration`, `content_type`, `stream` |
| A playback's links carry only what that playback may use, and a playlist asked for with a header credential carries none | Nothing | JS-308 | `playlist_token`, `access*` |
| When a copy's index is found wrong mid-film the viewer goes on: stored copy segments, then the encode of the same codec on the same layout, each led by its init segment and **decodable under the init the player already holds**; an AV1 copy stays AV1; one log line and one count per stream | The job drops the index, `Spec.Recoded`, and a segment sent after its init segment | JS-312 | `recovery_integration`, `recovery_fix` |
| A refused segment says why (viewer stopped; no worker, no free cores or only another output version, each retryable; timed out), and a job that fails leaves one log line however many requests it refuses | The errors of `Jobs.Segment` | JS-312, JS-313 | `transcode_integration`, `seek_failed_job_log` |
| Play offers a conversion only when it can start: a live job is joined from any process, also one with no transcode store; stores that differ and a worker of another output version refuse or fall back plainly | `Jobs.Admit`, `LiveJob`, `StoreMismatch` (`ReadWorkers` has no test) | JS-312, JS-316 | `transcode_integration`, `cores`, `audio_menu*` |
| A picked audio track that can't be delivered is refused with a reason, never played as another | Nothing | JS-316 | `audio_menu`, `playback_integration` |
| Which audio and subtitle a film starts with, and which tracks a viewer's languages hide | Removed: the rules followed another server | JS-316, designed anew | `audio_default*`, `subtitles_default*`, `hide_tracks*`, `original_language*`; `internal/spec` `audio_default`, `subtitle_default`, `language` |
| Subtitles reach a player: text in each format and time window, with its timestamp map; a stored track served with no worker; with no worker, nothing offered that can't be delivered; an asset store that can't be opened or never answers hides tracks and hangs nothing | Extraction, formats and windows (`internal/subtitles`), `FetchSubtitle` | JS-314 | `subtitles_integration`, `outage_subtitles` |
| Fonts are offered only once stored; one lost is made again; one that can't be read whole is answered empty | `FetchFonts`, `StartFonts` | JS-314 | `external_subtitles`, `subtitles_test` |
| A film's subtitle files that are added, changed or removed are noticed without reading the film, and nothing is converted until asked; an image file found unreadable stays hidden until it changes | `ReadBeside` and the files' own readings (numbers kept, never reused; a bad file hidden until it changes) | JS-304, JS-314, JS-315 | `external_subtitles`, `external_image_subtitles`, `external_image_hidden` |
| A PGS track or a `.sup` beside a film is sent as the file it is now, with ranges, whole even when replaced since it was listed; VobSub and DVB are drawn | `FetchSup`, drawing | JS-315 | `image_subtitles`, `external_image_subtitles`, `external_sup_replaced` |
| A play that draws an image track gets every image track stored, no other play starts an extraction, and no request of a play waits for it | `StartImageTracks` | JS-315 | `image_store*` |
| A chapter's picture is listed and served only while it can be: the option on, the job done, the picture of the file as it is now | The chapter-picture job and its rows | JS-327 | `chapter_images` |
| Each play's decision and its reasons can be seen, logged and counted once, with no title or path; a slow transcode's real speed is shown, held while paused | `Decide`'s reasons; `encode_speed` is recorded | JS-328 | `decision*`, `metrics`, `transcoding_info`, `transcoding_speed` |
| A real worker under a container's CPU limit starts at it, and one starved by other processes lowers its figure and ends no job | The estimator, on a kernel the test fakes | JS-328 | `cmd/jellyscale` `capacity_learning` |
| A worker's settings reach its row (cores, ceiling, pinned CPUs, helpers off, transcode budget), and settings that can't work stop the start | The worker's fields | JS-301, JS-318, JS-328 | `cmd/jellyscale` `cores*`, `worker_capacity`, `transcode_budget*`, `pool*`, `main` |
| With the liveness lock on a URL of its own, behind a session-mode or transaction-mode pooler, workers are told alive and dead rightly or the log names the setting | Liveness over the proxy the tests drive | JS-321, JS-328 | `cmd/jellyscale` `liveness_url*` |
| Old and new releases run side by side through an upgrade and a rollback: output versions across two builds, an older worker beside new ones, films read by an older release | `output_version` on rows of two versions in one build | JS-328 | `cmd/jellyscale` `output_version*`; `internal/transcode` `image_burn_upgrade`, and the older-release cases of `one_reaper`, `image_store_runs`, `image_burn_size` |
| A process told to stop finishes what it is sending, and readiness fails first and only where Postgres can't be reached | Workers stop cleanly | JS-320, JS-328 | `cmd/jellyscale` `failover`, `config_loud` |

## For whoever wires up playback

What a frozen or slow process can still do to the locks playback shares:

- **The sweep's delete of a segment can outlive its lock.** It runs inside the transaction that holds the spec's lock, which is ended after 5 s idle, so a slower delete can remove a segment a new job has just stored.
- **The asset sweep holds a session lock across a delete.** A frozen sweeper keeps it until its connection dies, and that source's puts, or every font put, wait for it.
- **A frozen process can queue several transactions on one shared lock** (`helpers`). Each is ended after 5 s in turn, so the others wait 5 s for each. (The collection's check claims take turns inside a process first, so a frozen worker holds them up once.) A check of a worker frozen inside a helper decision once refused a Play on a loaded machine, likely for this against the 6 s queue timeout (JS-320).

## For some films or some moments

- **Dolby Vision profile 5** is always re-encoded, and whether its colours come out right has never been observed.
- **A film whose image subtitles can't be copied out within an hour** keeps seeks that cost more the older the showing cue is ([subtitles.md](subtitles.md)).
- **A film with no cue points** (MPEG-TS, some Matroska files) can miss a showing image cue after a seek until its track is stored.
- **A film whose audio outlasts its video by 12 s or more** is re-encoded where it could be copied.
- **A film whose audio alone ends early** is not caught by the early-end check.
- **A subtitle file beside a film that is out of sync stays out of sync.**
- **During a Postgres switchover or restart** some requests are answered with a server error, and a subtitle can be refused for 30 s after a read that hit the outage.
- **A worker removed while films play** can cost a viewer a stall.
- **A store hiccup the reader recovers from** can still fail a subtitle, font or chapter-picture job.
- **Whether a text track is offered** can depend on the asset store's health at that moment.
- **A cheap second play can be refused** on a cluster that one shared heavy film fills.

## Capacity

- **A worker learns what it holds only from whole, dedicated cores.** On a shared host the figure can't see the competition.
- **The first heavy play after each worker start runs at the worker's own speed** until the viewer leaves: the learned figure is not kept across a restart, and lowering it ends no job.
- **A worker's own extraction slows its transcodes** (16 to 18% measured) and is not learned from. A lone worker can freeze a film while one runs.
- **A lone slow worker refuses what it can't hold.** A 4-core worker of an older generation holds about 2.2 to 2.3 reference cores against the 3.2 a 4K HDR re-encode costs.

## Never tried

- **Apple's player** has played none of the engine's streams. Nor has Android's, beyond one stand-in test of a link ([../players.md](../players.md)).
- **Real film content at scale:** the prices and most measurements come from synthetic sources.
- **A real cluster:** replicated Postgres, replicated or remote object storage, and a load test with video.
- **AWS S3 itself.**

## In the tests

- No test in the merge queue fails if subtitle files beside a film on S3 are refused, or if a drawn image subtitle draws nothing.
- Tests put films' rows in the database with `internal/library/librarytest`, which reads each film, and the subtitle files beside it, with the engine and keeps none of a collection's rules. It proves nothing about reading a collection.
- A fresh install logs an error on every asset sweep because the assets location does not exist yet.
- [test-history.md](test-history.md) lists failures seen once and never explained.
