# Hardware acceleration (GPU decode, VPP and encode)

Facts about GPU discovery, capability gating, live H.264 VAAPI encoding, VPP scaling, GPU tone mapping, and CPU fallback in `internal/transcode`, `internal/spec`, and `internal/playback`. See [README.md](README.md) for how to read this.

## Core invariants

- **Software stays the reference and fallback.** Every accelerated pipeline must pass reproducible qualification (`tools/qualify`) before use. When a worker lacks a usable device, driver, or verified capability, Play falls back cleanly to CPU `libx264` (or software filters).
- **Never mix encoder families or pipelines inside one rendition.** `Spec.Hash()` includes `Encoder`, `EncodeEntrypoint` (`full` vs `lp`), `EncodeRC` (`vbr`, `cbr`, or `cqp`), `GPUVPPScale`, and `GPUToneMap` (when `Encoder != ""`). CPU `libx264` and GPU `h264_vaapi` outputs, `EncSlice` (`bf=2`, `reorderFrames=1`) and `EncSliceLP` (`bf=0`, `reorderFrames=0`), rate-control modes, and software-filtered vs VPP-filtered outputs never share a spec hash or segment. Existing CPU, HDR, copy, and prepared specs leave these fields empty and keep their unchanged hash.
- **Verified capabilities drive selection and placement.** Workers probe `/dev/dri/renderD*` at start for decode profiles (`h264`, `hevc`, `hevc10`), encode entrypoints (`h264_vaapi` full `EncSlice` vs low-power `EncSliceLP`), rate-control modes (`vbr`, `cbr`, `cqp`), and VPP filters (`scale_vaapi`, `tonemap_vaapi`). Flags are published in `transcode_nodes.class_cores` alongside numeric capacity ratings (no DB migration; older replicas decode the column as `map[string]float64`).
- **Rate-control safety.** A bitrate-capped playback always requires verified `VBR` or `CBR` rate control and selects the exact verified mode (`vbr` preferred, else `cbr` with `-rc_mode CBR`); a `CQP`-only worker is strictly rejected at selection, admission, placement, preemption, and claim time so a viewer's data cap is never silently relaxed. Uncapped playback prefers `VBR`, then `CBR`, and may use `CQP` only when qualified and neither `VBR` nor `CBR` is available. Empty `EncodeRC` on a hardware-encoded spec fails closed as bitrate-capped (`vbr`).
- **Background preparation stays CPU by default.** Prepared 1080p renditions remain CPU `libx264 faster CRF 20` (`Encoder == ""`). Play clears live GPU encoder fields when matching a ready whole prepared rendition, so no duplicate prepared copies are created across encoder families. When no whole 1080p prepared rendition is ready yet and a qualified GPU worker can encode the live H.264 stream (including 4K HDR/DV PQ tone-mapped to 1080p SDR), Play serves the live GPU path instead of promoting the viewer onto an on-demand CPU prepared job; live commit clears any `evicted_at` tombstone and leaves CPU preparation strictly to idle background passes. Active playback always outranks background preparation work.

## Live `h264_vaapi` pipeline

