# Image-subtitle fixtures

Plain files for building and testing image-subtitle (bitmap cue) delivery in an app before a server serves it. Nothing here needs a running server: serve the files, or read them in tests.

The schema is in `playback.json` (`DeviceStatement.subtitles`, `TrackDelivery`). The two operations wait in `bitmap-operations.json` here and join the contract, with their handlers, when a server serves them. Until then `GET /api` lists neither `device.subtitles` among `startPlayback`'s optional fields nor those operations, so no app sends the declaration and every answer is as it was.

## The gate

An app sends `device.subtitles` only when identity lists it. `identity-gate-open.json` is what a serving server adds to `GET /api`; a real answer lists every operation and optional field.

- `externalText: ["webvtt"]`: a text file beside the film is delivered as WebVTT, at `selected.vtt`.
- `externalBitmap: ["bitmap-cues-png"]`: a picture subtitle is delivered as `bitmap-cues`. Its `link` is the manifest, `/subtitles/{trackId}/bitmap/manifest.json`; its window packs are at `/bitmap/windows/{window}.pack`.

A format an app does not list is never delivered to it, and nothing here asks the server to burn a subtitle into the picture.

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
| `offers-no-pick` | both lists; picks nothing | both picture tracks as offers | nothing until the viewer picks one |

An offer is a link on a track the viewer has not picked, to switch to it without a new Play. It changes only which subtitle the app draws, over an unchanged stream; an app fetches only the links of the track it shows and of the one it switches to. Without offers only the picked track has a link (`picture-pick`), so an app handles both. Switching audio is not covered: it changes what the stream carries, and an offer never does.

An app built before this never sends `device.subtitles`, so a server never answers it with `bitmap-cues` or an offer. `shippedFetch` in `cases.json` is what an app that reads only the picked track's `webvtt` link would fetch if such an answer, or an identity with the new entries, reached it anyway: nothing from `picture-pick`, whose pick is a picture. It ignores what it does not know.

To serve a case: answer Play with its answer file, then serve its `bitmap` set's `manifest.json` at the manifest link and `windows/N.pack` at `bitmap/windows/N.pack` as `application/octet-stream`.

## The cue clock

Manifest times count from `fileStartMs`, as `selected.vtt` times do. The cue clock is:

- HLS: position + `streamStartMs` − `fileStartMs`.
- A file, in a player whose position opens at the file's own clock (Chromium, as the repository's browser tests show): position − `fileStartMs`.
- A file, in a player that counts from 0 (Firefox): position.

Check any other player on a file whose clock starts late (`fileStartMs` above 0) before relying on a row. The `clock` rows in `cases.json` are worked examples.

A cue shows from `startMs` up to, not including, `endMs`. Draw every cue whose span holds the clock, in manifest order; a cue with no objects shows nothing, and back-to-back cues replace each other with no clear between. Scale each axis from `canvas` to the picture on its own.

## Waiting

A manifest or pack the server has not read yet is answered `503 unavailable` with `Retry-After: 1` at once (`refusal-manifest-not-ready.json`, `refusal-window-not-ready.json`); the request is never held open, so an app's own fetch timeout bounds one request, not the wait: a web client that gives up on an external subtitle fetch after 10 s is never left on a single request. A manifest with `complete: false` lists only the cues of `readyWindows`: ask for the pack of the window the player needs, which the server then reads next. `manifest-progressive.json` (`hd`, `sd`) is that manifest with only window 0 ready. The other refusals are `refusal-bitmap-not-offered.json` (a release that does not serve this), `refusal-bitmap-track-unavailable.json` (a track not delivered as cues), `refusal-bitmap-track-not-found.json` (a track the playback does not list) and `refusal-window-invalid.json`.

## Memory

A window is 300000 ms. Packs measured on real films were up to 2.4 MiB and usually 0.15 to 1 MiB: sizes to plan for, not limits. Decode a cue's PNG when it shows and let the picture go; keep two or three packs, about 8 MiB compressed, rather than decoded pictures. `bitmap/tv-small-memory` shows why: four windows of about 42 KB packed and 39 MiB decoded each, nearly a thousand times the pack.

## Files

- `bitmap/hd` (1920×1038, 13 cues: one at 0 and one ending 500 ms before the end, back-to-back cues, a forced cue, top and bottom objects together, overlapping cues, a cue with no objects, one that starts in window 0 and ends in window 1), `bitmap/sd` (720×480, a forced track) and `bitmap/tv-small-memory` (1920×1080, 96 cues). Each has `manifest.json`, `windows/N.pack` and `expected-cues.json`.
- A `.pack` holds the PNGs of a window's cue objects one after another, in cue order; an object is the bytes `off` to `off+len`.
- `expected-cues.json` gives each object's opaque pixel count and SHA-256 of its decoded pixels (not premultiplied; a transparent pixel is 0,0,0,0), the cues shown at chosen cue-clock times (`probes`), and the scaling from the canvas to the picture as the player shows it, which need not be the canvas's shape (`sd` is shown at 16:9; `hd` at sizes of its own shape).
- `png/` holds one picture as an 8-bit indexed PNG with its transparency in a `tRNS` chunk and as 8-bit RGBA; a decoder must read both. Pixels are fully transparent or fully opaque, and all pictures are synthetic text.
