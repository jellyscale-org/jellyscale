# What players were seen to do

Observations of real players, each with the version it was seen on. A design that depends on a player's behaviour cites a line here or adds one. Nothing here is a requirement, and a line about a player Octave doesn't use is kept only because the mechanism may recur.

**Not observed at all:** Apple's AVPlayer. A real TV: the Android lines below are from emulators. Safari. A converted film from jellyscale's own server in any player other than hls.js in Chromium, Firefox and a real phone (one re-encoded Dolby Vision film below) and Media3, and in those only as below.

## A film jellyscale sends as it is

Seen on 2026-12-04, all on one workstation with the server on the same machine, with generated films (`tools/devserver` and the browser tier). Media3 ExoPlayer 1.11.1, progressive source, on Android TV and Android phone emulators (API 36, software rendering), in the test app of `spikes/pathsecret`, at `http://10.0.2.2:<port>` with a native sign-in's link and nothing else. Chrome Headless Shell 159 and Firefox 159 (Playwright), each its own `<video>` element with a web sign-in. The Android films were H.264 and AAC, the browser films AV1 and Opus, all in MP4 unless said.

**Play, seek and a 30-minute pause**

- **All four play and seek.** A seek past what is buffered is one new range request.
- **All four came through a real 30-minute pause,** reporting every 10 s, then played on and seeked. None made a new media request during the pause. Firefox ran at the plain address, Chromium behind a proxy that ends HTTPS and rewrites `Host`.
- **Media3's open response was cut during a pause and it carried on.** On the phone it ended short 8 s after resuming (`unexpected end of stream`, a load error); Media3 asked again from where it was, with no player error. The TV emulator showed no load error. Likely the 30 s stalled-send cut, not checked in a server log.

**A playback that ends, or a device that is signed out, while playing**

The reason reaches the app only through its report: `410 playback-ended` (`play-again`), or `401 not-signed-in` (`sign-in`), at the next report. The player only ever learns that its link failed, later, and the same way for both.

- **Media3 plays on from its buffer, then gives a player error.** It saw the open response end short, then asked again about every 5 s and was answered 410. When the buffer ran out, 65 to 67 s after the end, it raised `ERROR_CODE_IO_BAD_HTTP_STATUS` (2004) and went idle. A later seek did nothing. A refused link opened in a new player raised the same error after 4 requests, about 3 s. This differs from the HLS run below, where no player error came.
- **Chromium raises `MEDIA_ERR_NETWORK` (2) and pauses,** 26 to 29 s after the end, with some of its buffer unplayed (3 s in one run, 18 s in the other). The message is `PIPELINE_ERROR_READ`.
- **Firefox raises `MEDIA_ERR_NETWORK` (2) but keeps playing what it holds,** then stops with `paused` still false. The error came 26 to 50 s after the end, and 32 to 55 s of picture followed it.
- **After the error, neither browser asks again.** A seek moves `currentTime` and nothing else happens.

**How each counts a film's clock** (films made to start at 2 s)

- **Media3 counts on the film's own clock,** MKV and MP4: position 30 s shows the frame 28 s into the picture, and playback starts at position 2 s. `startMs`, chapters and reports need no change. Its duration was the clock's end: 62.0 s for both.
- **Chromium counts on the film's own clock too,** MP4 and WebM. Its duration was 60.02 s for the MP4 and 62.0 s for the WebM.
- **Firefox counts a WebM from zero,** so an app adds `fileStartMs`.
- **Firefox is wrong on an MP4 that starts late** (an empty edit; AV1, H.264 and VP9): position 30 s showed the frame 24.17 s into the picture, and `buffered` began at 5.8 s. An MP4 starting at zero (H.264, VP9) was right. The one AV1 file tried at zero, a remux of a late one, was 0.8 s off; cause not known.

**Time to the first picture** (logged, never judged)

