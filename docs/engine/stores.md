# Stores: local disk and S3

Facts about `internal/store`, what reads cost, and how made things are cleaned up. See [README.md](README.md) for how to read this.

## One interface

- **Local disk and S3 behave the same at the store interface.** A conformance suite runs against local disk, SeaweedFS and Garage. Object storage is proven on SeaweedFS and Garage only: AWS S3 itself was not tested. On AWS, under a policy limited to a prefix, a HEAD of a missing key may answer 403 (`refused`) and not not-found.
- **The one difference:** on disk, writing or deleting a folder's key is refused as a bad key. Object storage is not asked whether a key is a folder.
- **A location is known by its name.** A film file's row holds the name of its location (`media_sources.location`); the made location's name is configuration (`library.Sources.Made`), one for every title. Whoever runs a worker says which store a name is. The engine's tests name theirs by URI (`librarytest/storetest`).
- **Workers prove they agree by fingerprint** (`transcode.WorkerNode`): `transcode_nodes.store` is the SHA-256 of the made location's target and `locations` that of the films locations, so no target or secret is stored. A worker whose made location differs from a running worker's is refused at start; differing films locations only make scans wait. A `stream` replica records its made location's fingerprint too, and a conversion is refused while the fingerprints differ (`TranscodeStoreMismatch`). A worker counts as running for 20 s after its last report.
- **Credentials come from the environment**, one pair for each object-storage location (`JELLYSCALE_LOCATION_<NAME>_ACCESS_KEY_ID` and `_SECRET_ACCESS_KEY`). A location's client holds only its own pair, reads no other credential source and follows no redirect. An endpoint with anything but a scheme, a host and a port is refused at startup.
- **A key can't leave its location.** A key that is not `fs.ValidPath`, or holds a NUL, is refused before any request. On disk no link below the root is followed: the walk refuses links, and `os.Root` keeps even a link swapped in during the walk inside the root.
- **A root that is gone is `unreachable`**, never not-found and never an empty listing, so an unmounted volume is never read as an empty collection. A mount point that is there and empty lists as empty: whatever reads a collection must not take that for its films being gone (the earlier scanner refused to). **The server never makes a location's folder:** a `Put` into one that does not exist is `unreachable`. An operator points a disk location at a folder inside the volume, not at the mount point, so an unmounted volume is seen as missing.
- **`ReadRange` reads a closed range**, so no read is dropped half way. It has the faults, retries and version rule of `Open`, and an answer with fewer bytes is `interrupted` (an S3 416 too).
- **`Stat` gives the size and the version** (`ETag`; on disk, size and modification time) without reading the file or listing its folder. On object storage a missing key costs a HEAD and a one-key list under the key, which tells a missing bucket from a missing key.
- **A listing says what it skipped**: links, names that are not valid keys, folder markers and folders it could not read. A sweep removes only what it listed, and while a folder is unreadable the asset sweep removes no font, since a manifest it did not list may name it.
- **Faults are sentinels** wrapped with the location's name. No key, endpoint, path or library error text leaves the store. Each fault and each kind of skipped entry is logged at most once a minute per location; what is held back is counted in the next line after that minute.
- **Every request is bounded.** The store retries, the SDK does not. On disk each call runs on its own goroutine in one of 512 slots per location: a call that never returns keeps its slot and its thread.
- **A request that may pass is sent again** after 200 ms and then 800 ms, within its bound, and each retry is counted. On disk only a `Stat` or an `Open` (so a `ReadRange` too) is, when it failed or found its root unreachable; a timeout is never sent again.
- **Every media tool reads its film through the loopback input** the store serves (`store.InputWithFailure`), on disk too: no tool is given a path or a presigned link, so no credential reaches its arguments. The input is for one key, size and version, so a row whose size or version is not the file's fails as the store's `changed`. A tool's failure is the store's when the input's reader gave up on a read during the run, and the file's otherwise. What the extra hop costs a read from disk was not measured.
- **On disk too, a film replaced, or only re-stamped, under a running read ends it** at the read's next request, as `changed`. What a viewer sees then is for Playback's design to say.
- **MP4 chapter text has its own pinned range reads.** A worker plans at most 2,000 entries before reading one, joins ranges across gaps of at most 4 KiB, caps them at 16 MiB, and runs at most eight at once. Every range carries the copy's version token; a first read failure cancels and waits for the others.

