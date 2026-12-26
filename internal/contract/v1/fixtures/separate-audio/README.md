# Separate video and audio fixtures

Plain files documenting the additive v1 contract for separate video and audio HLS delivery across Web, Android TV, and Apple profiles, plus combined-fallback and non-declaring cases. Nothing here needs a running server.

The schema additions live in `playback.json` (`DeviceStatement.hls.separateAudio`, `TrackDelivery.hlsRenditions`, `PlaybackReport.hlsRenditionId`, `PlaybackDelivery`, and the HLS operations `getPlaybackPlaylist`, `getPlaybackStreamPlaylist`, and `getPlaybackSegment`).

## Capability gate

- An app opts in by sending `device.hls.separateAudio: true` on `startPlayback` (or `getTitlePlayability`), only when `GET /api` lists `device.hls.separateAudio` under `startPlayback`'s `optionalFields`.
- Declaring `separateAudio: true` permits the server to deliver separate streams when beneficial; it never requires it. The server may still answer combined (`in-stream`, `p/index.m3u8`) for any playback (for example single-track remuxes or late- or early-starting copied audio).
- Apps that do not declare `device.hls.separateAudio` see no change in Play responses, playlists, or playback behavior (`undeclared/`).

## Stream names and media playlist shape

- `p`: combined picture and sound (unchanged).
- `v`: video-only stream.
- `a<n>`: audio-only stream (`a0`, `a1`, ...; non-negative integer without sign or leading zero).
- Clients read stream names from `main.m3u8` and never construct one themselves. Any stream name not listed in `main.m3u8` is answered `404 not-offered`.
- Every media playlist is a complete VOD playlist (`#EXT-X-PLAYLIST-TYPE:VOD`, `#EXT-X-VERSION:7`, `#EXT-X-MAP:URI="init.mp4"`, all segments `0..N`, `#EXT-X-ENDLIST`) known before any segment is made.

## HLS audio grouping and stable identity

Every separate-audio multivariant playlist (`main.m3u8`) follows these rules for interoperability across RFC 8216bis, `hls.js`, AVPlayer, and Android Media3 (`HlsPlaylistParser` / `HlsRedundantGroup`):

1. **Stable identity independent of display name:** Every `#EXT-X-MEDIA` entry carries `STABLE-RENDITION-ID` using only RFC 8216bis characters `[A-Za-z0-9+/=._-]`. For a single codec group, `STABLE-RENDITION-ID` equals `trackId` (`<uuid>.<index>`). When the same track appears in multiple compatible codec groups, each `#EXT-X-MEDIA` entry keeps a globally unique `STABLE-RENDITION-ID` (suffixed by codec, such as `<trackId>.eac3` vs `<trackId>.aac`) so Media3's `HlsRedundantGroup` never collapses distinct renditions across `GROUP-ID`s. Every `separate-stream` track in `Playback.audio[]` lists **all** of its playable `#EXT-X-MEDIA` entries across every codec group in `hlsRenditions[]` (each with `hlsRenditionId`, `groupId`, `name`, `codec`, and `channels`), ordered with the primary/default-group entry first (`hlsRenditions[0]`). Clients build the complete `STABLE-RENDITION-ID -> trackId` map from `Playback.audio[].hlsRenditions[]` so no playable rendition is orphaned in any codec group, and never match by display `NAME` alone (looking up `STABLE-RENDITION-ID` in the parsed playlist via the exact `(GROUP-ID, NAME)` pair, or matching `(NAME, codec/channels)` or the active rendition playlist URI against `hlsRenditions[]` when a player runtime does not expose `GROUP-ID` or `STABLE-RENDITION-ID` directly, is allowed).
2. **Unique display names per group and identical attributes across parallel groups:** Every `#EXT-X-MEDIA` entry inside a `GROUP-ID` has a distinct human-readable `NAME`. When multiple audio codec groups exist in the same playlist (RFC 8216bis §4.4.6.1.1), every group lists the same set of logical members, and corresponding members carry **identical** `NAME`, `LANGUAGE`, `DEFAULT`, `AUTOSELECT`, and `CHARACTERISTICS` — differences stay in `URI`, `CHANNELS`, and `STABLE-RENDITION-ID` (and `CODECS` on `#EXT-X-STREAM-INF`).
3. **Incompatible codecs never share a group:** Each compatible audio codec family gets its own `GROUP-ID` (`audio-aac` for `mp4a.40.2`, `audio-eac3` for `ec-3`, `audio-ac3` for `ac-3`), paired with its own `#EXT-X-STREAM-INF` declaring matching `CODECS` and `AUDIO`. When multiple codec groups share the same video stream (`android-tv/`, `apple/`), each group lists the same set of logical tracks.
4. **Excluded `new-play` tracks:** Tracks requiring a new Play (`delivery: "unavailable"`, `reason: "not-yet"`) never appear as `#EXT-X-MEDIA` entries in `main.m3u8` and carry no `hlsRenditions`.
5. **Selection, language, and accessibility attributes:** At most one entry per `GROUP-ID` has `DEFAULT=YES` (which also sets `AUTOSELECT=YES`), matching `selectedAudioTrackId`. Clients **MUST** select `selectedAudioTrackId`'s rendition before starting playback so player language autoselect does not silently pick another `AUTOSELECT=YES` track. Every audio `EXT-X-MEDIA` entry includes `LANGUAGE` as a BCP 47 (RFC 5646) tag mapped from stored ISO 639-3 codes (for example `eng` → `en`, `fra` → `fr`, preserving script/region subtags such as `por-BR` → `pt-BR`; `und` when unknown). `CHANNELS` carries the channel count, using uppercase `JOC` (such as `CHANNELS="16/JOC"`) for Dolby Digital Plus with Dolby Atmos (`apple/`). Commentary tracks set `AUTOSELECT=NO`. Audio-description tracks set `AUTOSELECT=YES` and `CHARACTERISTICS="public.accessibility.describes-video"`.
6. **Protocol version:** Multivariant and media playlists declare `#EXT-X-VERSION:7` (fMP4 with `#EXT-X-MAP`). `STABLE-RENDITION-ID` does not require `#EXT-X-VERSION:10` under RFC 8216bis compatibility rules, avoiding unnecessary rejection by strict version-7 parsers.

