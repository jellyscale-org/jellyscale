# internal/people

## Testing
- Configure short check, retry, store-pause, and count-window intervals via Go struct options on in-process `people.Service` / `contract.Server` instances so periodic check, backoff, and counted-log tests finish in seconds without adding test environment variables to production code.
- Prefer the in-process `httptest` OIDC provider (`fakeProvider` / `scriptedIssuer`) for token renewal, rotation, error, and concurrency tests; reserve real PocketID Docker containers for PocketID compatibility and browser passkey tests.
- Force interleavings with DB row locks (`FOR UPDATE`), proxy statement holds, or channels—never `time.Sleep`.
- Leave all timing options at their zero-value production defaults in production wiring.