## What S3 does

- **A read is one open-ended request tied to the caller**, so cancelling the caller ends the transfer.
- **A `Put` body that can seek is read as it is sent**, never held in memory: those reads are what shows the store, and the worker's lease keeper, that an upload is progressing. A worker's segment can only read and seek. Only a body that can't seek is held in memory. The attempts of a retried `Put` take turns reading one body, and nothing reads it once the `Put` has returned.
- **Listings ask for encoded keys** (`encoding-type=url`), since XML can't carry some characters a key may hold: without it one such name fails the whole listing.
- **SeaweedFS can end a response early with a clean end**, with no error, when a neighbouring read of the same object is dropped while it is being read: 67 of 200 bodies were cut, at multiples of 256 KiB. ffmpeg drops a request every time it seeks. Garage never did in the same test.
- **SeaweedFS can answer a resumed ranged read with an empty success** and no range header.
- **So the reader resumes at its offset** when a body ends before its stated length, when a ranged answer carries no range, and when a known-size object ends short; it gives up after three reopens without progress, as `interrupted`. Every reopen asks for the version of the first answer, so one read never joins two versions of a file. A segment read through it that is empty or still cut is treated as not there yet.
- **A connection reset while a job is paused** is resumed the same way.
- **Presigned links reject HEAD** (both stores answered 403), so a server that hands out such links must answer HEAD itself.
- **ffmpeg and mpv forward an `Authorization` header across redirects.**
- **Serving a file needs its content type set**, or the server reads the object to guess one. Play's answer gives it from the stored container, which the reading decides from the file and never its name: WebM by its DocType and tracks, QuickTime by its ftyp brand.

## A film that changed

- **Every engine read of a film is pinned to the version its copy was checked at,** a burn-in's reads of cue points included. One that finds the file changed (a transcode, a subtitle or font extraction, a chapter picture, a reading) has the copy checked again through `collection.Uncheck`, with the version it asked for; a failure of a read pinned to an earlier version than the one the copy is now checked at changes nothing.
- **A prepared copy, a subtitle extraction or a chapter picture job that could not read its film counts no attempt,** and is never failed for good. A file not found where the location lists something is recorded as gone, as Play records it, and a changed one is checked again; either is worked on once a check or scan has seen it. A file its store failed to give, or not found where nothing is listed, keeps what is known of it, and `collection.HoldCopy` keeps these jobs off it for a minute, longer each time, up to a day. None is queued for a location that does not answer or lists nothing. A copy the made store did not take counts no attempt either, and no prepared copy is tried for a minute after it. A chapter picture job that the made store failed counts none either, and leaves its film alone as a failed read does. Damage in the film itself, and any other failure, counts as before.
- **A film that is playing is confirmed with `collection.Reader.Confirm`:** the content identity and the description's fingerprint against the reading it plays. Playback does not call it yet, so a job still ends when the version changes.
- **Files beside a film are pinned too,** to the version they were listed at, and one found changed is checked through `collection.UncheckBeside`.

## What reads and writes cost

Measured on single-node stores in Docker, so relative only (`spikes/objstore`, `spikes/s3cost`):

| | SeaweedFS | Garage |
|---|---|---|
| 2 MB write, 16 writers, p50 / p95 | 21 / 30 ms | 31 / 45 ms |
| 2 MB write, 64 writers, p50 / p95 | 96 / 161 ms | 135 / 169 ms |
| List 2,000 objects with size and tag | 32 ms | 28 ms |

200 streams need about 50 segment writes a second.

