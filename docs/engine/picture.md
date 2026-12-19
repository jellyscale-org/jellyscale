# Re-encoding, tone mapping and chapter pictures

Facts about the re-encode path in `internal/transcode` and the chapter code in `internal/library`. See [README.md](README.md) for how to read this.

## What a re-encode makes today

- **H.264 High, SDR, progressive, at most 1920×1080, in software** (x264 `veryfast`, CRF 23, with a ceiling at the device's bitrate). A 4K or HDR film that must be re-encoded comes out 1080p SDR. This is the engine's largest gap against the product.
- **The size keeps the film's shape.** The output is the largest of the engine's boxes (1920×1080, 1280×720, 960×540, 640×360, 426×240) inside the smaller of that and the device's H.264 box, with the film's displayed shape (width × sample aspect ratio by height) fitted inside it and never enlarged. Sides are even and pixels square (`setsar=1`), so an anamorphic film is not stretched.
- **Its H.264 level is the lowest that takes the output's size, frame rate and bitrate** (ITU-T H.264, Table A-1). The encode signals it and the master playlist's `CODECS` names it, so 1080p30 is level 4.0 and 1080p60 is 4.2. An interlaced picture is judged, and levelled, by its frame rate, halving a rate the reading gives in fields. This raised the output version to 10.
- **The 1080 cap exists because** software x264 at 4K needs more CPU than a worker usually has, and the player stalls. Size is in the spec, so segments of different sizes never mix.
- **The bitrate ceiling is 6 × width × height bits per second**, whatever the device asks: 12.4 Mbps at 1920×1080. It ignores frame rate. Stored, that is at most about 5.7 GB per hour at 1080p 16:9, and 0.45 GB per hour for each megabit of a lower cap.
- **Interlaced video is deinterlaced**, one frame out per frame in.
- **A worker that falls behind makes the player stall.** There is no lighter step to fall back to yet.

## Picture quality of the preset

Measured in `spikes/picture-quality` (one workstation, relative numbers):

- x264 `faster` gains about 2.5 VMAF on average and 3.5 to 5 on the worst frames over `veryfast`, for 1.2 to 1.6 times the CPU and about 45% longer to the first segment. `medium` adds about 0.5 more for 2.2 times the CPU.
- **Two presets cannot share a stream.** Segments of two presets under one init segment failed to decode in Chromium. A preset would have to be part of the spec.

## Prepared renditions

A films location the operator sets to prepare (`location.<name>.prepare = 1080p`) has each 4K or HDR version made ahead of any viewer as a 1080p SDR rendition for its default sound and for each other in-file audio track, which a Play that would re-encode the picture plays from its stored segments instead (`internal/transcode/prepared.go`).

- **Candidates:** a version over 1080 lines or in HDR, whose picture length the reading measured from its packets, and not Dolby Vision without a base layer. Each eligible copy has one candidate rendition for its default sound and one for every other in-file audio track. A 1080p SDR version, and any location not set, are never prepared. The file is never written.
- **It is an ordinary spec** with `Prepared` set: the re-encode a device of 1920×1080 or more asks for, with the selected track's sound as stereo AAC: the default track's, or the in-file track an explicit pick names, copied when it is already that and converted otherwise. The track index is part of the hash, so each track's segments are its own, and never mix with a live re-encode's; the file's version (ETag) is too, so a changed file's rendition is another spec. An explicit pick of a track the file does not hold has no rendition.
- **Made with x264 `faster` at CRF 20** where a live re-encode is `veryfast` at CRF 23, under the same bitrate ceiling. Priced at 1.25 times a live re-encode's cost.
- **Play selects a whole rendition in the spec's current generation whenever the picture, source and subtitle match, any data cap holds the rendition (its picture's ceiling at its own size, not the cap's box, and its stereo AAC, with a quarter's headroom, fit under the cap, and the film's own picture is not what [the cap sends](copy.md#a-copy-under-a-data-cap)), the rendition is for the selected in-file audio track (the explicit pick when sent, otherwise the default), and the device plays stereo AAC over HLS.** Devices that also declare AC-3 or E-AC-3 over HLS (such as Safari and Android TV) still select the prepared stereo-AAC rendition rather than falling back to a live re-encode, and `how.sound` truthfully reports stereo AAC from the selected track. Anything else (a data cap that does not hold it, a burned-in subtitle, a smaller device box, a smaller rendition the viewer chose, or a picked track without an eligible rendition) plays as before: an explicit pick never selects another track's rendition, and when the prepared path cannot honour it, selection fails closed and the live path delivers it or refuses truthfully. A selected rendition asks for no job and no admission, and its stream is not checked for falling behind while the rendition stays whole; once the sweep removes it, what the viewer plays is made again and checked like any re-encode. Selecting it starts its keep again; asking for one that was expired or budget-evicted clears its tombstone so the preparer makes it again on an idle pass.
- **The preparer requires `made.budget` and queues one rendition at a time**, on the pass of the one worker whose turn the `prepare` sweep is (a sweep period, a minute), and only when some worker has nothing else running or queued ([workers.md](workers.md)); idle workers may each be making one. Prepare jobs pause ffmpeg at the lead bound (60 s, inside the 90 s scratch price) when the made store lags behind ffmpeg. When the first due rendition's bitrate ceiling exceeds the remaining budget, the worker logs a warning with `due_waiting_behind` and waits rather than failing or dropping films behind it. A rendition that failed three times is not tried again until its file changes; a cancelled or stalled one is. A rendition removed by 30-day expiry or budget eviction keeps an `evicted_at` tombstone so unwatched films are not re-encoded on the next pass; a changed file gets a new hash and its old row is removed.
- **Disabling a location stops new preparation.** Renditions already made stay selectable until their keep runs out ([stores.md](stores.md)).
- **A missing rendition is made during Play, not copied.** When the copy's location prepares and no whole current rendition exists for the selected track, Play asks Making for that track's prepared spec itself as an ordinary viewer job (not a helper), streams its segments while they are made, and promotes the completed whole rendition with a fresh 30-day keep. The promoted row is the same row the preparer would have made, so selection, expiry and budget eviction are unchanged; the shared made budget is enforced by the sweep and the background preparer, not at Play. Play starts or refreshes an unready row in the same admission transaction when it begins, so partial work is not aged out; a viewer who resumes mid-film or stops early leaves it partial, which the next idle prepare pass finishes. Only successfully completed jobs in the current generation can complete the contiguous run, and promotion happens after completion is recorded. A failed on-demand attempt counts toward the three-attempt limit; cancelled or stalled work does not. The same spec hash and generation mean viewers share a job and its segments. Under a data cap Play makes the rendition only where it holds the cap and is the picture the Play asks for: the one the viewer chose, or the one the cap's box gives. Where the cap's box is smaller, a Play that chose none sends the rendition once it is whole and, until then, re-encodes live to the box.
- **A worker that cannot hold the prepared spec streams the ordinary conversion (the live path still carries the explicit pick).** Only a final refusal that no machine or pair can hold it (a slow worker) downgrades Play to the live 1080p re-encode; busy, joining or spec-local refusals are told truthfully with the published reason, and an ordinary conversion's segments are never promoted. Preparation is left to the background idle sweep, so the next Play gets prepared quality once it completes. No contract field or viewer-facing reason changes.

## Tone mapping

An HDR picture that is re-encoded is mapped to SDR, so it doesn't look washed out.

- **Decided from the file alone**, by the transfer function it declares: PQ or HLG. Dolby Vision is mapped by its base layer (8.1 as PQ, 8.4 as HLG) and 8.2, whose base is SDR, is not mapped; its own dynamic data is ignored.
- **A Dolby Vision picture with no base layer of its own** (compatibility 0: profile 5 and AV1 profile 10.0, and any reading that does not give the compatibility) is never re-encoded. The filters can't map it, so it would come out in the wrong colours; Play refuses it instead.
- **The transfer function is part of the spec**, so a washed-out segment stored earlier is never served for a mapped one.
- **Software filters every supported ffmpeg has:** `zscale` to linear light and to BT.709, and `tonemap=hable:desat=0`, run after scaling, so the work is on at most 1080 lines, and before a subtitle is drawn, so the subtitle is not dimmed. The input is declared BT.2020 limited range, because `zscale` refuses a file that leaves its primaries unsaid.
- **It keeps no state between frames**, so a restart on any worker makes the same frames, with no step in brightness at the join.
- **`libplacebo` is not used:** it needs a GPU device a plain worker doesn't have.
- **A copy is never tone mapped.**
- **Cost:** 2.7 times a plain re-encode from a 1080p source and 2.0 times from 4K, about 3.2 cores to keep one 4K HDR stream at real time. The output is 11 to 38% bigger than an unmapped one at the same settings.
- **Dolby Vision profile 5 is refused, never re-encoded:** it has no base layer of its own, only a picture in Dolby Vision's IPTPQc2, which these filters can't map, so a re-encode would come out in the wrong colours.

## Hardware, measured once

On one cluster's small nodes with Intel integrated graphics (figures for those nodes only):

- A 4-core i5-6500 made the 4K HDR re-encode at 0.81 to 0.87 times real time in software. Its GPU does not decode 10-bit HEVC.
- A newer integrated GPU (UHD 630) decoded, tone mapped and encoded on the GPU at 3.9 to 5.2 times real time for 0.16 to 0.27 CPU-seconds per second, at 0.97 to 1.47 times x264's bytes for equal quality.
- **No GPU tone map matched the software picture.** Brightness on one scene: software 18.7; the GPU's video processor 6.5 and 25.6 by driver; OpenCL 13.4.
- A GPU encoder is a different encoder family, so a stream can't mix it with x264 ([segments.md](segments.md)).
- **Only decoding is on the GPU.** Where a worker found a usable VAAPI decode profile, the decoded frames are downloaded and go through the same software `yadif`, scale, `zscale`/`tonemap` and x264 chain as a CPU job, with the same spec hash ([workers.md](workers.md)). Byte identity against the CPU path was measured from a film's start and at three restart points on each of two films, at both the decoded-frame and final-output level, with `-ss` before `-i` and `-copyts` at a restart (`jel-107/measurements/jel-109/REPORT.md`, one UHD 630); a restart takes the GPU too. The GPU tone maps above are not used, and no GPU encoder is used.

## Readings

- What is stored about a reading is jellyscale's: ffprobe's codec and transfer names, whole milliseconds, and no other server's labels. The engine's in-memory `MediaStream` is built from it in `Reading.Streams()` and never stored. (`Besides.Streams()` converts files beside a film the same way.)
- **Stored shape:** `readings.tracks` holds `{picture, tracks, attachments}` (`picture` omitted for files beside a film; `tracks` and `attachments` are always JSON arrays). `picture` stores raw facts (`transfer`, `hdr10Plus`, `dolbyVision` `{profile, level, compatibility}`) with no stored HDR label; `Picture.HDR()` derives `sdr`, `hdr10`, `hdr10-plus`, `hlg` or `dolby-vision`. Bitmap subtitles store ffprobe's codec names (`hdmv_pgs_subtitle`, `dvd_subtitle`, `dvb_subtitle`) and `.ssa` keeps `ass`.
- **Upgrade:** Migration `0009` rewrites every existing `readings` row in place under the migration lock and raises `minimum_revision` to 9. Upgrading stops every replica (`api` and `worker`) before starting the new version.

## Chapters

- **The background reader stores them on the reading** as whole milliseconds on the file's clock and a nullable name. An untitled chapter has no name; no number is invented. An empty list means the file has none, while no list means it has not been read.
- **Matroska chapters come from ffprobe. MP4 chapters are parsed by jellyscale** from the moov and the chapter text entries. Reading probes ignore chapters. **An MP4 whose description or chapter tables jellyscale can't parse is left to ffprobe**: it is probed with its defaults, chapters included, and the chapters stored are ffprobe's, or ffprobe says the file can't be read. Such a copy can't be fingerprinted. A limit of jellyscale's still ends the reading. In jellyscale's own parsing, text entries take precedence over Nero chapters, as in default ffprobe. Timing follows the text track's sample timestamps and edit lists; UTF-8 and BOM-marked UTF-16 are read, and invalid entries are left out as ffprobe leaves them.
- **MP4 chapter text is bounded before an entry is read:** at most 2,000 entries, 2,000 requests and 16 MiB, the first 4 KiB of each entry, with ranges joined across gaps of at most 4 KiB. At most eight reads run at once, each pinned to the copy's token; results are parsed in entry order, and the first failure cancels and waits for the rest.
- **A track named by a `tref`/`chap` link is hidden** from the picture and track lists. **Where ffprobe is left to read the file, a video track of chapter thumbnails is left out by the `timed_thumbnails` mark ffprobe gives it,** so it is no picture and no attachment; a real cover (`attached_pic` alone) is kept. The HDR10+ frame and video-end probes name the real picture's video stream, not a cover or chapter track. **A stream cut between two keyframes gives no frame from one packet** (observed for HEVC and AV1: ffprobe exits 0 with none), so the frame read is then repeated over 300 packets, and the first frame it decodes is the one looked at. A film with none in those 300 packets is stopped at jellyscale's limit on packets before the first picture, not called damaged or retried on a timer.
- **Times are the file's own clock and are not shifted** by when its streams start, because a transcode keeps the file's clock too. A film whose streams start 2 s late seeks to the right place either way.

## Chapter pictures

- **A copy that waits keeps its pictures.** While a copy is unchecked, or its reading is waiting or failed, no chapter job is queued for it and a job already queued neither makes nor removes anything. Turning pictures off still removes them.

- **Off in the server, and made by a worker job, never while films are read.** 1000 films with 30 chapters each is 30,000 seeks. Whether pictures are wanted is an argument (`library.EnqueueChapterImages`, `transcode.Worker.ChapterImages`), which nothing in the server sets. Whoever reads the films only queues the jobs.
- **One job per film does everything:** it makes missing pictures and removes those that are no longer wanted. Its state has no link to the film's own rows, because reading a film again can rewrite those and the job must still know what to delete after a film is gone.
- **Slots of their own (2):** a library's backlog must never make a viewer's subtitle wait.
- **At most 3 attempts per revision of a file**, counted before the store is touched and kept apart from the job row, so a job taken over after a lost lease is held to it too. A job that reaches the cap deletes what it made.
- **A file replaced while its pictures are made fails the job** as the store's `changed`: a job reads one version. What it had made is never served, and the next scan's job makes the new version's pictures and removes the old.
- **Failures are told apart:** a decode error skips that chapter for good; a store that can't be read, or a tool killed by a signal, fails the job without recording a skip.
- **A frame is read at the stored chapter's `startMs` on the file's clock**, scaled to at most 400 pixels wide, and tone mapped for an HDR film with the same filters playback uses. The job reads the checked reading's chapters and real picture, not the removed source-row copies.
- **Nothing is served while pictures are being made**, or for a revision of the file that has changed.
- **Cost per film:** one ffmpeg run per chapter (a few ranged reads and one decoded frame) and a picture of 9 to 43 kB. Measured on synthetic sources only.
