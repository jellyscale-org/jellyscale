# What players were seen to do

Observations of real players, each with the version it was seen on. A design that depends on a player's behaviour cites a line here or adds one. Nothing here is a requirement, and a line about a player Octave doesn't use is kept only because the mechanism may recur.

**Not observed at all:** Apple's AVPlayer. Android's Media3 beyond the one test below. Any player on a real TV or phone. Any player on a film jellyscale's own server sent, other than the browsers below.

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
- **A `<video>` element played a whole MP4 (AV1 and Opus) as it is from a link that carries its own permission,** in Playwright's Chromium (Chrome Headless Shell) and Firefox, signed in on the web at a plain loopback address: it showed a picture, seeked to 4 s, and its next range request was answered 410 once the playback ended. The page's own cookie went with the media requests and changed nothing. Play to the first picture: Chromium 61 ms at desktop size and 51 ms at phone size, Firefox 43 and 42 ms, on one workstation with the server on the same machine (`internal/playback`, browser tier, 2026-12-04). Not tried: behind an HTTPS proxy, a hidden tab, a 30-minute pause.
- **How a browser's `<video>` counts a file whose own clock starts at 2 s** (Playwright's Chromium 159 and Firefox 159, AV1 and Opus, files ffmpeg 9.1 wrote, 2026-12-04). Chromium counts the file's own clock: `currentTime` opens at 1.993 and a point of the picture is at its time in the file, in WebM and MP4. Firefox counts from zero: `currentTime` opens at 0 and a point of the picture is at its time in the file less where the clock starts. So an app seeks Chromium to a chapter's `startMs`, and Firefox to `startMs - fileStartMs`. A file whose clock starts at zero reads the same in both.
- **Firefox and an MP4 that starts with an empty edit** (as above): with the movie's timescale at 1000, a picture change was seen about 0.11 s later than the rule above gives. With a movie timescale of 48000, which ffmpeg 9.1 chose by itself here, the picture came about 5.8 s late, after a seek too, and playback ran past the stated duration; Chromium played both correctly. A resume through Play lands late the same way: in a 40 s film whose picture changes 20 s in, a place 21 s in still showed the old picture in Firefox with a movie timescale of 48000, and the new one with 1000 and in Chromium with either (desktop and phone sizes, one throwaway run, 2026-12-04).
- **A browser's own `duration` can't be trusted for a file whose clock starts at 2 s** (6 s films, the same browsers, one throwaway run, 2026-12-04). For a WebM ffmpeg wrote, both said 8.0 s: the end on Chromium's clock, but 2 s too long in Firefox, which counts from zero. For an MP4, both said 6.0 s: right in Firefox, but Chromium's clock runs from 1.99 s to 8.01 s. So an app takes the length from `lengthMs`, and the end from `lengthMs` in Firefox and `fileStartMs + lengthMs` in Chromium.
- **A browser's fetch has no timeout of its own:** Chromium held a subtitle request for 200 s and then took the answer.
- **Joins between two encoder runs** played with a continuous buffer and no dropped frames in hls.js 1.7.4 and Shaka, five streams each (`spikes/seam`).

## A worker lost mid-film, as a viewer sees it

In a browser, with the worker killed 1.6 s into playback (the least buffer there is): the picture of a re-encode stood still 2.5 to 2.8 s, a copy's 0.3 s. Later in a film, with a full buffer, nothing was seen. The player kept going because a silent request is retried.

## Other players

- **mpv and GStreamer** played five joined fMP4 streams each without error. mpv reported corrupt packets on MPEG-TS joins.
- **Redirects:** ffmpeg, mpv, GStreamer and Chromium all followed a redirect to a second origin. ffmpeg and mpv forwarded the `Authorization` header to it (`spikes/redirect`).
- **Players built on ExoPlayer in several third-party apps sent no credential on media requests.** A link that carries what it needs avoids depending on the player for that.