- **Selection.** For live H.264 SDR or PQ HDR-to-SDR re-encodes without burned subtitles and on progressive sources (`!option.whole && !target.hdr() && made.Subtitle == nil && !picture.Interlaced && made.ToneMap != spec.HLG`), Play queries live workers via `Jobs.SelectGPUEncode`. (HLG stays on CPU `zscale`/`tonemap` because FFmpeg 9.1's `tonemap_vaapi` rejects inputs without mastering display metadata SEI.) If a worker qualifies:
  - **HDR -> SDR with verified `tonemap_vaapi` + `scale_vaapi`:** zero-copy `tonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709,scale_vaapi=w=W:h=H:format=nv12,setsar=1` when VAAPI-decoded, or `format=p010le,setparams=...,hwupload,tonemap_vaapi=...,scale_vaapi=...,setsar=1` when CPU-decoded. `setsar=1` keeps anamorphic sources at square pixels; output `-colorspace`/`-color_primaries`/`-color_trc`/`-color_range` flags are omitted on this zero-copy VAAPI surface path because `tonemap_vaapi` already tags `bt709`/`tv` on the output frames and FFmpeg 9.1 otherwise fails negotiation trying to insert a CPU format converter (`auto_scale_0`). The start-up `tonemap_vaapi` probe uses a synthetic 188-byte HDR10 PQ frame carrying static mastering display SEI, since FFmpeg 9.1's `tonemap_vaapi` rejects frames without it (`No mastering display data from input`).
  - **HDR -> SDR without verified `tonemap_vaapi`:** keeps scaling on CPU before `zscale`/`tonemap` (`GPUVPPScale = false`) so software tone mapping runs at output size rather than 4K, then uploads `nv12` to `h264_vaapi`.
  - **SDR with verified `scale_vaapi`:** zero-copy `scale_vaapi=w=W:h=H:format=nv12,setsar=1` when VAAPI-decoded, or `format=nv12,hwupload,scale_vaapi=...,setsar=1` when CPU-decoded.
  - **Fallback without VPP:** runs the existing CPU filter chain, then `format=nv12,hwupload` into `h264_vaapi`.
- **Splice and restart continuity.** Full `EncSlice` uses `-low_power 0 -profile:v high -bf 2 -idr_interval 0` with `reorderFrames = 1` (Intel VAAPI outputs `has_b_frames=1` for `-bf 2`, matching `seamPlan`'s audio cut DTS with 0.000 s splice PTS drift). Low-power `EncSliceLP` uses `-low_power 1 -bf 0` with `reorderFrames = 0`. Keyframes follow `keyframesAt` with `-hls_time 0.001`.
- **Fault handling and cooldowns.** GPU-encoded jobs never fall back to CPU `libx264` under the same `Spec.Hash()`. A decode-only fault retries once with CPU decode feeding the same `h264_vaapi` encoder (cooling down the decode profile if the retry succeeds). A `No mastering display data from input` error from `tonemap_vaapi` fails only that GPU spec hash (without disabling the healthy GPU or recording `copy_failures`) so subsequent Plays and escalations fall back cleanly to software tone mapping. Encode, `scale_vaapi`, `tonemap_vaapi`, and GPU stall faults cool down only the affected capability for `defaultGPUCooldown` (5 minutes), republish the reduced flags, and fail the job as a worker fault so the film is never blamed and the next Play starts a fresh CPU rendition. Corrupt input, store, local filesystem, and cancellation errors never disable GPU capabilities.
- **Mixed-cluster claim priority.** The SQL priority subqueries in `claim` only hold back a worker for queued jobs that the worker itself satisfies (compatible GPU encoder, entrypoint, rate-control, VPP flags, and within its GPU encode session budget), so queued GPU viewer jobs never starve idle CPU-only workers of audio, CPU helper, or prepare work.

## Measured reference (Intel UHD 630)

Measured on homelab Intel UHD 630 nodes with `intel-media-va-driver-non-free` (bundled in the default `linux/amd64` server image; Intel HuC firmware is optional and auto-discovered without kernel mutations or privileged containers):

- **Software `zscale`/`tonemap` alone** caps 4K HDR -> 1080p SDR at 0.59× (4-CPU i5-8500T) and 0.97× (6-CPU i5-10500T).
- **Free `intel-media-va-driver` 26.3.5** omits `VAEntrypointVideoProc` and full `VAEntrypointEncSlice` (CQP-only LP without HuC, no bitrate caps).
- **Full GPU (`intel-media-va-driver-non-free` + `tonemap_vaapi` + `scale_vaapi` + `h264_vaapi` Full `bf=2` VBR):**
  - 4K HDR -> 1080p SDR: **4.47–4.68×** real time (0.06–0.21 CPU cores, 1.09 s time to first segment), **2 concurrent streams at 2.24–2.41× each**, exact 4.004 s HLS alignment, 0.000 s splice PTS drift (`reorderFrames = 1`).
  - 1080p SDR: **9.1–12.2×** real time.

## Pricing and concurrency bounds

| Live `h264_vaapi` job | Core price | GPU session units |
|---|---|---|
| 4K HDR -> ≤1080p SDR, GPU tone-map (`GPUToneMap`) | 1.0 | 2 |
| 1080p HDR -> ≤1080p SDR, GPU tone-map (`GPUToneMap`) | 0.7 | 1 |
| 4K HDR -> ≤1080p SDR, software tone-map | 3.1 | 2 |
| 1080p HDR -> ≤1080p SDR, software tone-map | 1.6 | 1 |
| 4K SDR -> ≤1080p SDR | 0.7 | 2 |
| 1080p SDR -> ≤1080p SDR | 0.5 | 1 |

- **GPU session budget (`gpuEncodeBudget = 4`).** Caps concurrent hardware-encoded H.264 sessions per worker regardless of CPU count: up to 2 concurrent 4K streams or 4 concurrent 1080p streams per GPU. Exceeding the budget refuses `NoWorkerWithFreeCores` (`machines-busy`), never `machines-too-slow`.
- **Rehearsal bypass.** The CPU `zscale`/`x264` tone-map rehearsal says nothing about a job with `GPUToneMap = true` and is skipped for it; software tone-map + GPU encode on 4K sources still obeys the CPU rehearsal guard.
- **CPU capacity learning isolation.** GPU-encoded jobs return `CapacityClass() == ""` and are tracked as `provisional = true` so their speed never pollutes CPU capacity ratings.
- **No double discount.** `GPUCost` and `RestartGPUCost` return `Cost()` directly for GPU-encoded jobs.
- **Memory budget.** Existing `Spec.Price()` memory classes remain in force (`1.9 GiB` for 4K source, `850 MiB` for 1080p) until steady-state GPU RSS is separately qualified.
- **Admission fallback.** If a GPU-encoded live candidate is refused by admission and a CPU `libx264` fallback exists, Play tries the CPU candidate (distinct `Spec.Hash()`). If GPU was merely busy and CPU cannot hold the job, Play preserves `machines-busy`.

## Rolling-upgrade note

- `OutputVersion` remains `19` and no database migration is required; existing CPU, copy, HDR, and prepared renditions keep their hashes.
- Because older workers decode `spec` JSON without the optional GPU fields, they detect a `HashMismatch` on queued `h264_vaapi` jobs and leave them untouched for upgraded workers. Roll out workers before (or alongside) `api` so upgraded workers are ready to claim `h264_vaapi` jobs.
