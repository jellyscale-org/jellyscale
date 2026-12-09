# internal/playback

Observe real player behavior before assuming how clients handle HLS/MP4 edge cases, and keep verified observations in [docs/players.md](../../docs/players.md).

## Testing
- Configure custom timings, connection caps, and worker capacity via Go struct options (`withOptions(rigOptions{...})` / `anotherWorker(workerOptions{...})`) on in-process roles; never add `JELLYSCALE_TEST_*` environment variables to production code.
- Always pass explicit `maxProcs` alongside `workerCores` when a test needs starting capacity above 2 cores so results never depend on the runner's CPU count.
- Use lightweight synthetic fixtures (`360p`) and explicit pacing (`ffmpegRate`, `SIGSTOP`, or S3 proxy delays) when testing admission, sharing, preemption, or fall-behind logic rather than saturating 2–4 CPU runners with 4K encodes.
- Wait for transcode jobs to reach a terminal state before asserting failure tables or operator logs.
- Keep setup work (such as encoding segment 0) decoupled from silence or fall-behind timers using explicit waits and keepalive reports.