| File | Probe | Seek |
|---|---|---|
| MP4, index at the front | 1 request, 2.7 MB | 2 requests, 22 MB |
| MP4, index at the end | 3 requests, 5.7 MB | 4 requests, 24 MB |
| Matroska with an index | 1 request, 2.7 MB | 4 requests, 21 MB |
| Matroska without an index | 1 request, 2.7 MB | 3 requests, **325 MB** |

So a keyframe index matters most on object storage ([copy.md](copy.md)).

A seek of five 4 s segments of a 20.65 Mbps 1080p H.264 film, one stream, warm, from the engine's command
to its first whole segment (measured 2026-12-06; local disk, SeaweedFS and Garage within 0.05 s):

| | requests | MB read from the store | seconds to the first segment |
|---|---|---|---|
| copy | 9 | 150–154 | 1.33–1.37 |
| conversion restart | 21 | 195–212 | 1.09–1.74 |

Four streams at once keep a copy at 1.35–1.88 s and take a conversion to 2.95–4.66 s, which is four
1080p encodes on one loaded 16-CPU machine, not the store. With 50 ms before every request a copy takes
1.79–1.85 s and a conversion 2.27–2.96 s: the wait follows the request count, not the bytes. An object
store sends 188–208 MB per copy seek. Thirteen of a conversion restart's requests and 22–24 % of its
reads are its probes; 9 requests and 26–33 MB of them are facts about the film that never change.

One shared 4K HDR HEVC re-encode (60 s synthetic source, 38.57 Mbps, 275.87 MiB, 17.36 GB/h), two
2.72-core workers paced at 0.85× real time (3 jobs: 1 main + 2 helpers across both workers), two
viewers watching all 15 segments (measured 2026-12-08 via `jellyscale_store_requests_total`,
`jellyscale_store_bytes_total`, and `jellyscale_transcode_check_opens_total`):

| Backend | Source `get` (req / MiB / ratio / GB/h) | Made `put` (req / MiB / GB/h) | Made `get` (ok + not_found / MiB / GB/h) | Check opens (ok + not_found / bytes read) |
|---|---|---|---|---|
| Local disk | 20 / 723.93 / 2.63× / 45.55 | 18 / 89.17 / 5.61 | 62 + 183 / 178.33 / 11.22 | 28 + 169 / 0 |
| SeaweedFS | 20 / 725.52 / 2.63× / 45.65 | 18 / 89.10 / 5.61 | 60 + 183 / 178.20 / 11.21 | 26 + 169 / 0 |
| Garage | 20 / 699.12 / 2.54× / 43.99 | 18 / 89.22 / 5.61 | 64 + 183 / 178.44 / 11.23 | 30 + 169 / 0 |

Check opens use `Stat` (`HEAD` on object storage, zero body bytes transferred). Source reads are 2.54×–2.63× the film's size (44.0–45.7 GB/h at 38.6 Mbps)
because every restart/helper job opens the interleaved MP4 source twice (video and audio inputs for
exact audio join alignment) plus probes and read-ahead past the 16 s chunk boundary. Not measured: a
full two-hour film end to end (the GB/h rates scale linearly from the 60 s run).

## Cleaning up

