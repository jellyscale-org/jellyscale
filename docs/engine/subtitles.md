# Subtitles and fonts

Facts about `internal/subtitles`, the subtitle jobs in `internal/transcode`, and the cue-point code in `internal/library`. See [README.md](README.md) for how to read this.

## Text tracks inside a film

- **Read out of the file once, by a worker**, whatever the number of requests and replicas. The first request queues one job and waits on the result in the asset store. Only workers run media tools.
- **An MP4 text track named by a video track's `tref`/`chap` link is a chapter track, not a subtitle.** Reading hides it from the track list and parses its samples as chapters. The same text track without the link remains an ordinary subtitle.
- **One confined ffmpeg reads every text track of the film.** Each track has a bundled object and a WebVTT object that the stream role sends without decoding the bundle; with the WebVTT object gone, it sends the bundle's WebVTT, reading no film. The keys include the file's revision, so a changed file gets fresh text.
- **Its own table and slots (4 per worker)**, never the transcode slots: an extraction must proceed while every transcode slot is busy, because a player may fetch a subtitle once and not retry.
- **A killed worker's extraction is taken over** about a second later, up to three attempts.
- **A failed read is remembered for 30 s**, so a bad track isn't read again by every request; then the next request tries afresh.
- **A request waits while a worker is on the job**, which for a big file on object storage is as long as reading it: up to one hour per run. With no worker, or a job nobody claims for 6 s, the request is refused.
- **A track ffmpeg hangs on costs the film's other tracks nothing:** after a run that hit a time or stall limit (a minute without reading or writing), each remaining track gets a run of its own.
- **Any output from ffmpeg at error level fails the extraction**, exit code 0 included: that is how it reports a file cut short.
- **Cue zero is `fileStartMs` on the version clock.** For HLS, add `fileStartMs − streamStartMs` to the cues. A seek does not change this offset. The playback link serves only the WebVTT track in its plan; the app retries `unavailable` while a cold extraction runs.
- **Cost:** reading a text track reads the whole film once from the media store. A 40 GB film is 40 GB of reads.

## Subtitle files beside a film

