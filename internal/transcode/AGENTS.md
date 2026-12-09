# internal/transcode

Read the relevant page in [docs/engine/](../../docs/engine/README.md) before changing engine behavior, and update it in the same change when an invariant changes.

## Testing
- Separate media-pipeline proofs (segment boundaries, PTS/DTS join continuity, HDR tone-mapping, subtitle burn, broken-file faults) from coordination proofs (admission, preemption, leases, backoff, store errors).
- Use opt-in clock and kernel/capacity seams (`fakeKernel`, explicit `Cores`/`Slots`) so coordination and backoff tests run in milliseconds regardless of host CPU count.
- Never rely on `time.Sleep` to coordinate worker startup, shutdown, or lease state; wait on channels, locks (`!r.locked(id)`), or DB predicates, and cancel/join every spawned goroutine in `t.Cleanup`.
- Disable background asset sweeps (`w.NoAssetSweep = true`) when intercepting `w.Media` to test job startup.
- Verify any change to ffmpeg arguments, probing, or media fixtures under `test/ffmpeg.sh` (the pinned FFmpeg 9.1 image matching CI and production).
- Bound fixture subprocesses with `testenv.Command`, and do not assert raw byte counts from asynchronous readers (assert ranges/requests opened instead).
