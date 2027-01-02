# Films and shows

For the operator: how files become films and shows, what a scan does, and what you can't undo.

## Scanning

The `worker` role finds your films. A scan runs when a worker starts, on a repeating interval (every **15 minutes** by default), and when you ask. Both commands read the configuration file and the database password, as the roles do:

```
jellyscale worker --config <file>
jellyscale scan request --config <file> [--gone <location>]...
jellyscale scan report --config <file>
jellyscale scan status --config <file>
```

The report shows the latest meaningful scan: what it hid, held, left out, couldn't read, deferred, and wasn't sure of, each by file. Later quiet scheduled scans that change nothing and emit no new notices do not bury that report; instead the report appends one line naming the latest quiet scheduled scan and when it finished.

Scheduled scans are coordinated in Postgres across all worker replicas, so one interval produces one scan regardless of how many workers run. A scheduled scan never confirms a file as gone (`--gone`), and never drops or alters a confirmation you already have waiting.

Set `scan.interval` in the configuration file to change the interval (a duration between `1s` and `168h`, such as `5m` or `1h`), or set `scan.interval = off` to disable scheduled scans ([configuration.md](configuration.md#configuration)).

### Local disk watching

On Linux, workers also watch locally watchable disk locations automatically by default (`location.<name>.watch = auto`) using `inotify`, so completed films, episodes, sidecars, and local artwork appear within seconds without a scan request or importing-tool integration. Watching only triggers targeted folder inspection for additions, same-path updates, sidecars, and artwork; deletions, holds, renames, joins, and the 60-minute grace window remain solely with full scans.

- **Configuration:** set `location.<name>.watch = auto | on | off` per films location (`auto` is the default after upgrade). Set `watch = off` to disable watching for a location. `watch = on` explicitly opts in a disk location (such as single-host `mergerfs`), and is refused for `kind = s3`. `watch` is refused on `made.location`.
- **Covered vs. fallen-back filesystems:** under `auto`, Linux `statfs(2)` enables watching on `ext4`, `xfs`, `btrfs`, `zfs`, `tmpfs`, `overlayfs`, `f2fs`, and `bcachefs`. It falls back cleanly (no error loop, explicit reason logged) on `nfs`, `cifs`/`smb`, `smb2`, `9p`, `ceph`, `fuse`, unknown filesystem types, and `kind = s3`. Remote-change detection on network mounts is not promised.
- **Reliability and coordination:** one worker watches each location at a time using a single shared Postgres advisory-lock session per worker (at most one extra Postgres connection regardless of how many locations are watched). If that session drops, the worker stops watching within seconds. On queue overflow (`IN_Q_OVERFLOW`), the worker rebuilds the watch tree cleanly (even with scheduled scans off). On queue overflow (after rebuild), watcher or worker restart, or leadership takeover, watching queues a catch-up scan **when scheduled scans are on**; that catch-up scan behaves identically to a scheduled scan (it keeps the 60-minute grace wait, confirms nothing gone, and does not reset the loss baseline) and is rate-limited to at most once per minute so it runs promptly without waiting a full `scan.interval`.
- **Mass-loss baseline:** files added by watching or targeted folder inspection are marked `targeted` until a full scan finishes over them. They do not count toward a location's >50% missing-file hold baseline until that full scan finishes, so rapid watched additions never dilute a real mass loss; if a targeted addition is routinely deleted before the next full scan, it is hidden normally rather than falsely held.
- **Watch limits (`ENOSPC`):** if the node exhausts `fs.inotify.max_user_watches`, the worker tears down all partial watches for that location (never leaving it half-watched), logs `sysctl fs.inotify.max_user_watches` guidance, falls back to scheduled scans when enabled, and retries every 10 minutes.
- **With scheduled scans off:** turning `scan.interval = off` stops only scheduled scans — it **no longer stops additions** on watched locations unless `location.<name>.watch = off` is also set. With scheduled scans off, watching queues **no** full scan (start and requested scans are unchanged): missed events (overflow, restart, takeover, degraded fallback) and fallen-back locations get no additions until you run `jellyscale scan request` or start a worker.

### Discovery status

Run `jellyscale scan status --config <file>` to see how each declared films location is discovering new files right now, its watcher health, any fallback or partial reason, whether events may have been missed with no scheduled scan to recover them, and when the last successful full reconciliation finished.

Effective discovery modes:

- **`watching (inotify)`** (`inotify`): a worker is actively watching the location with Linux `inotify`.
- **`scheduled only`** (`scheduled-only`): no watcher is active on the location; scheduled full scans discover new files.
- **`none until a requested scan`** (`none`): neither watching nor scheduled scans are active; run `jellyscale scan request --config <file>` (or start a worker) to discover new files.

Watcher health states:

| State | Meaning | What to do |
|---|---|---|
| `healthy` | The whole location tree is being watched with no skipped folders or nested mounts of another filesystem type. | Nothing. |
| `partial` | Watching is active, but part of the location could not be covered: an unreadable subdirectory was skipped, a nested non-watchable mount was skipped, or a nested mount of another filesystem type was found inside the location. | Check the reported reason. Fix permissions on unreadable folders, or declare nested mounts as separate locations (or set `watch = off` if watching them is not wanted). Skipped folders and mounts are rechecked periodically. Scheduled scans cover missed folders when enabled; when scheduled scans are off, run `jellyscale scan request --config <file>` after fixing the cause. |
| `degraded` | Watching stopped or could not start because of a retryable problem (for example `ENOSPC` watch-limit exhaustion, an unreadable/missing/unmounted root, or a watcher error). The worker tore down any partial watches and retries every 10 minutes. | Check the reported reason. For `ENOSPC`, raise `fs.inotify.max_user_watches` on the host node or set `location.<name>.watch = off`. If scheduled scans are off, run `jellyscale scan request --config <file>` after fixing the cause. |
| `unsupported` | The location cannot be watched locally under `watch = auto` (for example `nfs`, `cifs`/`smb`, `smb2`, `9p`, `ceph`, `fuse`, an unknown filesystem type, or `kind = s3`). | Normal for remote or object storage. Keep scheduled scans enabled so new files are found automatically. For a single-host `fuse`/`mergerfs` mount where writes go through the mount, you may opt in with `location.<name>.watch = on`. |
| `disabled` | `location.<name>.watch = off` is set in configuration. | Nothing if intended. Remove `watch = off` (or set `auto`) to enable watching. |
| `standby` | No worker currently holds this location's watch lock (another worker is watching it, the worker is stopping, or no worker has reported yet). | Normal on standby worker metrics. If `jellyscale scan status` stays on `standby`, confirm a worker is running and can reach Postgres. |

Active leaders refresh their persisted status every 30 seconds; if a worker stops unexpectedly without clearing its row, `jellyscale scan status` marks the row `stale` after 2 minutes.

When events may have been missed (queue overflow, mount change, watcher restart after failure, leadership takeover, partial watch coverage, or degraded fallback) and scheduled scans are off, `jellyscale scan status` prints a `Missed events:` warning and `jellyscale_watch_missed_events_needs_scan{location}` is `1`. Run `jellyscale scan request --config <file>` to reconcile the location and clear the warning; targeted watching alone never clears it or updates `Last full reconciliation`.

### Remote watcher hint endpoint

When your media lives on a network mount (SMB/NFS) where workers cannot use local `inotify`, an optional authenticated operator endpoint on `api` lets a remote watcher running on the storage host report folder hints, catch-up scan requests, and periodic health heartbeats over HTTPS without database access or a viewer account. It is outside the viewer client contract.

- **Enabling:** set `JELLYSCALE_DISCOVERY_HINT_TOKEN` in the `api` role's environment (for example with `openssl rand -base64 32`; at least 32 characters, no whitespace or control characters). Never place it in `jellyscale.conf` (a `discovery.hintToken` line is refused). Unset, all requests under `/api/operator/v1/discovery/` are refused with `404` (`disabled`) and nothing is queued.
- **Credential scope and rotation:** this credential is separate from user accounts and grants only hint submission, catch-up requests, and watcher heartbeats for declared films locations. It is compared in constant time via SHA-256 digest and never logged or exported in metrics. To rotate, update `JELLYSCALE_DISCOVERY_HINT_TOKEN` on every `api` replica (restart `api`), then update the remote watcher.
- **TLS and network exposure:** send requests only over HTTPS (`https://`). Do **not** expose `/api/operator/v1/discovery/` over plain HTTP or unnecessarily to the public internet; keep it on a private network, VPN, or IP allowlist (and add mTLS at your proxy where available). Although `api` never reads media files and strictly bounds request sizes and rates, a stolen credential can still submit bounded hints or mark missed events until rotated.
- **Endpoints and protocol version:** every request is a `POST` with `Content-Type: application/json`, `Authorization: Bearer <token>`, and `Jellyscale-Discovery-Version: 1` (mismatched versions are refused with `409` and `supportedVersion: 1`; missing or malformed headers with `400`):
  - `POST /api/operator/v1/discovery/hints`: submits up to 100 relative POSIX folder paths (max 64 KiB body; `""` means location root). Absolute paths, `..`, `.`, `\`, trailing/double slashes, null bytes, control characters, and paths over 2,000 bytes reject the entire batch without queueing any hint. Pending distinct folder hints are durably capped in Postgres (default 200 per location, 1,000 globally across all `api` replicas; coalescing existing rows still succeeds), returning `429` with `Retry-After` when full. Accepted hints are written to `scan_hints` with `external = true`, enabling bounded worker visibility retries when SMB/NFS directory or attribute caches lag behind the remote change (default 4 retries across ~37 seconds before giving up cleanly without blocking other hints). External hint bursts never promote full catch-up scans faster than the 1-minute catch-up cooldown.
  - `POST /api/operator/v1/discovery/catch-up`: requests a full catch-up reconciliation (max 4 KiB body). Enforces a durable per-location cooldown of 1 minute across all `api` replicas (plus a global per-replica limiter). With scheduled scans enabled, repeats coalesce into at most one waiting scan (or a `reconcile` hint if a scan is running or recently finished). With scheduled scans disabled, no scan is queued and `missed_events_at` is recorded.
  - `POST /api/operator/v1/discovery/heartbeat`: reports remote watcher health (`healthy`, `degraded`, `partial`, or `unsupported`), optional bounded `reason` (max 256 bytes, no control characters), and `watchCount` (max 4 KiB body). Stored separately from local worker status in `collection_watch_status` and never clears missed-event markers or updates `Last full reconciliation`.
- **Visibility:** `jellyscale scan status` shows `Remote watcher:`, any `Remote reason:`, and `Remote freshness: stale` when a remote watcher has not sent a heartbeat for more than 2 minutes. Per-replica request, accepted-hint, and refusal counters are served on `api`'s `/metrics` listener ([Metrics](metrics.md)); refusal logs are rate-limited per reason and never echo folder paths, titles, or credentials.

#### Running `jellyscale watch` on the storage host

The existing `ghcr.io/jellyscale-org/jellyscale` container image (`amd64` and `arm64`) includes `jellyscale watch`. Run it on the NAS or storage host where the media filesystem is local, with a **read-only** bind mount, **no database access**, and only `JELLYSCALE_DISCOVERY_HINT_TOKEN` in the environment. It never reads or sends media file contents, refuses plain `http://` unless `--allow-insecure-http` is explicitly passed, refuses HTTP redirects so bearer tokens cannot leak, and stops cleanly on `SIGTERM`/`SIGINT` (exit `0`).

`docker run`:

```sh
docker run -d --name jellyscale-watch --restart unless-stopped \
  -e JELLYSCALE_DISCOVERY_HINT_TOKEN \
  -v /volume1/media/films:/media/films:ro \
  -v /volume1/media/shows:/media/shows:ro \
  ghcr.io/jellyscale-org/jellyscale:<appVersion> \
  watch \
  --server https://jellyscale.example.org \
  --map films=/media/films \
  --map shows=/media/shows
```

`docker compose`:

```yaml
services:
  jellyscale-watch:
    image: ghcr.io/jellyscale-org/jellyscale:<appVersion>
    restart: unless-stopped
    read_only: true
    environment:
      JELLYSCALE_DISCOVERY_HINT_TOKEN: ${JELLYSCALE_DISCOVERY_HINT_TOKEN}
    volumes:
      - /volume1/media/films:/media/films:ro
      - /volume1/media/shows:/media/shows:ro
    command:
      - watch
      - --server
      - https://jellyscale.example.org
      - --map
      - films=/media/films
      - --map
      - shows=/media/shows
      # Optional unauthenticated Prometheus listener on a trusted network:
      # - --metrics-listen
      # - 0.0.0.0:9091
```

Key flags:

- `--server <url>` (required): Jellyscale `api` base URL (`https://` required by default; `--allow-insecure-http` explicitly opts in to plain `http://` on a trusted private link).
- `--map <location>=<absolute-path>` (repeatable, required): maps a declared Jellyscale films location name to the absolute directory path inside the container.
- `--metrics-listen <addr>` (optional): serves Prometheus `/metrics` with bounded watcher metrics ([Metrics](metrics.md)); zero titles, paths, or credentials appear in labels.
- `--heartbeat-interval <duration>` (default `30s`), `--max-backlog <count>` (default `2000` distinct folders per location), `--flush-window <duration>` (default `500ms`), `--watch-retry-interval <duration>` (default `10m`).

`JELLYSCALE_DISCOVERY_HINT_TOKEN` is read only from the environment (never a CLI flag).

Behavior and reliability:

- **Copy/settle protection:** reuses Linux `inotify` with open-writer tracking, so files still being written do not emit a hint until closed (`IN_CLOSE_WRITE`) or moved into place (`IN_MOVED_TO`). Sibling closes while another file in the same folder is open mark the hint `needsStability = true`. Partial suffixes (`.part`, `.partial~`, `.tmp`, `.!qB`, `.crdownload`) and dotfiles are ignored.
- **Retry backlog and catch-up:** when `api` is unreachable or returns `429`/`5xx`, hints stay in a bounded deduplicated folder backlog and retry with exponential backoff (respecting `Retry-After`). If the backlog overflows, excess folder hints are dropped and a catch-up scan is requested. Catch-up scans are also requested after watcher startup/restart, `IN_Q_OVERFLOW`, and mount changes.
- **Watch limits (`ENOSPC`):** hitting `fs.inotify.max_user_watches` tears down every partial watch cleanly (nothing left half-watched), logs `sysctl -w fs.inotify.max_user_watches=524288` guidance (persist under `/etc/sysctl.d/`), reports `degraded` heartbeats, and retries after `--watch-retry-interval`.
- **Non-retryable refusals:** `401`/`403` (auth), `404` (`unknown-location` or `disabled`), `409` (protocol version mismatch), and `400`/`413`/`415` (rejected folders) are logged clearly without echoing credentials. Rejected `400` folder entries are dropped individually when `api` reports `index` so healthy folders keep flowing.
- **Watch count and memory cost (estimated):** Linux `inotify` uses **1 kernel watch per directory** (files do not consume watches). Combined kernel `inotify_inode_mark` plus Go map/tracking overhead is **estimated** at roughly **0.5–1 KiB per watched directory** (for example, ~5–10 MiB for 10,000 directories and ~50–100 MiB for 100,000 directories); actual kernel slab usage varies by kernel version and filesystem. Raise `fs.inotify.max_user_watches` above your total directory count across all containers on the host.

SMB and NFS mount cache settings on Jellyscale workers:

When `jellyscale watch` notifies `api`, workers still read the new file over your SMB or NFS mount. Client-side mount caching on the worker node can delay visibility even after a hint arrives:

- **NFS:** Linux NFS caches file attributes and directory entries by default (`actimeo`, or separately `acregmin`/`acregmax` and `acdirmin`/`acdirmax`, plus `lookupcache`). Typical defaults hold directory caches up to 30–60 seconds (`acdirmin=30,acdirmax=60` on many Linux kernels). **Default NFS attribute and directory caching is not promised to deliver 5-second discovery** — if the worker's cached directory listing misses the new file beyond Jellyscale's bounded external-hint retries (~37 seconds across 4 retries), discovery waits for the next full scan. Lowering `acdirmax`/`actimeo` (or setting `lookupcache=none` for directory lookups) shortens discovery delay at the cost of additional `GETATTR`/`READDIR` traffic to the NAS.
- **SMB / CIFS:** Linux `cifs` defaults to a shorter metadata cache (`actimeo=1` second on modern kernels), though raising `actimeo` or mounting with `cache=loose` holds stale directory entries longer and delays discovery. Use default `cache=strict` and a short `actimeo` if fast arrival visibility matters.

### Listing cost of scheduled scans

Each scan lists every declared films location once. An unchanged file is never opened or read: its size and modification time (disk) or ETag (S3) match the stored record.

On **S3-compatible object storage** (`kind = s3`), listing uses `ListObjectsV2` with the default page size of 1,000 objects, returning size and ETag inline (0 HEAD requests and 0 range reads for unchanged files). The figures below are **estimates** computed from that page size and interval; provider pricing varies (shown at $0.005 per 1,000 LIST requests as an illustrative S3 Standard rate):

| Library objects | `ListObjectsV2` / scan | At 15m (default, 96/day) | At 15m / month (~2,880 scans) | Estimated monthly LIST cost |
|---|---|---|---|---|
| 1,000 | 1 | 96 | 2,880 | ~$0.014 |
| 10,000 | 10 | 960 | 28,800 | ~$0.14 |
| 100,000 | 100 | 9,600 | 288,000 | ~$1.44 |

At `5m` (288 scans/day), multiply by 3; at `1h` (24 scans/day), divide by 4. On **disk** (`kind = disk`), each scan walks the directory tree and calls `lstat` on each entry without reading file bytes for unchanged files.

Every worker must declare the same films locations. While running workers differ, as during a rollout that changes them, scans wait and nothing is hidden. Moving the made location means stopping every worker.

## Reading files

A scan lists a film before it is read. Workers read each video's picture, sound, subtitle tracks and chapters in the background; there is no switch to turn reading on. Each worker reads two films at once, and has a third reader that only checks films already read, so that a changed film doesn't wait behind new ones. A fourth reader counts the packets of Matroska films once they are read: Play-asked counts first, and when none is waiting, Matroska films on `kind = disk` locations automatically in the background (see below). Changed films are checked first, then new films are read, then films that are read again. After an upgrade, the films already listed are read without a scan having to find them again. A film read by a release that did not store its start times plays as before until a worker has read them, which it does in the background with one short read per film, waiting while people watch. The report says how many wait, what could not be read and why.

A film is read whole or not at all.

**A Matroska film's peak bitrate is first a bound, counted automatically on disk and on demand on object storage.** The peak is the heaviest 4 seconds of a film's file. An MP4's is exact when the film is read. A Matroska film's is a bound from its Cues, which is not under the real peak unless the film's muxer writes a packet more than a second from its time, and may be well over it: by 2 bit/s for each byte of attachments, fonts among them, that the file holds ahead of its first Cluster (9 MB of fonts: 18 Mbit/s), so such a film is counted for more caps than others. A worker's fourth reader lists every packet of a Matroska film and replaces the bound with the exact peak, always claiming Play-asked counts first (preferring a disk copy when a reading has both). When no Play-asked count is waiting, it counts any read Matroska film that still holds a bound and has a copy on a `kind = disk` location — including network, FUSE, or SMB mounts configured as `kind = disk`, already-read disk films after an upgrade, and films moved from object storage to disk — scanning only the disk copy and never object storage. On `kind = s3` locations, counting stays on demand: only when a capped Play hits the bound is a count queued. Each count reads the whole film from its storage once: 36 GB for a 2-hour film at 40 Mbit/s, 48 minutes over a 100 Mbit/s link (computed). A worker counts one film at a time, beside its other readers and at the lowest CPU priority, so no check or read waits for it and it takes the CPU only after other work; its read does share your link and storage with viewers, at no more than the location's [read limit](configuration.md#background-read-limit). On shared and limited storage a count and a subtitle pass take turns, and a count a Play asked for goes before backlog passes. On shared storage a count nobody asked for also waits, or stops, while someone plays through Jellyscale and for a few minutes after. On shared and limited storage it also waits while a scan reads, held where it is if it was running. Play never waits for a count. The counter streams packets through a 4-second window with a 60-second reorder horizon, so long high-packet-rate films such as TrueHD remuxes complete in bounded memory instead of giving up after an hour. A count that takes 6 hours, plus twice what a read limit needs for the film and not counting time a scan holds it, is given up as passing jellyscale's limit, and a count that ended without a result is not asked for again by a Play: it is tried again when the film is read again. A film with no Cues and a fragmented MP4 have no peak, and nothing is counted for them. The worker's log says each film counted, each that could not be, and each whose real peak was above its bound.

**A changed file is checked before anything read from it is used again.** A file counts as changed when its size or modification time differs on disk, or its ETag differs on object storage. Until the check succeeds, nothing read earlier is used for that copy, and a film with no other ready copy isn't ready. The check reads samples of the content and the file's description, not the whole film. The same content and description keep what was read, also after a rename or a move between disk and object storage. Copies of one film whose descriptions differ are separate versions of one title, with one history; the report names them. Some files can't be checked this way, such as containers other than Matroska and MP4; each is read in full again for every new version, and the report names it. **A file replaced with other content waits for a scan,** which the check queues by itself.

## Scans nobody asked for

A check queues a scan when only a scan can settle what it found: a film replaced with other content, a film that is no longer there, or a subtitle or sound file beside a film that is no longer there (moved, removed, or either half of an `.idx`/`.sub` pair). This can happen while a file is still being copied. The report says that the server queued the scan and why, and names each film it waits for. Such a scan confirms nothing gone, and a scan you have waiting keeps your confirmations. One sighting queues one scan, however often the check is tried again; a file that changes again counts again. A store that refuses, times out or can't be reached queues nothing and is tried again.

## Files beside a film

A file in the video's folder, named as the video and then any dot-separated words, belongs to it:

- **Subtitles:** `.srt`, `.ass`, `.ssa`, `.vtt`, `.sup`, and `.idx` with its `.sub`. The name gives the language, `forced`, `default`, `sdh`, `cc` or `hi` (for the hard of hearing) and `commentary`; other words are the title. An `.idx` gives a track for each language it names. The text files can be played; `.sup` and `.idx` are listed, and can't be played yet.
- **Sound:** `.mka`, `.ac3`, `.eac3`, `.dts`, `.thd`, `.aac`, `.m4a`, `.flac`. What the file says of itself wins, and its name fills the rest. These are listed but can't be played yet.

At most 128 files are used for a video, and 32 languages of an `.idx`; the report says what is left out. A file added or changed is picked up by a scan. A changed one is checked without one. A file that is not what its name says is reported, and costs the film nothing.

**Every file is read for what it holds and nothing else.** A file that turns out to be a playlist or a manifest naming other files or addresses is not followed when it is read.

**Every version changing at once,** as after a restore or a re-upload, means no film is ready until it has been checked. A check reads samples of the content and the file's description, which is small for most Matroska files, the whole index of an MP4, and the whole of any fonts a Matroska file carries. Restoring a database backup does not by itself re-check untouched originals; the procedure is in [backup-restore-and-removal.md](backup-restore-and-removal.md).

These are **estimates for 10,000 films, computed from measurements on synthetic files**, with one worker. "Transfer" assumes a 100 Mbit/s link to your storage. "Waiting on requests" assumes storage 100 ms away. The two run at the same time, so expect at least the longer one before the last film is ready.

| If every film were like | Read | Requests | Transfer | Waiting on requests |
|---|---|---|---|---|
| MKV without fonts | 2.3 GB | 70,000 | 3 minutes | 40 minutes |
| MKV with 2.4 MB of fonts | 27 GB | 90,000 | 36 minutes | 50 minutes |
| 2-hour MP4, one sound track (index of 4.6 MB) | about 48 GB | 100,000 | about 1 hour | about 1 hour |
| 2-hour MP4, two sound tracks (index of 7.7 MB) | 80 GB | 100,000 | 2 hours | 1 hour |
| The same with 80 chapter names kept apart in the file | 80 GB | 890,000 | 2 hours | 2 hours |
| MKV with 100 MB of fonts | 840 GB | 180,000 | 19 hours | 2 hours |
| MKV with 340 MB of fonts | 3.3 TB | 480,000 | 3 days | 5 hours |

An MP4's index grows with the film's length and its number of tracks: a 4-hour film with 20 sound tracks had an 81 MB index. More workers check more films at once, but share your storage and link. None of the common tools we tried keeps chapter names apart in the file.

A film already playing when its version changes is checked at once. At 100 ms a request that took under 1 second for a plain film, about 2 seconds with 80 chapter names kept apart, and 5 seconds with 340 MB of fonts, plus the time to transfer what the check reads (26 seconds for those fonts at 100 Mbit/s). Playing through such a check isn't built yet.

**Slow storage can stop a film with very large fonts from being read.** A check or a first read may take up to 60 minutes. A first read takes the fonts about four times over: about 0.5 GB for a film with 100 MB of fonts, which needs more than about 1 Mbit/s, and about 1.5 GB with 340 MB, which needs more than about 3.3 Mbit/s (computed). Below that the film is reported as passing jellyscale's time limit, and each retry reads it again from the start. Reading such a film also takes memory: the media tool held 1.4 GB for the 340 MB one, a worker may read two at once, and past roughly 400 MB of fonts the film passes jellyscale's memory limit.

**Don't keep or restore a file's time after editing it.** On disk, an edit that leaves the size and the time as they were is not seen by anyone, and a viewer may then get the wrong track, subtitles or seek position with no warning. Tried: restoring the time with `touch -r` after `mkvpropedit` or `mp4track` hides the edit, and `exiftool -P` can where the old time had whole seconds; `cp -p`, `mv`, `rsync -a --checksum` and POSIX-format `tar` carry such a file over. Used as usual, none of those editors hides an edit. Not tried: graphical editors with a keep-the-date option, and disks or shares that keep coarse times. If you did this, update the file's time (`touch <file>`) and ask for a scan: the file is then checked and the edit found.

- **A file that is not a video, or has no picture,** is not read again until its content changes.
- **A store that refuses, times out or cuts a read** is never held against the film. That copy is tried again, and another copy of the film is read meanwhile.
- **A film that a check finds no longer there** is not held against the film: a scan is queued, once, and the report names it until the scan has run. The scan confirms nothing gone.
- **A read that fails for no known reason, or passes the time or memory limit,** is tried again after a minute, then after twice as long each time, up to once a day. So is one whose worker died during it. A new version of the file is tried at once. A worker that stops cleanly gives its read back, to be taken at once.
- **Past any other limit** (tracks, chapters, tool output, store requests or bytes, top-level elements, how many packets in it looks for the first picture), the file waits for a version of jellyscale that raises the limit or needs less of it. This does not mean it is damaged. A keyframe index or subtitle positions past a limit are left out, and the rest of the film is read.

Whenever jellyscale stops reading a file because of a limit of its own, the report and the worker's log name the limit.

Nothing made from a film, such as chapter pictures, is removed because the film waits to be checked or read. While workers declare different films locations, nothing is read.

MP4 chapter names are read by jellyscale rather than by the media tool. They have their own bound: at most 2,000 entries and 16 MiB, with at most eight reads at once. A file past that bound is reported as passing jellyscale's limit, not as damaged, and is read again when the limit is raised.

## Naming films

| Name | Listed as |
|---|---|
| `Example Film (2001).mkv`, `Example.Film.2001.1080p.BluRay.mkv` | Example Film, 2001 |
| `Example Film (2001)/movie.mkv`, or film files in a dedicated `Example Film (2001)/` folder with no year (alone) or the same year and common filename | Example Film, 2001 |
| `Example Film (2001) {tmdb-1234}.mkv`, `[imdbid-tt0000001]` | the identifier picks the exact provider record and groups copies |
| `Example Film (2001) - Director's Cut.mkv` | a cut of its own, linked to the film. Also Extended, Unrated, Uncut, Theatrical, Final Cut, Special Edition, Redux, `{edition-Name}` |
| `Example Film (2001) - Part 2.mkv`, `CD1` | one title for each part |
| `Example Film (2001).iso`, or a `BDMV` or `VIDEO_TS` folder | a film. It can't be played yet. Convert it to an MKV file without re-encoding; jellyscale does not decrypt protected discs |

**Give every film a year.** Without one a film is listed by its name alone, and is never matched or joined by name.

Several files carrying the same name, year and label with the same identifier, or kept together in the film's own folder (any ancestor folder below the location root named with the film's name and year, such as `Example Film (2001)/`, including subfolders like `4K/`), are one film with several versions; different cuts, parts, and editions remain separate titles. Name and year alone never combine two files that are both present, whether they are in separate folders, in mirrored locations, or in one shared folder (such as the location's root or a genre folder), including after a rename or year correction. Files that name different identifiers of the same kind (TMDB against TMDB, IMDb against IMDb) are never one film; a copy carrying only a TMDB identifier and another carrying only an IMDb identifier are not compared against each other. A film folder's identifier applies when the folder names that film (not a differently named file inside it, and a yearless folder does not name `movie.mkv`). An identifier never files, splits or joins a film or show with another listed film or show of a different name or year: both stay separate titles and every scan report names the pair and identifier. To separate an already-misfiled pair left over from an older version, give the misfiled file its own identifier and scan. Two or more listed films that share a name and year without disagreeing identifiers stay listed and playable, and every scan report notes the group as look-alikes; give each an identifier if they are different films, or give them the same identifier or keep them in the film's own folder (named with the film's name and year) if they are copies of one film.

A folder that has named a film — whether the file had no year (such as `movie.mkv`) or carried the same year with an original-language or release-tagged filename — goes on naming that file whatever you add beside it. Multi-film folders, flat folders, disc folders, extras folders, and files whose own year differs from the folder's year keep the filename's title (while still merging `{tmdb-N}` / `{imdb-ttN}` identifiers and preserving edition or part labels). Two cases read `movie` instead: a first scan that finds another video beside it, and renaming the folder while it holds a second video. A film renamed that way keeps its history. Name the file after the film to give it its name for good.

## Naming shows

Keep a show in a folder named after it, with its year, and a folder for each season: `Example Show (2009)/Season 01/Example Show - S01E02 - Title.mkv`. `1x02`, and in a season folder `02 - Title`, also work. A season folder may also be `S01`. Specials go in `Specials` or `Season 00`. A file of several episodes is named `S01E01-E02`; `S01E01-02`, `S01E01E02E03` and `1x01-1x02` also work. Two or more digits straight after a dash are a further episode, so put spaces around the dash before a title that starts with a number: `S01E02 - 24 Hours`.

A folder with a year and one without are two shows, even with one name. Add the year to join them. A TMDB (`{tmdb-1234}`, `[tmdbid-1234]`) or IMDb (`{imdb-tt0000001}`, `[imdbid-tt0000001]`) identifier on a show's folder selects that exact provider record for the show and its episodes when TMDB is enabled. An identifier on an episode file is not used.

## Recycle bins and system folders

Nothing in these folders is found, listed, played or prepared, whether on disk or in object storage, at any depth below a location's root and in any letter case:

| From | Folders |
|---|---|
| Synology | `#recycle`, `#snapshot`, `@eaDir` |
| QNAP | `@Recycle`, `@Recently-Snapshot`, `.@__thumb` |
| TrueNAS, Samba and ZFS | `.recycle`, `.zfs` |
| Windows | `$RECYCLE.BIN`, `System Volume Information` |
| macOS and Linux | any name starting `.Trash`, `lost+found` |

The location's own path may hold such a name. A file an earlier release recorded in one is hidden at the next full scan, with no `--gone` to run: whether it is still there or was deleted since, even if it was held, and even when most of a location's files are there. Until that scan it stays listed. Move it to an ordinary folder and its title comes back with its history. Nothing on your storage is deleted or changed.

## NFO files

Other media software, such as Jellyfin and Kodi, keeps `.nfo` files beside films and shows. With TMDB on, jellyscale takes the TMDB and IMDb identifiers from them, and nothing else, to choose a title's record.

- **Which files:** for a film, `<video name>.nfo`, then `movie.nfo` in a folder that holds no other film, folders below it included; the first that gives an identifier is used. A disc folder takes the `movie.nfo` inside it before the one of the folder above. For a show, `tvshow.nfo` in its folder, which also decides its episodes' records. Episode and season NFOs are not read.
- **What is taken:** `<tmdbid>`, `<imdbid>`, `<uniqueid type="tmdb">`, `<uniqueid type="imdb">`, and a film's `<id>` when it is an IMDb one. A show's `<id>` and TVDB numbers are never used. A link after the XML is ignored, and a file holding only a link gives nothing.
- **Order:** an administrator's pick, then an identifier in the file or folder name, then the NFO's, then the name search. An NFO never files, joins or splits titles.
- **When it can't be used:** if TMDB doesn't know the NFO's identifier, its identifiers point to different records, or the NFOs of one title's copies give different ones, a title with details keeps them and one without is searched by name. A file that is empty, isn't well-formed XML, or is over 1 MiB may be one being rewritten, so what it gave before still counts, and one that never gave an identifier gives none. A whole file without an identifier, or removing the file, takes it away. `jellyscale scan report` says each of these, and names each NFO that an identifier in a name overrules.
- **When it is read:** by scheduled, requested and worker-start scans, when the file is new or has changed (so the first after an upgrade reads each once). Adding, changing or removing one takes effect after such a scan, and the title keeps its watch history. Watching a folder does not read NFOs.

## Trailers, extras and samples

They are left out when the name **ends** by saying what they are (trailer, sample, featurette, behind the scenes, deleted scenes, interview, with a number if you like):

- after a film's year: `Example Film (2001)-trailer.mkv`, `Example Film (2001) - Trailer 2.mkv`
- attached to an episode code by a dash or brackets, **with no space**: `Example Show S01E02-trailer.mkv`
- after the name of a video beside it: `Example Film-trailer.mkv` next to `Example Film.mkv`
- for a sample, after the words that follow a film's year: `Example.Film.2001.1080p.x264-GRP.sample.mkv`

or when they are in a folder named `Extras`, `Featurettes`, `Trailers`, `Samples`, `Sample`, `Behind the Scenes`, `Deleted Scenes` or `Interviews` inside a film's or a show's folder.

Words set apart after an episode code are the episode's title, whatever they say: `S01E02 - The Interview` is an episode, and a trailer named `S01E02 - Trailer` is listed as a version of episode 2. A video named any other way is listed.

## Posters

A film's poster is `<file name>.jpg`, `<file name>-poster.jpg`, or `poster.jpg` in a folder that holds only that film. A show's is `poster.jpg` in its folder. `jpeg`, `png` and `webp` work too. A picture over 10 MiB is not chosen, and the scan report says so (`Picture … is not used: it is larger than 10 MiB.`); the next in that order is. No picture is made from a film. A title with no poster of its own is given TMDB's when [TMDB is on](#tmdb-facts-pictures-and-episode-stills).

## Kept pictures

Workers keep in the made location a copy of every poster and wide picture beside the films, and every smaller size of each picture and episode still, so that apps get them at once, also while a films location is slow or away. This is background work: it waits behind viewers and new films, and reads a shared location one file at a time. A changed picture replaces the old one once the new file has been read whole and decoded. A file that cannot be decoded is tried three times and then left until it changes; one that could not be read is tried again every ten minutes.

## Wide pictures

A film's wide picture (its background) is the first of these that exists, in this order: `<file name>-fanart`, `<file name>-backdrop`; `fanart`, `backdrop` in a folder that holds only that film (or inside a disc folder); then `<file name>-landscape`, `landscape`. A show's is `fanart`, `backdrop`, then `landscape` in its folder. The extensions (`jpg`, `jpeg`, `png`, `webp`) and the 10 MiB limit are the poster's. It must be wider than it is tall, and its content must match its extension.

A `fanart` or `backdrop` is always preferred. **Name a wide picture that carries the title's name `landscape`**, so apps don't print the name over it. Apps are told from the name alone; the picture is never looked at. A `landscape` is used only when there is no `fanart` or `backdrop`.

- In Radarr: Settings → Metadata → Kodi (XBMC) / Emby → turn on **Movie Images** (it writes `fanart.jpg` in each film's folder).
- In Sonarr: the same page → turn on **Series Images** (it writes `fanart.jpg` in the show's folder).

A changed or new wide picture is seen at the next scan. The scan reads the start of each new or changed picture (at most 256 KiB, usually 64 KiB) for its width and height; a picture already recorded is not read again. A picture that can't be read holds up nothing else. The scan report says:

- `Picture … is not used: it is larger than 10 MiB.`
- `Picture … is not used: … comes first.` (not for a `landscape` left for a `fanart` or `backdrop`)
- `Picture … is not used: its width and height could not be read (…). It is tried again at the next scan.`
- `Picture … is not used: it is not wider than it is tall.`
- `Picture … could not be read in location …: …. The title keeps its wide picture until the next scan.` (a store fault never moves a title to a lower name)
- `Picture … changed while it was read. It is read at the next scan.`

A rejected file is reported at every scan until it is fixed, renamed or removed. The first scan after an upgrade makes one small read of each wide picture (about 64 KiB each). A title with no wide picture of its own is given TMDB's when [TMDB is on](#tmdb-facts-pictures-and-episode-stills).

## TMDB facts, pictures and episode stills

Metadata enrichment is off by default. Set `JELLYSCALE_TMDB_API_KEY` in the worker's environment — not in the configuration file, where a `metadata.tmdbKey` line is refused without showing its value. With a key, the worker asks TMDB (in `metadata.language`, defaulting to `en-US`) for optional film, show and episode facts (description, genres, director for films and episodes, creator for shows, cast, rating, studio) and caches them in Postgres; an episode's still, and the poster and wide picture of a film or show ([below](#posters-and-wide-pictures-from-tmdb)), are cached in the made location under `metadata/stills/`, `metadata/posters/` and `metadata/backdrops/` and served from a versioned link whose version is its content digest, so it changes with the bytes and survives an mtime-only copy or restore. The worker needs outbound HTTPS to `api.themoviedb.org` and `image.tmdb.org`. A TMDB v3 API key or a v4 Read Access Token works; use a v4 Read Access Token where available, since it travels only in the API's `Authorization` header and never in a URL or to the image CDN. The key never appears in the configuration file, database rows, logs, metrics or the published contract. Local files, posters and wide pictures are never changed or replaced, and no viewer path calls TMDB: lists, titles, Play and picture and still delivery read only the cache. When TMDB matches a film or show automatically (not chosen by hand) and returns a title in the configured metadata language, the displayed title, sorting, letter group, and search use that title while `local_name` and `local_year` preserve the file-derived name and year so renames, no-matches, and manual resets restore the local name cleanly. A missing or refused key, a timeout, outage or bad answer leaves cached facts, pictures and stills usable.

Without an identifier, matching sends only the title's name, year (the film search uses TMDB's `primary_release_year`), and metadata language, and for an episode its show's name and year plus the season and episode numbers; a blank film name makes no request. Search matching accepts a unique exact (or punctuation-normalized) match against either the localized title/name or the `original_title`/`original_name` with the matching year, so an original-language filename still matches its preferred-language TMDB record. When no exact or original-title match is found and the search returns a single candidate with the matching year, the worker checks that candidate's TMDB alternative titles and translations so third-language filenames match without loosening wrong-year or ambiguity refusals. When a film's file or folder name, or a show's folder name, carries a TMDB identifier (`{tmdb-1234}` or `[tmdbid-1234]`) or an IMDb identifier (`{imdb-tt0000001}` or `[imdbid-tt0000001]`), the worker looks up that exact provider record directly (by TMDB ID, or via TMDB's `/find` for IMDb IDs) instead of searching by name and year. For a show, the folder's identifier decides both the show's details and pictures and its episodes' details and stills. It sends no file paths, viewer identities or history. A match stays cached for 7 days, but a rename, changed year, show rename/year, episode season/number, changed `metadata.language`, or adding, changing or removing a TMDB or IMDb identifier changes the recorded local query fingerprint and refreshes promptly while keeping the same title and watch history. Previously unmatched rows (`provider_id` empty) carry a matching-rule fingerprint so upgrading re-checks them once without looping on genuinely unmatched files. When a changed lookup returns no match (or an unknown provider identifier), the old facts, still and pictures are cleared, any provider-localized title returns to its local name, and the retired objects are deleted, while a provider error or outage keeps them. If you remove a wrong identifier and scan, the title returns to automatic name-and-year matching and the old record no longer sticks. A title that matches nothing is checked again at the next refresh.

If TMDB does not know a named identifier, the title stays playable, the worker logs the reason, and `jellyscale scan report` lists the title and failing identifier until it is fixed or removed. If one title carries both a TMDB identifier and an IMDb identifier that resolve to different provider records (or one resolves and the other is unknown), neither is picked silently: the title keeps its current match, continues refreshing its facts and pictures (and enriching newly added episodes of a show), the worker logs the reason, and `jellyscale scan report` names the title and identifiers until one is corrected or removed. Changing or removing the identifier clears the notice at the next scan. When a film or show switches to a different provider record whose picture is unavailable, the previous record's picture is dropped rather than kept. Changing both a film's name and its identifier in one scan is treated as a different film. A title that matches nothing is checked again at the next refresh. Already-enriched titles pick up `originalLanguage` on their next scheduled refresh (up to 7 days for films, and up to about 14 days for episodes that inherit it from their show's refresh). Already-enriched shows pick up `creator` at their next refresh (up to about 14 days, since a show refreshes alongside its episodes).

An administrator (operator account) can also choose a TMDB match by hand for a film or show through the client contract. Applying a chosen match updates its listed name, year, sorting, search, stored details, and displayed poster and wide picture immediately — using the chosen record's cached pictures instead of local sidecar files and omitting any kind the chosen record lacks, while never modifying or deleting files on disk — without changing its title ID, files, watch history, progress, collections, track picks, or versions; changed pictures receive new content-digest addresses. The chosen match survives scans, scheduled refreshes, and restarts, and automatic matching never replaces it. It outranks any explicit TMDB or IMDb identifier in a file or folder name, and the match answer reports the file or folder identifier — both before and after a hand pick — together with the title and year it points to (omitting them if the lookup is unavailable) and whether it clashes with a hand-picked match. Correcting a show also updates its episodes matched by their existing season and episode numbers; no episode keeps the previous show's details, and any episode the chosen show lacks stays listed and playable. Provider failures leave existing details and playback untouched, and stale choices made from an earlier match state are refused without change. Returning a title to automatic matching takes effect immediately without a scan or waiting for the scheduled refresh: the file's listed name, year, and local sidecar picture preference return, and an explicit file or folder identifier (if present), else an [NFO's](#nfo-files), or the name search decides again.

One worker replica at a time holds a Postgres session advisory lock and enriches titles; standby replicas keep serving their other roles, wait on their poll interval, and take over automatically if the leader stops. The outbound request slot, provider-wide cooldown and failure backoff are stored in Postgres, so across replicas refreshes and retries share a budget of at most 4 requests per second and one `429 Retry-After` (1 second to 24 hours) or `401`/`403` pauses the provider for every replica. Each request has a 10-second timeout. Provider-wide faults (`401`/`403`, `429`, `5xx`, timeout or unreachable) back off a title after a minute, doubling up to once a day, and pause the provider; an item's bad-response or made-store failure backs off only that item, while a no-match is checked again at the next refresh. A missing, corrupt or unsupported episode still or title picture, including a `404` from the image CDN, counts as unavailable: the title keeps its valid text facts and the picture it had, and no provider cooldown is recorded. Provider answers are bounded before being cached: up to 32 genres, 10 cast members, 10 directors and 10 creators with 200-byte names and studio, and a 2,000-byte description; malformed JSON, JSON `null`/non-objects and forged images are refused as bad answers without replacing the cache.

Cached stills are garbage-collected by the worker's made-location asset sweep: objects under `metadata/stills/` that no `title_enrichment` row references, and stills of titles hidden past the 30-day removal window, are removed; a still still referenced by a live title enrichment row is kept, and files outside that prefix are left alone. Replacing a still deletes the old object after commit and logs a failed deletion.

The worker reports one state in `jellyscale_metadata_enrichment_state{state}` and in its log: `disabled` without a key (no calls are made), `enabled` while enrichment works, or `unavailable` when the provider is unreachable or refused.

### Posters and wide pictures from TMDB

On automatic matches, a film or show with no poster, or no wide picture, of its own is given TMDB's poster or backdrop in the same field, through the same kind of link, so apps need nothing new. A picture beside your films always wins on automatic matches and is never replaced on disk: add, change or remove one and the next scan applies it, and removing it hands the field to TMDB's picture at that scan. On a hand-picked match, TMDB's poster and backdrop override local sidecar pictures (and any kind the chosen record lacks is omitted rather than falling back to the local file) until the title is returned to automatic matching, which restores local sidecar preference. A backdrop is reported as a background (`lettering` is `false`), so apps may print the title's name over it. Library pictures, season posters, logos and providers other than TMDB are not used.

The worker keeps TMDB's poster (500 pixels wide) and backdrop (1,280 pixels wide, and wider than tall) of every film and show it matches, also one with pictures of its own, so removing a picture of your own leaves no gap and needs no call to TMDB; each download is at most 10 MiB. They are kept only in the made location, under `metadata/posters/<title id>/` and `metadata/backdrops/<title id>/`, never beside your films. A title gets its pictures at its next refresh, so within 7 days of setting the key or upgrading. They are fetched again at the first refresh after 30 days, or sooner when TMDB names another. A title for which TMDB names no picture loses the one it had. A picture that TMDB names but that cannot be fetched, or is not a usable image, is left out with a warning in the log, and the one cached before stays. Pictures are cached before a title's facts are recorded, so a made location that refuses them backs the title off, like a still, and its facts are refreshed once it takes them.

TMDB's terms allow a cache of six months at most. A picture that has not been fetched again within 150 days is no longer served. The made-location asset sweep, which runs every ten minutes, removes its object after the 151st day, and also one that no `title_provider_pictures` row names and one of a title hidden past the 30-day removal window; a file in those folders that is not under a title's id is left alone. None of this needs a key or TMDB: taking the key away, or an outage, cannot keep a picture past the limit, and the title shows no picture from TMDB until the worker fetches one again.

The 150 days bind what the made location keeps and what the server answers, not a copy that a browser, proxy or CDN already holds. Every picture is sent with `Cache-Control: public, max-age=31536000, immutable`, since its link changes when the picture does, so a cache that fetched one of TMDB's pictures may serve its link for up to a year, long after the sweep has removed the object and the link answers `picture-not-found`. Nothing recalls those copies.

## Moving, renaming and replacing files

A file moved or renamed, between disk and object storage too, keeps its history when its content is unchanged. So does one copied first and removed later. A new location must be declared before the scan.

A re-encoded or replaced file is recognised only by its identifier, or its name **with a year** when it replaces the file at the same path or when only one non-hidden title has that name and year and every file of it is confirmed gone (not in an unreachable or unreadable location). When a held or awaited file is later confirmed gone with `--gone`, a lone replacement first listed after the title lost its last present file continues the original title and watch history — unless another namesake was listed before the loss began (ignoring only ones already hidden before the loss began), whether that namesake is now listed, waiting, or hidden. Adding a new copy first and deleting the old one in a later scan in a flat or shared folder, or keeping different encodes of a film in separate locations without identifiers, lists them as separate films unless they share an identifier, are kept in the film's own folder in the same location, or replace each other in one scan (across separate locations, use a shared identifier). A mostly blank file has no content identity, so copies of it in different places are not matched by content. Two nearly identical copies of one film may be taken for one file. When the server isn't sure, it lists the file as a new title and says so in the report.

## What you can't undo

**Joins are for good.** Two listed films with the same name, year and label that come to have the same identifier, or are kept together in the film's own folder, become one. Two shows with the same name and year become one (two undated shows of one name also become one when no third exists). Renaming back does not separate them. An identifier never merges two films or two shows of different names or years: both titles stay listed and the scan report explains why. Check the report: it names each join. Removing the cut or part word from a name joins that file into the film only when they share an identifier or are kept together in the film's own folder.

**Half-done moves, renames, and name swaps:** A scheduled scan waits **60 minutes** (the grace limit) after first seeing a pending rename, split, join, identifier adoption, or conflicting-identifier replacement on a title before applying it, while newly added films elsewhere still appear immediately. Within that 60-minute limit, a move, rename, or name swap left partway leaves joins, listings, and watch history unchanged on scheduled scans. **Worker-start, Play-check, and manual `scan request` scans do not wait for the 60-minute grace window:** when swapping or chaining the names of two films or shows, finish before you ask for a scan, and do not restart a worker meanwhile. **For moves or reorganizations that may sit half-done longer than 60 minutes, set `scan.interval = off` and restart workers before you start** (this stops only scheduled scans, not worker starts or Play-triggered checks — and additions on watched locations still arrive unless you also set `location.<name>.watch = off`), finish the move without restarting workers or running a manual scan, run `jellyscale scan request --config <file>` once everything is in place, and re-enable scheduled scans afterward. Joins cannot be undone.

If two versions already combined under one film (different files, such as from before an upgrade) are given different identifiers in one scan, the scan separates them: the older version keeps the film's identity and history, the other becomes its own title, and the report names the split. If they have identical bytes or a file of the film may still be there, they are not separated and every report says why: give the copies the same identifier, or replace one with a different file so they can be listed separately.

A film or show that could be joined with two that name different identifiers is joined with neither, and every report says so until you give its files the right identifier.

**Episodes are never joined.** If two files come to have the same season and episode numbers, both stay listed, each with its own history, and every report names them until one has its own number.

## Missing files

A missing film leaves every list at the scan that finds it gone, and comes back with its history if it returns. A file in a [recycle bin or system folder](#recycle-bins-and-system-folders) is never held, and none of what follows about holding applies to it.

Play looks at the file it is about to use, so a file deleted since the last scan is passed over for another version of the title, and recorded for a scan to settle. A playback that finds its file gone records it too. Only a plain "no such file" in a location that still lists something counts; storage that is slow or does not answer changes nothing, and Play waits for it a second at most.

A location that doesn't answer changes nothing. It, and one that lists nothing, as a disk that isn't mounted does, gets no new 1080p copies, subtitle extractions or chapter pictures until its files are there again; pictures already made stay. One of those that could not read its film, because the file moved, was removed or changed, or storage was out of reach, costs that film none of its attempts. A missing file is worked on again once a scan or check has seen it; one its storage didn't give is left alone for a minute, longer each time it fails, up to a day.

One that answers but lost more than half of its films, found nowhere else, hides none of them: they are **held**, listed but not playable. Loss spread across unrequested scans (scheduled, start, check, or missing) since the last requested scan still counts toward that limit: once cumulative losses pass half of a location, the remaining missing files are held rather than hidden, and the scan report states how many were already hidden since the last requested scan. Because that count resets only on a requested scan, steady routine deletions accumulate until they trip the hold — run `jellyscale scan request --config <file>` (with `--gone <location>` if a hold has already started) to reset the baseline. A mostly blank file is held too. A title you can't play still keeps your place in it: while a file is unchecked, Play answers `not-ready` (409, retry); when no file of the title is there, it answers `film-gone` (410, reload); and a media link that can't be checked answers `unavailable` (503, retry). These answers say only that the film cannot play just now. While the source stays away the film stays unplayable, and nothing here promises it will come back. Your place is kept through the scan that held the file and through a refused Play, and is there again if the title becomes playable.

The report groups waiting files by what would end their wait. Files in a location that didn't answer wait for it to answer again, or for you to take it out of the configuration. Files in a folder that couldn't be read, or that couldn't be read themselves, wait for you to fix access. Files behind a skipped link wait for the files to be there without the link, or for you to take the location out of the configuration. Confirming files gone ends none of these waits.

For missing files that a scan looked for and didn't find, the report offers:

```
jellyscale scan request --config <file> --gone <location>
```

First fix anything the report says **could not be read**. A folder or file that couldn't be read in the same location may hold a missing file. An unread video in another location may be a missing file of the same size that moved. Until those are fixed, confirming files gone could hide the wrong title, and a film could then be joined with another for good.

A location you take out of the configuration is not held: its films are hidden unless a declared location has them. Copy them first.

**Nothing is renamed or joined while files may only be away.** That is so while a location doesn't answer, answers empty, or has lost more than half of its files, even when their copies are elsewhere: it may be a disk that isn't mounted. It is also so for a film with a held file, or one that couldn't be read. Each film keeps its old name and plays through its copy, and the report says what is waited for. The change goes through when the files are there again, when you take the location out of the configuration, or, for missing files the report offers it for, when you confirm with `--gone` after fixing anything it names. So if you move and rename most of a location's films elsewhere, run `--gone` once you are done and have fixed anything the report names.

For an unmounted volume to be noticed, point a disk location at a folder inside the volume, not at the mount point.
