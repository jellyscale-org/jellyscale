# Image-subtitle fixtures

Plain files for building and testing image-subtitle (bitmap cue) delivery in an app before a server serves it. Nothing here needs a running server: serve the files, or read them in tests.

The schema is in `playback.json` (`DeviceStatement.subtitles`, `TrackDelivery`) and the two live operations, `getPlaybackBitmapManifest` and `getPlaybackBitmapWindow`, are in `bitmap.json`. A serving server lists `device.subtitles` among `startPlayback`'s optional fields and serves both operations; an older server lists neither, so no app sends the declaration and every answer is as it was.

## The gate

An app sends `device.subtitles` only when identity lists it, and identity lists it only on a server that also serves the two bitmap operations. `identity-gate-open.json` is what a serving server adds to `GET /api`; a real answer lists every operation and optional field.

What an app that sends it is given:

- `externalText: ["webvtt"]`: a text file beside the film is delivered as WebVTT, at `selected.vtt`.
- `externalBitmap: ["bitmap-cues-png"]`: a picture subtitle is delivered as `bitmap-cues`, picked or offered, except that on `file` delivery an embedded picture subtitle whose format is listed for the file's container in `device.file.subtitlesByContainer` (or in `device.file.subtitles` when omitted) and not named in `cannotPlay` stays `in-file` with its `fileOrder`. Its `link` is the manifest, `/subtitles/{trackId}/bitmap/manifest.json`; its window packs are at `/subtitles/{trackId}/bitmap/windows/{window}.pack`, beside it under `bitmap/`.
- A format the app does not list is never delivered to it.
- A track the app has not picked is never `webvtt`: it has no link or, if it is a picture track and the app listed `bitmap-cues-png`, a `bitmap-cues` link as an offer.
- Nothing here asks the server to burn a subtitle into the picture.

Reading a manifest or a pack never holds up the start of playback or a seek: start the film, and draw the subtitle when it is ready.

## Cases

`cases.json` pairs what the app sends with the answer file (`playback-*.json`) and what the app then fetches. Track and film ids and lengths are illustrative. Every `bitmap-cues` link in an answer serves that case's `bitmap` set, whatever its track id.

| case | the app sends | the answer | the app fetches |
| --- | --- | --- | --- |
| `undeclared-text` | no `device.subtitles`; picks a text track | WebVTT at `selected.vtt`; other tracks `unavailable` | `selected.vtt` |
| `undeclared-none` | no `device.subtitles`; picks nothing | no link at all | nothing |
| `text-beside-film` | `externalText`; picks the text file beside the film | WebVTT at `selected.vtt` | `selected.vtt` |
| `picture-pick` | both lists; picks a picture track | `bitmap-cues` with its manifest link, and no link on any other track; `fileStartMs` is 7500 | the manifest, then each cue's window pack (`bitmap/hd`) |
| `picture-pick-small-tv` | the same | the same, resuming at the start of the third window | the same (`bitmap/tv-small-memory`) |
| `offers-text-pick` | both lists; picks text | WebVTT, and both picture tracks as `bitmap-cues` offers | `selected.vtt`; a picture track's manifest only when the viewer switches to it (`bitmap/sd`) |
| `offers-no-pick` | both lists; picks nothing | both picture tracks as offers; no text track linked | nothing until the viewer picks one |

An offer is a link on a track the viewer has not picked, to switch to it without a new Play. It changes only which subtitle the app draws, over an unchanged stream; an app fetches only the links of the track it shows and of the one it switches to. Without offers only the picked track has a link (`picture-pick`), so an app handles both. Switching audio is not covered: it changes what the stream carries, and an offer never does.

An app built before this never sends `device.subtitles`, so a server never answers it with `bitmap-cues` or an offer. `shippedFetch` in `cases.json` is what an app that fetches every `webvtt` link it is given would fetch if such an answer, or an identity with the new entries, reached it anyway: nothing from `picture-pick`, whose pick is a picture, and nothing from `undeclared-none` or `offers-no-pick`, where nothing is picked and so no text track has a link. It ignores what it does not know.

To serve a case: answer Play with its answer file, then serve its `bitmap` set's `manifest.json` at the manifest link and `windows/N.pack` at `bitmap/windows/N.pack` as `application/octet-stream`.

## The cue clock

Manifest times count from `fileStartMs`, as `selected.vtt` times do. The cue clock is:

- HLS: position + `streamStartMs` − `fileStartMs`.
- A file, in a player whose position opens at the file's own clock (Chromium, as the repository's browser tests show): position − `fileStartMs`.
- A file, in a player that counts from 0 (Firefox): position.