- **One worker lists the stores per sweep period (a minute)**, however many workers run, chosen in Postgres.
- **Segments nobody asked for in the retention time (24 h) are removed.** So, on the next sweep, are stored segments that nothing names: no viewer's row, no job's row (which stays a day after its job ended) and no kept rendition. With a budget set and the store over it, whole specs go, least recently asked for first, and only as many as bring it under.
- **The 1080p copy of a 4K file is kept while the file is**: the video and sound renditions of a version over 2560×1440, in a location whose `prepare` names `1080p`. Finished, it is removed for no age, idleness, unreachable share or lack of room, only once its file changed, a finished scan no longer finds it (a held or awaited file keeps it), or its location no longer asks for `1080p`. Workers read the same configuration: one whose location does not ask releases the copies. Under `made.budget` these copies take at most nine tenths, so that what viewers watch and what is converted for them keeps a tenth; everything else nobody watches goes first, chapter pictures last of it ([picture.md](picture.md)), unfinished copies after that, and a removed unfinished copy gets no tombstone, so it is made again. A copy that does not fit is not made, and no finished one is removed for it.
- **Any other prepared rendition is kept 30 days from when it was made or a Play last selected it** ([picture.md](picture.md)), whether a viewer asked for it or not, and the 24 h age sweep never removes it before then. Under `made.budget` (required whenever a films location sets `prepare`), these renditions go first, except one selected in the last 10 minutes. Removing a rendition for 30-day expiry or budget eviction records an `evicted_at` tombstone instead of deleting the row so the preparer does not re-encode an unwatched film; genuine Play demand clears the tombstone, and a rendition of a file's earlier version (`kept_at = '-infinity'`) is deleted on the next sweep. The preparer queues nothing when `made.budget` is unset, and passes over a rendition that the budget would not hold beside what the store holds, at the rendition's bitrate ceiling.
- **A spec being watched is never removed for the budget:** one with a queued or running job, or asked for in the last 10 minutes. If the watched specs alone are over the budget, the store stays over and the log says so, with how much of it is a watched spec's earlier generations, which go once nobody watches it.
- **A spec's segments are kept under a generation, part of their keys** (`segments/<hash>/<generation>/<n>.mp4`; generation 0 keeps the keys segments had before generations, `segments/<hash>/<n>.mp4`). A removal, in one short transaction under the spec's lock, checks the spec is still unwatched, moves it to its next generation, records the one it left (`sweep_evictions`) and makes the spec's finished jobs cover nothing. It then deletes the old generation with no lock held, however long the store takes. A viewer's request takes the spec's lock shared, in a short transaction of its own, and reads the generation it is given; a job writes only into the generation the spec had when the job was made. So nothing sent or made after the move is in what is deleted: a viewer who asks for a spec being removed is served at once by a job the request starts, and a delete held past 5 s takes nothing of it. A sweeper killed or held partway leaves old pieces nobody reads, which a later sweep deletes once the spec is unwatched, as it does a piece a frozen worker stored late into a generation its job no longer had. A helper takes the spec's generation when it is queued, not that of the job it helps. No release from before generations starts against a database that has them: migration 26 raises the minimum revision.
- **Job rows go a day after their job ended.**
- **A listing that fails removes nothing.** A spec whose folder could not be read is not an empty one: nothing of it is removed or forgotten, and while the `segments` folder itself can't be read the segment sweep does nothing. In the made location, a listing on disk also removes the temporary file of a `Put` that never ended, an hour after its last write.
- **Made assets** (subtitle text, stored tracks, fonts, chapter pictures) are removed when no current revision of a file names them, and the copies and sizes of a title's pictures (`artwork/`) when no listed or lately hidden title has the picture. Kept: everything of a checked copy's current version, everything of an unchecked copy whatever its version, anything a queued or running job is writing, and a font that any manifest which stays still names. A font is reached only through a manifest, so fonts are judged last, by every manifest left, one spared at its delete included; a copy that waits keeps its own manifests and so their fonts, and holds back no other font. While a fonts job runs, or a folder or a manifest can't be read, no font is removed. (A poster kept beside a film stays where it is, and the title records its place and version; the made location holds a copy.) Only objects of known shapes are touched, but the whole store is listed, so assets need a location of their own, not the media's.

## Wakeups through Postgres

Measured in `spikes/notify`, 8 listeners:

| Target rate | No wakeup | Wakeup inside the data transaction | Wakeup in its own transaction |
|---|---|---|---|
| 500/s | 8 ms | **344 ms, 189/s reached** | 9 ms |
| 5000/s | 8 ms, 1538/s | **348 ms, 185/s** | 10 ms, 1767/s |

A wakeup sent inside a data transaction capped commits at about 189 a second. Sent after the commit, in its own transaction that doesn't wait for the disk, it costs nothing measurable. A lost wakeup is safe because every consumer also polls.
