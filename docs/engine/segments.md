# Segments and jobs

Facts about `internal/transcode` and the layout code in `internal/spec`. See [README.md](README.md) for how to read this.

## What a segment is

- **fMP4, not MPEG-TS.** A join between two runs in MPEG-TS resets continuity counters, which breaks the HLS specification; fMP4 passed joins with no player tolerance (`spikes/seam`).
- **A re-encoded segment is 4 seconds**, the length the join spike validated. A copied segment follows the film's keyframes and is 4 to 12 seconds ([copy.md](copy.md)). Nothing reads a constant: the playlist, the segment holding a position and the worker's checks all read one layout.
- **Stored as** `segments/{spec hash}/{n}.mp4`, with `init.mp4` beside them, in the one transcode store every role shares.
- **A playlist is complete before anything is encoded:** every entry and an end marker, no discontinuity tags, computed from where the *video* ends. The muxer cuts on video, so audio that runs longer would leave entries nothing can produce. A tail under a second joins the segment before it in a re-encode.

## Why any worker can make any segment

- **A segment's frames depend on the spec and the segment number only**, not on which worker made it, where its job began or how fast it ran: the same frames at the same times, starting on a keyframe. Until output version 8 a re-encode's later segments were not, and until 9 those of an MPEG-TS film or one whose picture starts more than 2 s after its file does: see the settings below. **Not true of a restart's own first segment where the film has frames missing at its time**: a run from the start repeats the frame before the gap, and the restart begins at the next frame there is; its later segments are the run from the start's.
- **A copy's video bytes are identical** from run to run. **A re-encode's are not** (x264's threads and rate control; one thread repeats, every multi-threaded setting with a bitrate cap does not). Segments from different runs therefore meet as a join that players cross cleanly because the times line up. x264 keeps its threads: identical bytes would cost speed nothing needs.
- **Encoded audio bytes can differ after a restart**, because the encoder starts warm and does not continue. Decoded, the difference is at most about 0.36% of full scale (about -49 dB) on the test tone; the test bounds it at 1%. Copied audio is the source's own packets and does not differ ([copy.md](copy.md)).
- **fMP4 can't join across encoder families.** The init segment carries the encoder's parameters; x264 joined with a GPU encoder lost about half the frames. So the encoder family is part of the spec, and a job fails over only within its family. A copy and a re-encode are different families.

## The settings a join needs

From `spikes/seam/README.md`, and enforced by a test that fails if a restart drifts from a run from zero:

- Fixed B-frames and a closed GOP: for x264, `bframes=2:b-adapt=0:open-gop=0:scenecut=0`. x265 lost 3 frames at a join until the same was set.
- `-copyts`, `use_editlist=0`, `avoid_negative_ts=disabled`, `+frag_discont`.
- A keyframe on the first frame at or after each 4 seconds of a run from the film's start, counted in that run's frames from its first, and the muxer cuts at every keyframe (`-hls_time 0.001`; x264 adds none of its own, `keyint=100000`). ffmpeg counts `-force_key_frames`' `t` and `-hls_time` from a run's own first frame, so a restart that used them as they are cut a later segment one frame late wherever its own first frame sat further past its time (about half of the joins between two runs: a doubled or missing frame and about 43 ms of sound). A restart looks for its first frame by that count (`boundaryFrame`), half a frame before the time the count gives it, then counts the frames before it from the frame it found (a film with frames missing has a gap there), adds them to the count taken from `t`, and compares the same double a run from the start does: frames land exactly on a segment's time at 25 and 30 fps. It does not take a probe's time for a frame's: Matroska's millisecond clock rounds a frame a tenth of a millisecond before a segment's time onto it (segment 25 at 30000/1001). Its first frame is always a keyframe. The film's first frame, which the count starts from, is the video's first keyframe however long after the file's start it comes: a run from the start can decode nothing before it, as in a TS recording that begins partway through a group of pictures. A keyframe before 0 (an MP4's edit list) is not: those frames are dropped, and the first frame at or after 0 is the film's. Fixed in output version 8 (2026-12-04), and for a picture that starts late and for MPEG-TS in 9 (2026-12-05).
- MPEG-TS seeks to the last packet decoded at or before a time, keyframe or not, where Matroska and MP4 seek to a keyframe. So a restart of a TS reads the packets from 2 s before its first frame's time (further back, to 64 s, until it finds a keyframe): from the time itself it missed a frame shown after the time but decoded before it (B-frames), and began a frame late. It opens the film at the decode time of the last keyframe at or before its first frame, less a quarter frame, and drops the frames before its first with `trim`, as a run that draws an image track does: opened at the first frame's time, it decoded nothing until the next keyframe and lost up to a group of pictures. A Matroska restart decodes from that keyframe too, since its seek lands there. Other containers' restarts are as before. MPEG program streams (VOB) were not tried. Limit: the encoder's time base is taken to be one frame of the source's `r_frame_rate`, which is what ffmpeg's constant-rate output used for every film tested (constant rates, and 24000/1001 with frames missing).
- Audio starts early on the encoder's frame grid of a run from zero (1024 samples for AAC, 1536 for AC-3 and E-AC-3), and packets before the cut are dropped. The cut is the keyframe's decode time: its time rounded to a frame, less 2 frames of reorder delay. Taking 2 frames off the unrounded time duplicated one audio packet at the join when the film's start sat off the frame grid.
- A restart opens the video a quarter of a frame before its first frame so rounding never skips the keyframe itself.
- No `-to`: a job's end is decided by who is watching, not by a time. The cost is one padded AAC frame past the picture at the end of a run that started late.
- Interlaced frames go through `yadif`, one frame out per frame in, so timing is untouched.

## The spec and the output version

- **The spec hash names one output:** the film's file and its revision, the audio track, video and audio bitrate and size as ffmpeg will use them, the segment length, the encoder family, whether video or audio is copied, the codec and channels converted sound is encoded to beside a copied picture, a burnt-in subtitle track (and, for a file beside the film, that file's fingerprint), the transfer function of an HDR picture that is tone mapped, and the output version.
- **A field is added to the hash only when set**, so adding one orphans no stored segment.
- **Every job and every worker records an output version**, and a worker claims only jobs of the version it makes. Without it, a worker from before a release stored segments made the old way under the new hash, where viewers got them for the whole retention with nothing in any log.
- **A release that makes any output differently must raise the output version.** That changes every hash; old segments are swept after retention.
- **The copy layout is not in the hash.** A change to how a copy is cut, or to the parser that finds keyframes, needs the output version raised, or old segments are served under a new playlist.

## Starting, joining and ending a job

- **Any stream replica serves segment N:** from the store, else by waiting on a running job that will reach it (within three segments of its progress), else by starting a job at N. The check-and-start runs under one lock per spec, so concurrent requests start one job.
- **A request for segment N starts its job at N**, even below the position the viewer resumed at.
- **Viewers of one spec share its segments and its jobs.** A viewer's new request replaces that viewer's previous job unless another viewer is waiting on it.
- **A request of a playback waits at most its hold (7 s)** before it is answered to ask again; the job runs on (`internal/playback`).
- **A request for a re-encoded segment that has waited a second is noted on its playback** (`held_at`, again every 2 s while it waits and once as it is answered, as of that moment however late Postgres writes it), so the report of any replica says whether one was held. One answered sooner writes nothing, and a request for a copy is never noted: no report judges one. The operator's figures ([playback.md](../operating/playback.md#watching-playbacks)) and the autoscaler's query ([installing.md](../operating/installing.md#add-workers-as-viewing-grows-optional)) read the note; no playback decision does.
- **A job lives while someone asks.** With no request for the spec in the idle time (60 s), it ends. Stopping a viewer marks them stopped, so a request still in flight can't bring the job back, and ends at once every job nobody else watches.
- **A job that makes no segment for 30 s is failed**, as its worker's fault (below), and no fresh job is made for the request that waited that long. The lease is renewed whatever ffmpeg does, so without this viewers wait on a hung encode for good.
- **Cancelled is not failed.** A job cut short by a shutdown, a lost worker, a seek or a database outage is cancelled: viewers restart it and nothing is remembered against the spec. Only a job that ran and broke is failed.
- **A failure that is not the file's is retried** (a store refusing a write or cutting a read, a fault of the worker's own machine): the same job is made again for the waiting request, at most three times. Any other failure ends in the failure, and the spec is refused for 30 s so the same job is not started again at once; a worker's fault and a copy's failure for its film's own reason are not remembered that way (below).
- **A queued job nobody claims is refused after 6 s**, with whether no worker runs, none of the job's own output version runs, or none has room. That wait is also what lets a worker that stops gracefully be replaced without the viewer noticing.
- **A request for a segment never fails because Postgres is briefly away.** It waits, up to 90 s. A stored segment can be read without Postgres (`Jobs.Stored`); who may be sent one while it is away is the caller's to decide, and nothing in the tree decides it yet.
- **A segment is sent while it is read**, under a `Content-Length` that is its size, and its last byte is held until the object is seen to end there. One that cannot be made whole ends the response short, never cleanly. A viewer who is mid-segment costs one 32 KiB buffer, whatever the segment's size. A request that waits asks the store nothing until Postgres says the segment is stored or its job has ended.

## The end of the input

A segment the encoder flushes when its input ends is cut wherever the input stopped, and ffmpeg exits 0 either way. So a newest segment is stored only if it holds its whole place, or, once ffmpeg has exited, if it is the playlist's last and close to its listed length. Closeness depends on the length the plan was cut over:

- **A measured length** (the reading read the picture's packets) must hold its last place within 1.5 s.
- **An estimated length** (a codec read without a keyframe index: MPEG-2, VC-1, MPEG-4 ASP) may end up to 12 s early. That is the film's own end, a normal end: the job stores what was made, nothing is counted against the film, and the log says the length was estimated. More than 12 s early is the file's failure, as a measured length's is.

Otherwise the job fails with "the input ended early". Limit: a film whose audio alone ends early is not caught.

## Whose fault a failed job is

A failed job's row says whose fault it was (`transcode_jobs.fault`), judged from evidence (`fault.go`). What has no evidence either way is nobody's, and is remembered against the spec for 30 s as above.

- **The worker's** (`worker`): its ffmpeg was ended by a signal (exit 255 when ffmpeg caught it), could not be started or loaded (126, 127), or exited with the operating system's error for a full or read-only disk, a quota, a limit on open files, threads or memory, or an input/output error (ffmpeg exits with 256 less the errno); a tool's words are about the machine or name the working folder; a file in the working folder could not be made, read or written; or the working folder did not keep what ffmpeg wrote. Evidence of the machine outranks evidence of the film.
- **The film's** (`film`), for a copy's or a re-encode's own job: the keyframe index proved wrong, the input ended early, or ffmpeg found the film's data invalid (exit 183) or of a kind no film is read as (`Format not on whitelist`); and only when every read of the film succeeded and nothing above holds.
- **A stall is not the file's without evidence.** A job that stores no segment for 30 s ends with no fault and is not retried. Only a re-encode is counted against the film: three counted stalls at one place refuse the film at that revision. A stall counts only when the worker held its lock and the input answered throughout, the worker had stored a segment somewhere else since its previous stall, and this film's stream had made one at another place; any other stall counts against nothing.
- **A worker's fault never refuses a film.** It is not remembered against the spec, so Play is offered as before and the next playback starts a fresh job. A fresh job is made for the request that waited, and a playback ends once four of its jobs have failed so within 5 minutes, so a fault that stays ends it and never holds it waiting. The worker claims nothing for 2 s after a fault of its own, so that another worker takes the fresh job if there is one.
- **A film's own failure is counted against the film's file as it is now** (`copy_failures.attempts`). The playback it ended starts no other job. Play refuses the copy once two jobs have failed that way, each within an hour of the one before (`FilmAttempts`, `FilmRefusal`), until an hour after the last or until the file changes.
- **The worker's log says whose fault it was**: `transcode failed` carries `fault="this worker, not the film: ..."` with the worker's id, or `fault="the film: ..."`, and neither when nobody's.
- Limit: two jobs that fail the same way on one worker within seconds, for a machine's fault that leaves no evidence listed above, are counted against the film for an hour.

## A piece cut short in the working folder

Nothing is stored from the working folder unless it is whole (`kept`): if a muxer write is cut short (such as on a full working folder) without failing ffmpeg, a fragment or a segment must be boxes that fill the file exactly with a `moof` and an `mdat` among them, the init segment the same with `ftyp` and `moov`, and the playlist of an ffmpeg that exited by itself must end with `#EXT-X-ENDLIST`. One that is not fails the job as its worker's fault, before it is stored; the fresh job makes it again. Limit: bytes changed inside a file of the right shape are not found.

## Read-ahead

- **A job runs at most the lead (60 s of film) ahead of the furthest segment its viewers asked for, then waits.** The worker stops ffmpeg with SIGSTOP and continues it with SIGCONT. Chosen because it needs no pipe and leaves the input open at its place.
- **A paused job keeps its lease, its room on the worker and its scratch directory.** A worker's capacity therefore bounds the viewers it serves at once, not only the encodes running.
- **A paused job nobody is near any more is cancelled** and gives its room back. What it stored stays.
- **Nothing past the limit is stored.** After a pause ffmpeg 9.1 continues at its set read rate.
- **A stopped ffmpeg keeps its input.** A copy from S3 paused for 20 s resumed with byte-equal segments on SeaweedFS and Garage; a connection reset while paused is reopened at its offset.
- Where SIGSTOP does not exist (not Linux), jobs are unbounded and the log says so.
- **A job that reaches a piece already stored stops** (a prepare job writes through it), **and its row records where the run of stored pieces it stopped at ends** (`stored_to`), whatever other rows cover pieces of it. The fall-behind check reads rows alone ([workers.md](workers.md)) and counts the run as made; a run left out of them reads as a conversion standing still while the viewer plays through it. A row says what its job made and no two rows say a segment was made twice, so the run is recorded beside `next_segment`, not in it. A row counts only if its job made a segment, so a removal of the spec's pieces, which makes its rows cover nothing by resetting `next_segment`, takes the run with it, and so does one by a release that has no `stored_to`.
- **A re-encode's ask for a segment queues a helper at the first segment after it that no row and no live job covers and that is not stored, once that segment is within the lead of the ask.** It is a helper like any other: it follows the furthest viewer of the spec, gives way as helpers do, ends when no viewer is near it or left, is queued only where a worker has its cost free, and belongs to no viewer's job. Where no worker has the room, nothing is queued and the ask that finds the segment missing starts the viewer's job; a viewer who comes within the fall-behind window of the made film's end before that ask is judged as for any conversion that stands still. So what follows a stored run is being made when the viewer comes to its end, and a viewer who asks nothing queues nothing. The planning runs beside the ask, one at a time for a playback, and never holds up a segment found. A stored run no job stopped at is in no row, nor is one past the row of a job that ended some other way, so the helper after it is queued by the ask for its last piece; an ask inside a stored run no row covers (a prepared rendition whose rows were swept is one) costs two queries and a store `Stat`.

What the bound saves, computed for a 2 hour film at 40 Mbps copied with its audio re-encoded: a viewer who leaves after a minute costs about 160 s of film (1.6 GB read) where an unbounded job cost 6 GB.

Measured for JS-342 on 2026-12-06 with a 20.65 Mbps film: a five-segment seek reads 21–59 MB beyond what the tools took, and a 60 s copy job 19–31 MB (7–10 % of its reads). The copy still runs at 4.4–4.6× with 8 streams, so a tighter bound would save at most that much and its cost on a cold store was not measured.

## Sharing a slow re-encode

- **A re-encode is cut into chunks of 4 segments (16 s).** A job nobody helps is still one ffmpeg that runs on across chunk starts.
- **A job running below 1.2 times real time asks for a helper** for the first chunk ahead that nobody is making. It is judged only after 2 s of output: ffmpeg's output comes in bursts, and a speed over the first two seconds swung from 0.9x to 1.6x for a job that makes 1.4x.
- **A helper is an ordinary job row** with three limits: it is never claimed by the worker running the viewer's own job of that spec, it never takes a worker over its capacity, and a viewer who has asked is always claimed first, then the helper of the viewer with the least film made ahead ([workers.md](workers.md)).
- **A helper carries its plan's output version**, not the worker's build constant, and is only queued when another worker of that output version has room.
- **A helper's failure is not the spec's.** The viewer's job makes the chunk instead, and no helper is queued for that chunk for 30 s. On a third counted stall at one place, live jobs of the spec are failed and the revision is refused.
- **Checking whether a chunk is already made reads none of it.** `startHelper` skips chunks already covered by a live job or a recently failed helper in Postgres, then `firstMissing` checks the chunk's first and last segments via `Stat` (`HEAD` on object storage, transferring zero body bytes, reusing both answers so a four-segment chunk makes at most four checks) and counts checks in `jellyscale_transcode_check_opens_total{location,result}`.
- **A helper whose viewers have gone or seeked away is stopped** within about a second, cancelled and counted on its own. Before this, one held a worker for over five minutes making segments nobody watched.
- **A waiting viewer stops only the fewest helpers it needs, those of the viewers with the most film made ahead first**, at most once per queued job, and never a film's own job, nor a helper a live viewer's next 20 s depend on ([workers.md](workers.md)): then the waiting viewer is refused instead. Sharing resumes on the next beat once room returns; if a watching film falls behind after losing helpers, it plays on while the film made ahead lasts, and ends with `conversion-stopped` if the conversion is still behind when that is spent.
- **Two workers may share a job neither holds alone** when each has 0.65 of its cost free ([workers.md](workers.md)).
- **A copy is not chunked.** A copy's fallback encode is not chunked either.

Measured in a browser, workers held to 2 CPUs each on a 4K HDR re-encode: one worker ran at 0.87 to 0.90x with 39 to 51 freezes in five minutes; two workers sharing ran at 1.00x with 3 freezes.