- **A scan lists them from its own listing** (`library.IndexBeside`): the video's name, then dot-separated words, then a subtitle or sound extension; at most 128 for a video. Each has a reading of its own for one copy and one version of the file, so changing one never has the film read again. A text file's is made from its name by the scan; a `.sup` (19 bytes), an `.idx` (a track for each `id:` line, at most 32, in the language the line names, or the file name's when it names none the engine knows) and a sound file (probed as a film is) are read by a worker (`library.ReadBeside`). The older `library.ListSidecars` remains only for engine tests that store tracks themselves.
- **The engine is given the subtitles it can deliver** (`library.Besides.Streams`): no sound file, and only the first track of a pair. Its numbers start at 1025, above every stream a film may hold.
- **Its tracks are used only while the file and its copy are checked.** A conversion and a burn read it at the version it was listed at; one that finds it changed has that file checked, not the film.
- **A subtitle file is whatever was put there.** ffmpeg picks the format by content, not name: a file named `.srt` that holds a DASH manifest naming a local media file was converted into that file's text (ffmpeg 9.0.2, observed). The conversion is allowed only subtitle formats and the `file` protocol.
- **From the name:** language, forced, default, for the deaf or hard of hearing, and a title from the remaining words.
- **A worker converts a file when it is first asked for**, one job per version of the file, from that file alone and never the film. A viewer who picks a text file is sent the result as WebVTT.
- **Text encoding:** UTF-16 is converted by the engine (ffmpeg reads it unreliably); UTF-8 passes; anything else goes to a detector, and the first candidate that decodes the bytes wins. The language in the file's name breaks a near-tie only. Stray control bytes are removed first: ffmpeg refuses a file that starts with one and loses the cues after one.
- **The detector is wrong for some files**, accepted and not worked around: Serbian Latin in Windows-1250 is read as Windows-1254, Thai as a CJK set, and Cyrillic written in Big5 as Windows-1251. (Central European text in ISO-8859-2 and Windows-1250 — Polish, Czech, Hungarian, Romanian and similar — reads correctly.) The remedy is converting the file to UTF-8.
- **A file that can never be read is remembered** against its version, so it costs one job, and is no longer offered. A failure that is not the file's (the store, a timeout, a signal, a full disk) marks nothing.
- **Track numbers are never reused.** The film's own tracks keep theirs; a file takes the next number from a counter that only grows, and keeps it while it exists. A viewer who holds a number never finds another file's text under it.
- **A new or changed subtitle file need cost nothing from the film:** the files can be listed again without probing the film. The list's fingerprint shows that they changed; the scan does not use it yet.

## Fonts

- **Fonts attached to a film are stored once per revision of the film**, by one job whose ffmpeg reads little more than the file's header. Each font is stored under the hash of its bytes, so a season's shared fonts are one object. A font over 64 MB is left out.
- **A font is to be offered only once it is stored.** Until then a player draws styled subtitles in its fallback font.
- **A stored font that has gone missing or is cut short should be answered empty and re-made** (`transcode.StartFonts` with `lost`); an error answer stalled a browser's subtitle renderer.
- **Drawing styled subtitles into the picture waits for the fonts**, so the picture uses the film's own. A failure that may pass fails the job, to be asked for again: the segments are stored under a hash that doesn't name the fonts, so a picture drawn without them would be what every viewer gets for a day. Only the film's own failure draws without them.

## Image tracks (PGS, VobSub, DVB)

- **Listed from what the probe found.** The probe marks only the bitmap kinds that can be delivered as image tracks.
- **PGS can be sent as a file** to a player that draws it: a worker copies the track out once (`-c:s copy -f sup`), which reads the whole film.
- **Everything else is drawn into the picture**, straight from the film as it is encoded: no extraction, file or font comes first.
- **The overlay doesn't hold the video for a track with few packets.** Never run such an encode with ffmpeg's `-readrate`: it then waits for the track.

### A run that begins mid-film

An image cue is one packet when it appears, so a run that begins after it would not draw it.

- **Cue points are read when the film is read** from a Matroska file's own index: a few hundred KB of a film of any size, never the whole film. A design that listed the track's packets on the first seek read 86% of a 547 MB film before the first segment.
- **A run reads the last point before its cut** (two ranged reads of a few hundred bytes), tells whether a picture is showing, and for a picture built by several packets reads back to the one that starts it.
- **Inside a cue, it reads and decodes the film from the cue's first packet to the cut.** The cost grows with the cue's age and has no cap: capping it would drop a cue that is on screen. Measured: a cue 8 s old cost 13.3 MB and 1.2 s to the first segment; 50 s old, 24.4 MB and 2.8 s; no cue showing, 9.3 MB and 0.9 s.
- **A muxer can write a packet well before the video of its time**, so each point also keeps the last video keyframe at or before it.
- **Frames before the cut are dropped with a `trim` filter, not `-ss`**, so decoding starts at the cue's keyframe and drops frames deterministically up to the cut.

### The stored track

- **A play that draws an image track should ask, without waiting, for every image track of the film to be stored** (`transcode.StartImageTracks`; nothing in the tree calls it for a play yet): one job reads the film once and stores each track as a small file of its own, at the film's own times.
- **A later mid-film run feeds ffmpeg the stored track as a second input** and opens the film at its cut. A cue's age then costs kilobytes of the track and no film read: 6.2 MB and 0.8 s for a cue 8 s or 50 s old alike.
- **The two inputs align by construction**, because the stored packets keep the film's times. ffmpeg refuses such a stream when its declared size is wrong or it holds no cluster; both are handled.
- **Fed through a small pipe, not a read-ahead server:** a loopback server read about twice the track for each start of ffmpeg.
- **Slots of their own (2)** and a one-hour limit. A read that runs out the hour fails until the next day or until the file changes, so a slow film costs one read a day, not one per seek.
- **Still missed until the track is stored:** a film with no cue points for the track (MPEG-TS, Matroska written without them). Its runs open 10 s early and miss an older cue.
- **The cue reader's limits** (`library.ImageTrack`, shared by a run, the stored track and the text read from a track below): a block, as it lies or restored, holds at most 4 MiB; a window fetches at most 64 MiB and restores at most 64 MiB of packets, the up to 64 it reads back included. A stored track is streamed from the store and holds no file bytes in memory; one of more than 64 MiB is refused. With its own index it is read by windows, and without one it is walked once from its start and restores at most 64 MiB of packets in all, so a stored track that holds more is refused. A bitmap window decoded for a worker fits its 100 MiB subtitle slot with the window's retained packets and the decoder's 16 MiB reserve: the decoded pictures are capped at what remains of that slot, besides the 64 MiB window bound (`subtitles.ImageTrackOptions.SlotBytes`). These count the bytes of packets and pictures, not what each packet costs besides, so they are not heap ceilings.

### Text read from a PGS track

A worker reads the pictures of a PGS track with Tesseract and stores the text as one WebVTT file. `Jobs.OpenDerivedWebVTT` opens it, by the stream index of the PGS track.

- **Only a PGS track of the film's own file, in a language with a pack, is read** (`media.OCRPack`): English, Spanish, German, French, Swedish, Finnish, Danish, Norwegian (one pack for Bokmål and Nynorsk), Dutch, Italian and Portuguese. A track that names no language is never guessed at; VobSub, DVB and a subtitle file beside the film are not read.
- **Only an ask for the text makes it.** Listing a film's tracks queues nothing. The first ask queues one subtitle job, under the key of its object, which many asks, replicas and workers share; every ask after takes the stored object.
- **One WebVTT object for each version of the file, reading version and PGS stream:** `subtitles/<film>/<hash of the file's ETag>/<stream>.ocr<N>.vtt`, put once, after the whole track has been read and every check has passed. A run that fails puts nothing, so a part of the text is never served as the whole. `N` is `subtitles.OCRVersion`: any change to what the same pictures read as (the decoder, the picture drawn for Tesseract, Tesseract or its packs, the cleaning of the text) raises it, the next ask reads again, and the sweep removes the old object.
- **A film whose cue points lead to the track is read by ranged reads,** four points at a time, pinned to the file's version: 16 KiB from each point's block with the first 32 bytes of its cluster (and, where a CRC-32 or Void there runs past them, a read on from its end, at most four times, to the Timestamp), then the rest of a block that is longer. The film is never read whole. A Matroska reading that kept no cue points for the track is checked against the film's head and Cues, a short read, before the film is taken to have none.
- **Any other film is read once, whole, through ffmpeg:** it copies the track into a `.sup` file of the run's own in `/tmp`, which the same decoder reads and the run removes. The log's `cause` says why the ranged path was not taken: `not-matroska`, `no-cues`, `video-only-cues`, `chained-seekhead`, `dangling-seekhead`, `unsupported-encoding`, `no-relative-positions` or `over-limit`.
- **A film cut short is refused on either path.** On the ranged path each cue point has to lead to a block of the track at the time it says. The whole-film read first compares the size the Segment declares with the file's, because ffmpeg reads a cut film as far as it goes and says nothing: a byte or two after the Segment is tolerated, and a Segment of unknown size has nothing to compare, so a film cut short that way is read as far as it goes.
- **Its decoder is not the one viewers' bitmaps use.** That one shows the window a viewer asked for and skips what it cannot read. This one has to tell a whole track from a damaged one, so it reads every display set in order, carries the epoch's objects and palettes, and refuses a track whose structure breaks: a segment running past its block, an object never defined, a composition number that skips forward or turns back to anything but zero (unless every object shown is forced), or time that turns back, a display set earlier than the one before it.
- **A picture that cannot be read costs its cue, and so does a cue with no time on screen** (the next display set came at the moment it appeared, or it was over before the film began), counted in the log. A track that loses more than one cue in a hundred (a picture that cannot be decoded, or is past the bounds of a bitmap: 4,096 on a side, 2,073,600 pixels, or one shown for no time) is refused, and so is one in which no cue held any text, which a track with no cue is: an empty WebVTT is never stored. So are one of more than 100,000 cues, counted as each begins, and one whose text passes 16 MiB, counted as each run of pictures is read; the refusal comes at once, before the rest of the film is. A cue in which Tesseract reads nothing is left out, not lost.
- **Cue times are on the clock of the text tracks:** the film's start time is taken off, so a cue at the film's first moment is at zero.
- **What Tesseract is given is each cue's objects drawn top to bottom,** in grey on white with a margin, light text turned dark. Dark text in a light outline is not read. The text is cleaned (blank lines, control characters, a lone bar read as a capital I) and written with `&`, `<` and `>` escaped, with no style.
- **Tesseract is a child of the worker:** a static binary built from pinned upstream sources into the image, with one thread, no URL or archive input and the eleven language packs of `tessdata_fast` (see [installing.md](../operating/installing.md#the-server-image)). One language, `--oem 1 --psm 6`, a private temporary folder, nice 19, 1 GiB of address space, and 10 s for a run, with 5 s more for each megapixel it reads. A job has at most two children at once, each reading up to 100 pictures or 8 MiB of them; at most three runs of pictures wait in memory. A worker that has no binary or pack fails the job before it reads any of the film.
- **A failure is the derived track's alone.** The PGS track stays listed and playable and is never marked unreadable. A failure that is the film's own (damaged or cut short, too many cues lost, no text, a limit passed) is remembered by the job's row for a day, and every ask is refused from it until the file changes; any other (the store, a missing binary or pack, a timeout, a signal) is remembered for 30 s as for a text track. A stored object that has gone missing is made again by the first ask after its job's row is 30 s old.
- **Counted and logged:** `text derivation ended` gives `path`, `cause`, film bytes and reads, cue points, display sets, cues, cues lost to a picture that cannot be read, to one too large and to one shown for no time, cues left empty, cues written and the time the children ran. `jellyscale_text_derivations_total` and `jellyscale_text_derivation_film_bytes_total` count them ([installing.md](../operating/installing.md#metrics)).
- **Cost:** ranged, at least 16 KiB of the film for each display set of the track, more where blocks lie within 64 KiB of each other and are read as one; otherwise the whole film once, as a text track costs, and the PGS track itself on `/tmp` while it is read. Measured with Tesseract 5.5.6 in the worker image, on a synthetic English track of 3,000 cues (one or two lines of 40 px text on a 1,920×1,080 canvas), in a container held to 2 of 16 CPUs: 9 s, 17 CPU-seconds in the children, a peak of 31 MiB above its start in the worker process. A child's peak is 20 to 49 MiB by pack (French least, Finnish most) for 100 pictures, 40 MiB for one page of dense English text of 1.7 megapixels, and it takes 0.6 to 1.2 CPU-seconds for 100 pictures. A derivation then holds about 70 to 130 MiB by pack, against the 100 MiB a subtitle extraction is priced at ([workers.md](workers.md)).
- **Not measured:** how well a film's own pictures are read. The tests read synthetic ones, which shows the path works and not how accurate the text is; the contract marks the track `derived`, as text a machine read.

## Drawing text into the picture

- **Only when the player can show a subtitle no other way.** A different drawn track, or none, is a different spec.
- **The cue times are moved later by the film's start time**, because the encode keeps the film's clock and extraction does not. A restart at any segment then draws the same text at the same moments, including for a film that starts 7.5 s late.
- **No viewer's text reaches ffmpeg's arguments:** the track is a number and the file name is fixed.
- **The first draw of a track waits for its extraction**, holding its room on the worker; it gives up if nobody is watching.
