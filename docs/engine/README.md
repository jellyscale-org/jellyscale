# Video engine invariants

Technical facts and measured invariants of the video engine (`internal/transcode`, `internal/spec`, `internal/subtitles`, `internal/store`, `internal/library`). Product and domain rules live in [DOMAINS.md](../../DOMAINS.md) and `docs/domains/`.

- Before changing a part of the engine, read its page.
- Update a page in the same change when a fact changes.
- Measurements apply to the hardware and tool versions named beside them, not as universal sizing guarantees.

## Packages

| Part | Package | Responsibility |
|---|---|---|
| Segments and jobs | `internal/transcode` | Runs ffmpeg jobs that workers claim, lease, pause, hand over, and share; serves stored segments |
| Specs and layout | `internal/spec` | Defines specs and segment layouts, and which streams of a file a copy may carry |
| Subtitles and fonts | `internal/subtitles` | Extracts text tracks, converts sidecar files, stores fonts and image tracks, reads the text of PGS tracks |
| Stores | `internal/store` | Uniform interface over local disk and S3-compatible object storage |
| File reading | `internal/library`, `internal/mediatool` | Probes streams, keyframes, cue points, chapters, sidecar tracks, and chapter pictures with bounded reads ([copy.md](copy.md)) |

Supporting packages: `internal/media` (track/file metadata), `internal/db` (connection pool, outage handling, migrations), `internal/metrics`, and `internal/testenv`.

## Pages

- [segments.md](segments.md): segment format, worker-independent output, joins between runs, read-ahead, and sharing slow encodes.
- [workers.md](workers.md): leases, liveness, job cost, and capacity learning.
- [copy.md](copy.md): stream-copied video/audio segments and keyframe index rules.
- [picture.md](picture.md): re-encoding, HDR tone mapping, chapters, and chapter pictures.
- [gpu.md](gpu.md): GPU decode, VPP scaling, GPU tone mapping, live `h264_vaapi` encode, pricing, and CPU fallback.
- [subtitles.md](subtitles.md): text tracks, sidecar files, fonts, image tracks, text read from PGS tracks, and subtitle burning.
- [stores.md](stores.md): local disk vs. S3 differences, read costs, and cleanup.
- [scale.md](scale.md): Postgres load measurements.
