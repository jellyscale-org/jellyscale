# Copying the film's own video and audio

Facts about the copy path in `internal/spec` and `internal/transcode`, and the keyframe index in `internal/library`. See [README.md](README.md) for how to read this.

A copy sends the film's own video in segments, without re-encoding, when the device plays the video but not the container or the audio. It costs about 5 to 8% of the CPU of re-encoding the same 1080p film and keeps the picture exactly.

## When a film is copied

All of these must hold:

- The video is H.264, HEVC or AV1, and passes what the device says it plays (profile, level, range, interlacing, size).
- The picture can be named to the player: SDR; or HDR10, HDR10+ or HLG in HEVC or AV1 for a device that shows that range; or Dolby Vision with a base layer the device plays (profiles 7, 8.1, 8.2, 8.4, 10). HEVC must be Main or Main 10; AV1 profile 0 at 8 or 10 bits. Other profiles are re-encoded, because the codec string would need bytes read from an arbitrary stream.
- No bitrate cap is below the file's bitrate. With a cap and a file of unknown bitrate, the film is re-encoded.
- No subtitle is to be drawn into the picture.
- The file has a keyframe index, and no gap between keyframes, or from the last keyframe to the end, is longer than 12 s.

Not copied: an H.264 film in HDR, and Dolby Vision profile 5 (it has no base layer of its own). Both are re-encoded.