## Timeline, overlap, prefetch, and retry semantics

- **Shared timeline origin:** `streamStartMs` is the single timeline origin shared by `v` and every `separate-stream` audio track (`version clock = player position + streamStartMs`).
- **Alignment promises:** Segments `1..N` of every separate audio stream align within one audio frame of the corresponding video segment, share the video stream's `EXT-X-TARGETDURATION`, and converted audio tracks of the same codec share one deterministic sample grid.
- **Explicit non-promises:** No in-place or seamless switching is promised for late- or early-starting copied audio (stays combined in `p/index.m3u8`, with alternates listed as `delivery: "unavailable"`, `reason: "not-yet"`) or for mid-stream restarts of re-encoded variable-frame-rate video.
- **Brief two-audio overlap:** During an in-session switch, the client may fetch the incoming audio stream concurrently alongside the video stream and the outgoing audio stream. Failed or refused incoming audio leaves the outgoing audio playing undisturbed.
- **Bounded concurrent prefetch:** Clients keep a small in-flight request window per active stream (for example 1 to 2 segments) and never prefetch unselected `EXT-X-MEDIA` tracks before a switch or eagerly download an entire VOD playlist.
- **Retry-later vs final errors:** `503 unavailable` with `Retry-After` (`refusal-segment-retry-later.json`) is a transient wait that will pass; ask again after `Retry-After` while keeping buffered media playing. `410 playback-ended` (`refusal-playback-ended.json`) and `404 not-offered` (`refusal-stream-not-offered.json`) are final for that link or stream and must not be retried in a loop.
- **Switch reporting:** While playing `separate-stream`, the client sends the active rendition's `STABLE-RENDITION-ID` in `hlsRenditionId` on **every** `reportPlayback` request (not only once on switch, `switch-report-request.json`); the server treats it as current state and resolves `trackId` from the playback plan so lost reports and player-initiated codec-group switches converge cleanly. When a track appears in multiple compatible codec groups, sending `hlsRenditionId` makes `getPlaybackDelivery`'s `how.sound` reflect that specific entry in `hlsRenditions[]`. When tracked, the server emits `Jellyscale-Delivery-Revision` on the `204` response and `getPlaybackDelivery` returns the updated `selectedAudioTrackId` and `how.sound` with `how.picture` unchanged (`switch-delivery-response.json`).

## Profiles

| Case | Description |
| --- | --- |
| `web` | Single `audio-aac` group (`mp4a.40.2`), English default, French, English commentary (`AUTOSELECT=NO`), and excluded TrueHD track (`delivery: "unavailable"`, `reason: "not-yet"`). |
| `android-tv` | Non-zero `streamStartMs: 42`, parallel `audio-eac3` (`ec-3`) and `audio-aac` (`mp4a.40.2`) groups pointing to the same `v/index.m3u8` with identical member attributes (`NAME`, `LANGUAGE`, `DEFAULT`, `AUTOSELECT`), two English tracks with distinct `STABLE-RENDITION-ID`s, and excluded DTS-HD MA track (`delivery: "unavailable"`, `reason: "not-yet"`). |
| `apple` | Parallel `audio-eac3` (`ec-3`, with E-AC-3 JOC Dolby Atmos `CHANNELS="16/JOC"`) and stereo `audio-aac` (`mp4a.40.2`) groups with identical member attributes (`NAME`, `LANGUAGE`, `DEFAULT`, `AUTOSELECT`, `CHARACTERISTICS`), French, English audio description (`AUTOSELECT=YES`, `CHARACTERISTICS="public.accessibility.describes-video"`), and excluded TrueHD Atmos track (`delivery: "unavailable"`, `reason: "not-yet"`). |
| `combined-fallback` | Declaring client (`separateAudio: true`) on a film with late-starting copied Atmos audio receives combined `p/index.m3u8` (`delivery: "in-stream"`, alternates `delivery: "unavailable"` with `reason: "not-yet"`, no `EXT-X-MEDIA`). |
| `undeclared` | Non-declaring client receives combined `p/index.m3u8` (`delivery: "in-stream"`) with zero new fields. |
