# internal/people

## Testing
- Use `fastCheckEnv` (opt-in check, retry, store-pause, and count-window seams) so periodic check, backoff, and counted-log tests finish in seconds rather than sleeping wall-clock minutes.
- Prefer the in-process `httptest` OIDC provider (`fakeProvider` / `scriptedIssuer`) for token renewal, rotation, error, and concurrency tests; reserve real PocketID Docker containers for PocketID compatibility and browser passkey tests.
- Force interleavings with DB row locks (`FOR UPDATE`), proxy statement holds, or channels—never `time.Sleep`.
- Leave all opt-in timing seams unset in production defaults.