A copy is never capped: with no cap it carries the file's whole bitrate and size, 4K included. A playback's copy is decided at Play (`internal/playback`, from the device's statement and the stored reading) and its spec, hash and output version are stored with the playback; a request names only a stream and a segment, and a name or number the plan doesn't hold is refused. The query-string path (`ParseParams`, `Query`, `MasterURL`) is still in the tree and has no caller but its tests.

## The keyframe index

- **Read once, when a film is read (`library.ReadFilm`), from the file's own index, and stored on its reading**, so every replica and worker agrees. For Matroska it is the Cues of the first video track; for MP4, the real picture track's sync sample table with one edit list, never an attached cover or a track named by `tref`/`chap`.
- **It reads little:** bounded by tests at 2% of a small file from disk and 5% from S3. A Matroska index has one entry per keyframe. An MP4's lives in a table with an entry for every frame, so a large MP4 costs megabytes and grows with length. Listing keyframes by reading packets reads the whole file.
- **Stored states:** no state while a reading waits or fails; `none`, meaning the file has no usable index (Matroska without Cues, fragmented MP4, tables that disagree, no picture in the file after the last keyframe the index names (one copied only in part), or, for an index read outside a film's reading, one over 64 MiB); `over-limit`, more than 2,000,000 keyframes or an index past what one attempt reads (below), which is jellyscale's limit and not the file's fault; or `read` with the list. Image cue points have the same states of their own, with the same limit on points. An empty index is not tried again while that reading stands.
- **All of a film is read or none of it.** Any other failure while reading (the store, a probe, a cut-off read) fails the whole reading, which stores nothing and is tried again: `internal/library` tries a refusal at every store request. Every request of a reading asks for the one version being read.
- **Where the video ends is read from the packets**, not from the container's duration or tags: those count from the file's first stream and can be the audio's end. The probe names the real picture's video stream. The read is the last stretch from the last keyframe, at most 12 s of film read up to twice (120 MB at 40 Mbps). The seek is asked just past the last keyframe: asked even 10 ms before it, ffprobe seeks to the keyframe before and reads that whole group of frames too. Packets come in decode order; the end is where the latest frame shown stops, and a frame with no length of its own lasts the gap to the one shown before it, or one frame at the stated rate.
- **An open-GOP film can list entries that are not clean starts.** Tested for HEVC and AV1 in both containers; a bad entry is caught when a job runs (below).
- **Crafted files end quickly:** tables are walked by runs, and refused unless sync samples ascend within the file's sample count.

## What one attempt reads

- **A fingerprint and a first read share one bounded, cached reader of the description and the index** (`library.Open`, then `Film.Fingerprint` and `Film.Read`): 64 requests, 512 MiB, 256 MiB for one element, each pinned to the version. It reads 64 KiB at the head and at least 32 KiB elsewhere, so an element both need is read once. MP4 chapter text has bounds of its own (below). A description past a bound can't be fingerprinted; an index past one is `over-limit`.
- **A reading probe is confined to its input** (`mediatool.Confined`): the loopback input's protocols only (`http,tcp`), and only the containers of the video and sound files jellyscale reads, none of which takes other files or addresses as content. MP4 external data references stay off, ffmpeg's default. So a playlist, a list to join or a manifest under a film's name fails as `read-failed` or damaged, with nothing fetched. **A copy's run and its fallback encode are confined the same way**, their timing probe and audio-grid run included (`fragmentCommand`): a DASH manifest under a film's name and version fails the job as the file's own, and an unconfined run was shown to fetch the address it names (ffmpeg 9.1). **A re-encode made for a device is confined the same way**, its start-up probes included: the loopback input allows `http,tcp` only, and only the containers jellyscale reads. **Not confined:** the whole-film re-encode that names no level, text and `.sup` extraction, fonts, chapter pictures, and the burn of a copied image file beside a film; golden files pin their exact arguments, the burn's included. Image track extraction, the conversion of a subtitle file beside a film and the probe of a copied image file, which comes before its burn and stops one that fails it, are confined.
- **The tools of one attempt are bounded too:** 64 requests to the loopback input and 2 GiB served. Past either, the reading fails as over our limit, however the tool exits.
- **What a fingerprint hashes:** Matroska's DocType, each Info, Tracks, Chapters and Tags element and each attachment's name, MIME type, description, UID and data length, in file order, for those before the first cluster and those any SeekHead names; an MP4's `moov` and every chapter text entry. ffmpeg 9.0.2 reads each Tags element a SeekHead names, not only the first. Attachments are read in windows of up to 8 MiB. SeekHeads that name more places than the requests left could reach fail before any of those is asked for. A compressed `moov` (`cmov`) is not fingerprinted.
- **Measured** (synthetic, ffmpeg 9.0.2): a 36 MB film costs 1 request and 64 KiB (Matroska) or 2 requests and 68 KiB (MP4, index at the end). 100 MB of fonts: 12 requests and 83 MB; 40 fonts of 9 MB: 42 requests and 327 MB, and its whole first read 43 description requests, 4 tool requests and about 720 MB to the tools. An MP4 with 80 chapter names each 64 KiB apart: a check after a new version is 88 requests and 264 KB, 1.8 s against a disk store delayed 100 ms a request.

## How a copy is cut

- **A segment ends at the first keyframe at least 4 s after it began**, or at the last one before 12 s if waiting would run longer. The last ends where the video does. The playlist says each segment's real length.
- **Keyframes every 2 s give 4 s segments.** x264 and x265 default to a keyframe every 250 frames, which is under 12 s at 21 fps and up, so default encodes pass.
- **A long segment delays every start and seek** by its size at the viewer's bandwidth: 12 s at 40 Mbps is 60 MB.
- **ffmpeg's own cuts depend on where a run began**, so the worker writes one fragment per keyframe (`-hls_time 0.001`) and joins fragments into the playlist's segments itself. Fragments are told apart by their times, read from ffmpeg's output and checked with one probe of the first; a segment that doesn't start and end on fragment boundaries fails the job. The joined segment's sequence number is its start time, so a run begun elsewhere writes the same bytes.
- **The run for segment N begins at the keyframe before it**; what comes before the segment is discarded. Matroska stores no decode times, so nothing depends on one.
- **HEVC is always tagged `hvc1`.** ffmpeg's choice between `hvc1` and `hev1` depends on its version and the input, and workers on different versions wrote different init segments.
- **Restarts splice exactly:** the same video bytes, init segment and audio packet times as a run from the start, at segments 1, 4, 8 and the last, for H.264, HEVC and AV1 in MKV and MP4.

## When the index turns out wrong

A segment that doesn't start or end on a keyframe of the file means the index is wrong.

- The job fails, the index is emptied (kept aside), and the film is no longer copyable. The failure is counted against the copy's version token (`copy_failures`), as every copy job's failure for the film's own reason is, and Play offers that copy no conversion once two jobs have failed so, for an hour or until the file changes ([segments.md](segments.md)). A playback planned on the old index goes on as below; one whose codec has no fallback, or whose index changed otherwise, ends with `conversion-stopped`.
- **A viewer already playing can go on.** Segments already stored are the copy's own; the rest are made by an encode of the same codec (x264, x265 or SVT-AV1) cut on the same layout, which the dropped index gives. Each segment sent after the index proved wrong, the copy's own included, leads with its own init segment, which players take as a new init. The fallback's spec and hash are decided at Play from the copy's (`PlanStream.Fallback`), never from a request; a request cuts it from the index set aside (`collection.DroppedKeyframeIndex`), which must be the one the playback was planned on. A request whose copy job fails under it with the index found wrong goes on as the fallback at once. The stream replica logs one warning for each playback that falls back and counts it (`jellyscale_copy_fallbacks_total`, served where `metricsListen` is set; see [Metrics](../operating/installing.md#metrics)).
- **A fallback's sound follows on from the segment before,** copied or converted. A fallback run that begins mid-film drops the sound the segment a player is sent before it already holds: the copy's, which the stream sends first when it is stored, else the fallback's own. The worker reads that stored segment's last sound packet and starts after it (`soundSentBefore`), deriving the AAC frame grid directly from that stored packet's sample time when re-encoding audio so the cut stays aligned (including AC-3 tracks whose video starts late). With neither stored, as after a seek ahead, the fallback cuts where its encoder's keyframe decodes (two frames early for x264/x265 with `bframes=2`; zero frames early for SVT-AV1, whose packets carry `pts == dts`). The fallback's spec names the copy's (`Copied`); a fallback planned before it did reads only its own. Proven on ffmpeg 9.1 for H.264 and AV1 with sound copied and converted, the picture starting 0.5 s after the sound, for open-GOP HEVC with sound copied and converted, and across a seek ahead and back one segment past the change.
- **An open-GOP film loses the frames shown before the switch keyframe.** They are decoded after it, in the copy's next segment, which is never sent, and the fallback starts at the keyframe: 2 frames for x265's default at 24 fps.
- **An AV1 copy goes on as AV1.** A browser's player keeps the buffer typed AV1 and refuses an H.264 segment. SVT-AV1 4.3 (`libsvtav1` with `-svtav1-params scd=0`) honors forced keyframes on ffmpeg 9.1, so AV1 fallbacks run as a single `RecodeCommand` process just like H.264 and HEVC (one input for copied audio, two for converted audio).
- **An HDR copy's fallback keeps its range:** 10 bits, with the copy's own colour tags, not tone mapped. Both `libx265` and `libsvtav1` preserve HDR10 mastering display and content light level metadata on ffmpeg 9.1. Lost on the way: lines above 1080, and HDR10+ and Dolby Vision dynamic metadata.
- **Only that error empties an index.** A store that fails mid-read is the job's failure, even when the output it cut short looks like a wrong index. An input cut short keeps the index.

## Copied audio

With no track pick, a default sound the device cannot play as-is is first looked for among the version's other in-file tracks: one of the default's language that the device plays as-is, with at least the channels conversion would deliver (5.1 for a surround device when the source has six or more channels, else stereo), neither commentary nor audio description by flag or title, and one the engine can copy (not merely one the device declares), under the same codec, profile and bitrate limits as below. The best such track, ranked by channel count then the E-AC-3, AC-3, AAC preference, is copied in place of encoding the default. No language is chosen without a pick, and an explicit pick always wins. A playback whose sound is encoded anyway, as under a data cap, keeps the default: there is no copy to be had from substituting a track. Choosing another track changes the spec's audio index and so its hash and output, not the encoding any worker makes.

Audio is copied, beside a copied or a re-encoded picture, when:

- the device takes its codec in fMP4 (of AAC, MP3, AC3, E-AC3, Opus, FLAC) and its channels;
- the player can be told its codec (AAC LC and HE-AAC, MP3, AC-3, E-AC-3, Opus, FLAC; AAC Main is encoded);
- it takes no more than 12 Mbps and a quarter of the bitrate cap, so the picture is not starved. A track of unknown bitrate counts as 6 Mbps.

Otherwise, beside a copied picture, a source with six or more channels is encoded to the first surround format the device declared over HLS with six or more channels: E-AC-3 or AC-3 at 640 kbps, then AAC at 384 kbps. 7.1 is downmixed to 5.1, the most ffmpeg's E-AC-3 and AC-3 encoders take. A source with fewer channels, and one no declared format takes, is encoded to stereo AAC at 192 kbps, as a re-encoded picture's sound always is.

- **A restart splices the same packets.** From MP4 the audio in each segment is byte-identical. From Matroska the packets are identical and their times can move by under 1 ms, because Matroska stores whole milliseconds. Accepted.
- **A copy of both streams opens the film once.** A copy whose audio is re-encoded opens it twice, so it reads twice the film's bytes over a whole run.
- **Cost:** no CPU for copied audio. Encoding converted sound beside a copied picture measured, on a 30 s clip, about 0.5 CPU-seconds per film minute for E-AC-3 and AC-3, 2.5 for AAC 5.1 and 1.2 for stereo AAC; priced in [workers.md](workers.md). A 640 kbps AC3 track in place of 192 kbps AAC adds about 0.45 Mbps per stream and 0.2 GB per stored hour; FLAC up to ten times that.
- **Not measured:** a device that lists a codec its hardware stutters on at a high bitrate.

## What a copy costs

- **ffmpeg reads a copy at 5 times the film's speed**, so it doesn't read, write and upload the whole film as fast as the store allows. [Read-ahead](segments.md#read-ahead) bounds how far it gets.
- **Storage and network are the file's own bitrate:** a 40 Mbps film takes 18 GB per stored hour, against at most 5.7 GB for a 1080p re-encode. The ceilings of a re-encode do not apply.
- **A whole watch of a 2 hour film at 40 Mbps** with re-encoded audio reads 72 GB from the source and stores 36 GB (computed, not measured). From object storage that is 72 GB of egress.
- **A seek waits for the whole segment it lands in.** Resuming a 1080p film two thirds in took 2.6 s from the click to a moving picture, on local disk and on S3.
- **Each request for a copied stream reads the keyframe list** from Postgres: about 14 KB for a 2 hour film with a keyframe every 4 s. The request rate has not been measured.
- **A seek reads about 2.9–3.1 times the film it plays:** 150–154 MB for 20 s of a 20.65 Mbps film, of which the design's two inputs for re-encoded sound are 108–114 MB and read-ahead 21–59 MB. It reaches its first segment in 1.3–1.4 s on local disk, SeaweedFS and Garage, and 8 copies still run at 4.5× each, so the store is not the limit (measured for JS-342, 2026-12-06).