| Player | Measured | Times |
|---|---|---|
| Media3, Android TV emulator | link handed to the player until the first frame; Play itself took 10 to 18 ms | 0.76 to 0.94 s (40-minute film), 0.37 to 0.38 s (1-minute films) |
| Media3, Android phone emulator | the same | 0.75 to 1.03 s (40-minute film), 1.3 to 1.5 s (1-minute films, first run after boot) |
| Firefox | Play pressed until the first frame, 6 s film | 34 and 39 ms plain; 38 and 32 ms behind HTTPS (desktop and phone size) |
| Chromium | the same | 44 and 45 ms plain; 41 and 39 ms behind HTTPS |
| Firefox, Chromium | 20-minute film, desktop size | 52 to 57 ms (Firefox, plain); 78 to 105 ms (Chromium, HTTPS) |

## A converted film that changes to an encode mid-film

Seen on 2026-12-06 on one workstation, with the server's own api, worker and stream roles on the same machine and generated films whose keyframe index was made wrong at 12 s, so that the copy failed at the end of its third segment and the stream went on as an encode of the same codec from segment 2 (8 s). The server's log said so once for each playback, and the index was found wrong.

- **hls.js 1.7.4 in Chromium and Firefox played through the change and through seeks across it, with no error at all** (Playwright 1.65.2's Chromium headless shell and Firefox, desktop and phone sizes, `internal/playback`, browser tier). The film was 24 s of AV1 and Opus in Matroska, sent with its picture as it is and its sound copied, AV1 again after the change. It played from 0 through the change to 14 s, seeked ahead to 20 s, then back to 6 s and through the change again to 10 s. hls.js reported no error, fatal or not, and the element no dropped frame; the level was `av01.0.00M.08` and `opus`.
- **Media3 ExoPlayer 1.11.1 played through the change and through seeks ahead and back across it, with no load error and no player error** (the test app of `spikes/pathsecret`, HLS source, on an Android TV emulator, API 36, system image `BT2A.260319.001`, emulator 37.3.10, software rendering, through `adb reverse`; ffmpeg 9.1 on the server). The films were H.264 and AAC in Matroska, sent with the picture as it is and the sound copied (`c2.goldfish.h264.decoder`, `c2.android.aac.decoder`). A 60 s film played from 0 through the change to 26 s; Media3 had buffered all of it by then, so its seeks to 40 s and back to 6 s asked nothing new and played on. A 300 s film played through the change to 16 s, then a seek to 240 s, past Media3's buffer and the encode's reach, showed a picture about 0.2 s later from an encode the seek started there; a seek back to 236 s, one segment, started another encode there and played on across the seam at 240 s to 249 s.
- **Not seen:** whether sound was heard, or in step, across the change or the seam (the emulator had no sound output; the sound's continuity is checked from the segments in `internal/playback`'s fallback check); Media3 on a phone emulator or real hardware; an HEVC or open-GOP film in a player; HDR.

## A re-encoded film shared across workers

Seen on 2026-12-08 on one workstation against the real `api`, `stream` and two `worker` roles (2.72 cores each, paced at 0.85× real time so neither keeps up alone), playing a 40 s generated 4K HDR10 HEVC film (`3840x2160`, 24 fps, AAC stereo) re-encoded and tone mapped to 1080p H.264 SDR (`avc1.640028,mp4a.40.2`, cost 3.2). In every run, worker A produced segments `[0..4)` and `[8..10)` and worker B produced the helper chunk `[4..8)`, creating a worker-to-worker join at 16 s.

- **hls.js 1.7.4 in Chromium 158.0.8127.107** played continuously across the 16 s worker join to 24.96 s (`1920x1080`, 603 total video frames, 2 dropped frames under software decode, single continuous buffer `[0.08, 40.08]`, 0 fatal errors). Three early non-fatal `bufferStalledError` events occurred at 3.95 s, 7.98 s and 11.97 s while worker A alone encoded the initial chunk at 0.85×; once the helper chunk landed at 16 s, zero stalls and zero errors occurred across the join.
- **Media3 ExoPlayer 1.11.1 on an Android TV emulator** (API 36, `android-tv` x86_64, software rendering, `c2.goldfish.h264.decoder`, `c2.android.aac.decoder`, via `adb reverse`) showed `VIDEO 1920x1080` (first frame 7.29 s after link) and played across the 16 s worker join to 25.79 s (`buffered=40000`) with 0 player errors and 0 load errors.
- **Media3 ExoPlayer 1.11.1 on an Android phone emulator** (API 36, `google_apis_playstore` x86_64, `pixel_6`, software rendering, via `adb reverse`) played across the 16 s worker join to 24.29 s (`buffered=40000`) with 0 player errors and 0 load errors.
- **Not seen:** real TV or phone hardware decoders; audible sound continuity on the emulators (host had no audio output); Apple AVPlayer or Safari; Firefox.

## A re-encoded Dolby Vision film on a real phone

Seen on 2026-12-07 on the test installation: a 2160p HEVC Main10 Dolby Vision profile 8 film that the device could not play as it was. The server sent a 1920×1080 standard-range re-encode, with `range-not-played`, `fewer-lines` and `standard-range` in the decision line, and admitted it twice with that plan. The viewer reported that the picture looked right (no wrong colour cast), that the app showed the re-encoded size and range with the reasons, and that playback ran on. This is the owner's own eye observation on their phone, not an emulator, and no film title, personal detail or installation address is kept here.

**Tone mapping on a real screen:** the same demanding HDR10+ film was refused at Play until the worker's learned capacity recovered, then played. The viewer reported that the picture looked right (no wrong colour cast), that the app showed the conversion with its reasons, and that playback ran on without a freeze. This is an owner observation on their own screen, not an emulator; no film title, personal detail or installation address is kept here.

**Moving between 4K UHD films:** on 2026-12-08, the owner navigated from one 4K UHD film to another on the test installation and playback started seamlessly on each one tried. The device and app are not recorded here, and no film title or personal detail is kept.

**Jumps inside a converted film:** on the same installation, a converted 4K film on a mobile browser was jumped forward several times; the first jump worked, and after a later jump the playback ended `conversion-stopped` and the next Play was refused `machines-too-slow`. The app showed generic device wording. No title, personal detail or installation address is kept here.

## A WebM or QuickTime film on Media3

Seen on 2026-12-05: Media3 ExoPlayer 1.11.1, progressive source, the test app of `spikes/pathsecret`, on an Android TV emulator (system image `BT2A.260319.001`) and an Android phone emulator (`BE2A.250530.026.D1`), both API 36, emulator 37.3.10, software rendering, no sound output on the host. The server was `tools/devserver` on the same machine, reached through `adb reverse`; the films were generated by ffmpeg 9.1 (five minutes, 1280x720, 24 fps, SDR, 8-bit, mono sound) and added to its collection for the run. Play was called from the machine with a phone sign-in, for both emulators, and the player was handed only the link.

| Film | Sent as | Picture and sound | Decoders, the same on both |
|---|---|---|---|
| WebM | `video/webm` | VP9 profile 0, Opus | `c2.goldfish.vp9`, `c2.android.opus` |
| WebM named `.mkv` | `video/webm` | AV1 Main, Opus | `c2.android.av1-dav1d`, `c2.android.opus` |
| WebM | `video/webm` | VP8, Vorbis | `c2.goldfish.vp8`, `c2.android.vorbis` |
| QuickTime | `video/quicktime` | H.264 High, AAC LC | `c2.goldfish.h264`, `c2.android.aac` |
| QuickTime | `video/quicktime` | H.264 High, PCM 16-bit little-endian | `c2.goldfish.h264`; no sound decoder (`audio/raw`) |
| QuickTime | `video/quicktime` | HEVC Main (`hvc1`), AAC LC | `c2.goldfish.hevc`, `c2.android.aac` |

- **All six played as they are on both,** with no player error and no load error. Each was offered once to a statement listing its own kind (`webm`, `mov`) or the wider one (`mkv`, `mp4`), and the other on the other emulator.
- **Seeks landed on the exact picture.** Each film was seeked to 240 s and then back to 30 s, paused: the frame's own clock read `00:04:00.000` and `00:00:30.000` in all 24 screenshots. It then played on, and the position and sound position advanced.
- **The index was at the end of every file,** as ffmpeg writes both by default (Matroska `Cues`; `moov` after `mdat`).
- **Media3 names the container by its family:** `video/webm` for the WebM films, `video/mp4` for the QuickTime ones. Duration was 300.00 to 300.01 s.
- **First picture** (logged, never judged): 0.28 to 0.53 s on the TV, 0.49 to 0.89 s on the phone.
- **What did not work:** nothing tried failed.
- **Not tried:** a real TV or phone, so no hardware decoder; whether sound is heard or in step with the picture; VP9 or AV1 in 10 bits or HDR; more than one sound channel; more than one sound track; subtitles; ProRes and other camera or editing formats in QuickTime; a QuickTime file whose clock starts late; a pause; a TV's own sign-in; what the byte ranges of a seek were.

## Android: Media3 ExoPlayer 1.11.1

One run on an Android TV emulator (API 36) against a stand-in server (`spikes/pathsecret`).

- **A link with its secret in the path, and relative links inside its playlists, needs no header or query credential.** Every media request arrived with neither.
- **It survived a real 30-minute pause and then a seek.** The player made no request at all during the pause.
- **A refused link does not surface as a player error.** After the server answered 410, the player reported two load errors and then stayed buffering with no picture, with no player error within 90 s. An app must watch load errors, or its own deadline, to notice that a playback has ended.

## Browsers: hls.js and Chromium

- **A request with no first byte after 10 s is abandoned and asked again**, up to 4 more times, then it is fatal (hls.js 1.6.16 defaults). So a server that is slow gets a retry; the buffer drains meanwhile.
- **An error answer is retried up to 6 times by hls.js itself**, but an app's own error handler can end playback on the first one. The earlier web client did: any answer of 400 or above destroyed its player. So never answer an error for something that will pass.
- **A failed segment before playback began** made that client ask for the stream again with no limit: a failing stream became a request storm. **After playback began** it dropped the stream: a frozen picture and no message.
- **A media segment that begins with its own init data is taken as a new init** (hls.js 1.6.16, Chrome). This is what lets a stream change encoder settings mid-stream.
- **The buffer is typed by the codec the playlist names.** Chrome refused an H.264 segment appended to a buffer typed AV1, as a fatal error.
- **Segments of two x264 presets under one init segment failed to decode** in Chromium.
- **A 10-bit HDR AV1 stream switched to a re-encode of the same kind and back** without error in Chromium.
- **Chromium plays AV1 in software, and HEVC only with a hardware decoder.**
- **A `<video>` element can't send headers**, and a browser playing a file directly plays only its default audio track.
- **A `<video>` element played a whole MP4 (AV1 and Opus) as it is from a link that carries its own permission,** in Playwright's Chromium (Chrome Headless Shell) and Firefox, signed in on the web at a plain loopback address and behind an HTTPS proxy: it showed a picture, seeked to 4 s, and its next range request was answered 410 once the playback ended (`internal/playback`, browser tier). The page's own cookie went with the media requests and changed nothing. More above. Not tried: a hidden tab.
- **A `<video>` element played a WebM and a QuickTime file as they are, each sent with its own type and `nosniff`** (Playwright's Chromium 159 and Firefox 159, desktop and phone sizes, 2026-12-05, `internal/playback`, browser tier): a 6 s WebM of AV1 and Opus named `.mkv`, sent as `film.webm` and `video/webm`, and a 6 s QuickTime file (brand `qt  `) of H.264 Constrained Baseline and AAC named `.mp4`, sent as `film.mov` and `video/quicktime`, each showed a picture. `canPlayType("video/quicktime")` was empty in Chromium and not in Firefox, so a page that states containers from it lists `mov` only in Firefox; Chromium plays the file anyway, offered through `mp4`. Not seen: a QuickTime file whose clock starts late in Firefox, which is still refused as an MP4 is. Media3 is below.
- **How a browser's `<video>` counts a file whose own clock starts at 2 s** (Playwright's Chromium 159 and Firefox 159, AV1 and Opus, files ffmpeg 9.1 wrote, 2026-12-04). Chromium counts the file's own clock: `currentTime` opens at 1.993 and a point of the picture is at its time in the file, in WebM and MP4. Firefox counts from zero: `currentTime` opens at 0 and a point of the picture is at its time in the file less where the clock starts. So an app seeks Chromium to a chapter's `startMs`, and Firefox to `startMs - fileStartMs`. A file whose clock starts at zero reads the same in both.
- **Firefox and an MP4 that starts with an empty edit** (as above): with the movie's timescale at 1000, a picture change was seen about 0.11 s later than the rule above gives. With a movie timescale of 48000, which ffmpeg 9.1 chose by itself here, the picture came about 5.8 s late, after a seek too, and playback ran past the stated duration; Chromium played both correctly. A resume through Play lands late the same way: in a 40 s film whose picture changes 20 s in, a place 21 s in still showed the old picture in Firefox with a movie timescale of 48000, and the new one with 1000 and in Chromium with either (desktop and phone sizes, one throwaway run, 2026-12-04).
- **The cause is Mozilla bug 2071559:** Firefox reads the empty edit in the track's timescale, not the movie's. With a movie timescale of 48000 the picture plays about 5.8 s behind the sound for the whole film, after a frozen first frame (the plain file in Firefox does the same, seen 2026-12-05); with 1000, about 0.12 s. So the server refuses Firefox every MP4 whose clock starts late. An MP4 whose sound starts at zero and picture 1 s later: Firefox showed the picture 0.9 s ahead at movie timescale 1000 and 2.9 s behind at 48000; Chromium right (2026-12-05).
- **An MP4 whose clock starts at zero can be out of step too, and is not refused** (Playwright's Firefox 159 and Chromium 159, H.264 and AAC, 2026-12-05). With the sound at zero and the picture alone starting 1 s late, Chromium kept them together. Firefox showed the picture about 0.9 s ahead of the sound with a movie timescale of 1000, and about 2.9 s behind it with 48000 (files ffmpeg 9.1 wrote). A file GPAC's MP4Box wrote the same way (movie timescale 600, picture timescale 24) showed no picture change in 8 s.
- **MP4Box, not ffmpeg** (the same run): its MP4 starting at zero played in step in Firefox and seeks landed where they do in Chromium. Its MP4 with picture and sound both starting 2 s late showed no picture change in 8 s in Firefox, while the sound played.
- **Octave reports that Firefox plays a late-starting MP4 wrongly by itself** (Octave pull request 597, with short clips starting at 2 s; their observation, not seen here).
- **A browser's own `duration` can't be trusted for a file whose clock starts at 2 s** (6 s films, the same browsers, one throwaway run, 2026-12-04). For a WebM ffmpeg wrote, both said 8.0 s: the end on Chromium's clock, but 2 s too long in Firefox, which counts from zero. For an MP4, both said 6.0 s: right in Firefox, but Chromium's clock runs from 1.99 s to 8.01 s. So an app takes the length from `lengthMs`, and the end from `lengthMs` in Firefox and `fileStartMs + lengthMs` in Chromium.
- **Leaving a page that sends the last report and the end together,** the end arrived first in 2 of 3 runs, so the last position was refused (Octave Web's release build, headless Chromium 158, 2026-12-04, octave#583).
- **A browser's fetch has no timeout of its own:** Chromium held a subtitle request for 200 s and then took the answer.
- **Joins between two encoder runs** played with a continuous buffer and no dropped frames in hls.js 1.7.4 and Shaka, five streams each (`spikes/seam`).

## A worker lost mid-film, as a viewer sees it

In a browser, with the worker killed 1.6 s into playback (the least buffer there is): the picture of a re-encode stood still 2.5 to 2.8 s, a copy's 0.3 s. Later in a film, with a full buffer, nothing was seen. The player kept going because a silent request is retried.

## Shared re-encodes: what is still not observed

- **A 410 while the picture still moves was seen at the media link, not in an app UI.** After the server answered 410, Media3 reported two load errors and stayed buffering with no picture; a playback that ends while playing gives the app the reason only at the next report, later still. No app UI was seen showing that reason while picture still moved. A check that expects one needs its own run.

## Other players

- **mpv and GStreamer** played five joined fMP4 streams each without error. mpv reported corrupt packets on MPEG-TS joins.
- **Redirects:** ffmpeg, mpv, GStreamer and Chromium all followed a redirect to a second origin. ffmpeg and mpv forwarded the `Authorization` header to it (`spikes/redirect`).
- **Players built on ExoPlayer in several third-party apps sent no credential on media requests.** A link that carries what it needs avoids depending on the player for that.