The `clock` rows in `cases.json` are worked examples. The rows that name a player (`offers-text-pick`) stand only on those browser tests, which play synthetic MP4 and WebM films whose clocks start at 0 or 2 s in Chromium and Firefox (`clockBasis`). Media3, AVPlayer, Matroska files and real films are not checked: check a player on a file whose clock starts late (`fileStartMs` above 0) before relying on a row.

A cue shows from `startMs` up to, not including, `endMs`. Draw every cue whose span holds the clock, in manifest order; a cue with no objects shows nothing, and back-to-back cues replace each other with no clear between. Scale each axis from `canvas` to the picture on its own.

## Windows

A window is 300000 ms of the cue clock. A cue is in the window its `startMs` falls in, even when it ends in the next: `bitmap/hd` cue 8 starts at 299000 ms in window 0 and shows until 301500 ms, so at 300500 ms it is drawn from window 0's pack. After a seek into window n, ask for the pack of window n−1 as well when a cue starting there is still showing.

- `readyWindows` lists the windows whose cues the manifest holds. A window is added once its pack answers 200, and the next manifest lists its cues.
- A film with no length has `windowCount` 0, `readyWindows: []` and `complete: true`. A track with no cue has `cues: []`, and every window's pack is an empty body: window 1 of `bitmap/gap` is such a pack, 0 bytes with status 200.
- `forced` on the track and on a cue are independent, and the server lists every cue whatever its flag: `bitmap/hd` cue 3 is forced in a track that is not.
- A `trackId` is the id exactly as `subtitles[].trackId` of the answer gives it: a track-list UUID, a dot, and a whole number from 0 with no sign or leading zero. An app never builds one.

## Waiting

A manifest or pack the server has not read yet is answered `503 unavailable` with `Retry-After: 1` at once (`refusal-manifest-not-ready.json`, `refusal-window-not-ready.json`); the request is never held open, so an app's own fetch timeout bounds one request, not the wait: a web client that gives up on an external subtitle fetch after 10 s is never left on a single request. Ask again after `Retry-After`; a `503` without one may not pass soon, so the app's own pause decides. Limit the whole wait yourself and show no subtitle when it runs out.

A manifest with `complete: false` lists only the cues of `readyWindows`: ask for the pack of the window the player needs, which the server then reads next. `manifest-progressive.json` (`hd`, `sd`) is that manifest with only window 0 ready.

The other refusals are `refusal-bitmap-not-offered.json` (a release that does not serve this), `refusal-bitmap-track-unavailable.json` (a track not delivered as cues), `refusal-bitmap-track-not-found.json` (a track the playback does not list), `refusal-window-invalid.json`, and `refusal-playback-ended.json` (`410`: every link the playback gave is refused, the packs too; play again for new ones).

## Memory

A window is 300000 ms. Packs measured on real films were up to 2.4 MiB and usually 0.15 to 1 MiB: sizes to plan for, not limits. Decode a cue's PNG when it shows and let the picture go; keep two or three packs, about 8 MiB compressed, rather than decoded pictures. `bitmap/tv-small-memory` shows why: four windows of about 35 KB packed and 39 MiB decoded each, more than a thousand times the pack, in wide pictures that are mostly transparent.

## Files

- `bitmap/hd` (1920×1038, 13 cues: one at 0 and one ending 500 ms before the end, back-to-back cues, a forced cue, top and bottom objects together, overlapping cues, a cue with no objects, one that starts in window 0 and ends in window 1), `bitmap/sd` (720×480, a forced track), `bitmap/gap` (1280×720, two cues in three windows, the middle pack empty) and `bitmap/tv-small-memory` (1920×1080, 96 cues). Each has `manifest.json`, `windows/N.pack` and `expected-cues.json`.
- A `.pack` holds the PNGs of a window's cue objects one after another, in cue order; an object is the bytes `off` to `off+len`.
- `expected-cues.json` gives each object's opaque pixel count and the SHA-256 of its decoded pixels: straight (not premultiplied) RGBA, four bytes a pixel, row by row from the top, a transparent pixel as 0,0,0,0. A platform that stores pixels premultiplied converts back before it hashes. It also gives the cues shown at chosen cue-clock times (`probes`), and the scaling from the canvas to the picture as the player shows it, which need not be the canvas's shape (`sd` is shown at 16:9; `hd` at sizes of its own shape).
- `png/` holds one picture as an 8-bit indexed PNG with its transparency in a `tRNS` chunk and as 8-bit RGBA; a decoder must read both. Its edges are partly transparent, black and white at half alpha, which every platform gets back exactly; `png/expected.json` holds its size, its pixel counts and the hash. The cue pictures have only fully transparent or fully opaque pixels. All pictures are synthetic text.
