# jellyscale

The premier self-hosted, horizontally scalable, cloud-native, headless, client-independent streaming server in Go for a private collection of films and shows. It exposes an open, published `v1` HTTP client contract ([docs/client-contract.md](docs/client-contract.md)) so anyone can build clients; Octave is the first client and depends on jellyscale, never the reverse. This repository is the backend only; never modify Octave's repository.

## Where to read

- [ARCHITECTURE.md](ARCHITECTURE.md) — roles (`api`, `stream`, `worker`) and system boundaries.
- [DOMAINS.md](DOMAINS.md), `docs/domains/<domain>.md`, `docs/domains/platform.md` — domain ownership and invariants.
- [docs/engine/README.md](docs/engine/README.md) — video engine invariants.

## Commands

```sh
go test ./...                               # Unit tier (no external dependencies)
test/integration.sh                         # Full integration tier (disposable Postgres, SeaweedFS, Garage, ffmpeg)
INTEGRATION_SHARD=0/12 test/integration.sh  # One CI shard
test/ffmpeg.sh go test -tags integration ./internal/transcode -run X  # Under the pinned FFmpeg 9.1 Docker image
test/browser.sh                             # Playwright Chromium and Firefox browser tier
```

## Rules

### Engineering and verification
- Build from viewer, operator, and deployer outcomes; do not copy other servers.
- Use retrieval-led reasoning with context7 and other tools over training-led reasoning.
- Keep code simple, legible, and files small; keep the main path in the main body and edge cases in their own branches. Prefer duplication over hasty abstraction, and comment why, not what.
- Publish capabilities in the contract before serving them, and let nothing fail silently.
- Until Octave's first public release (a jellyscale release does not end this), only test clients use jellyscale, invited beta users included. A breaking contract change, or removing a legacy API, is allowed once the Octave Product Manager and the Octave Engineering Lead agree to it, change by change; one that would break a beta waits until the beta app has updated. Do not keep old behavior working for its own sake. From that release on, a breaking change is a new version, served beside the old.
- Use the latest and greatest technology.

### Documentation and instruction files
- Never change an `AGENTS.md` (root or nested) or `CLAUDE.md` without the owner's explicit permission for that change; propose the wording instead.
- Keep documentation minimal, accurate, and long-lived: record only durable boundaries, invariants, and verified facts.
- Update existing files in place when facts change, and delete files that no longer describe the current system.
- Put package-specific instructions in nested `AGENTS.md` files near the code they govern rather than growing root instruction files.
- Do not create point-in-time documents (incident logs, failure diaries, per-PR write-ups, temporary workflow/model notes); use git commits and PRs for point-in-time context.
- Never put internal tracking identifiers or labels in application code, tests, comments, strings, or file names.

## Testing

Every test must produce the same result on a 2-core CI runner and a 16-core workstation:
- Prove each behavior at the cheapest deterministic layer: pure unit tests (`*_test.go`) for logic and state machines; disposable Postgres/S3 integration tests (`//go:build integration`) with opt-in seams (clock, encoder stub, `httptest` OIDC) for SQL and coordination; and real `ffmpeg 9.1`, PocketID, and Playwright (`//go:build browser`) strictly for seams that cannot be faked plus a lean E2E smoke suite.
- **Write application code to genuinely satisfy the behavior a test asserts—never make application code test-aware to pass a test.** Application code must never know it is being tested: no `*_TEST_*` environment variables, test-only branches, test-environment checks, or test-only side effects. Inject dependencies, clocks, loggers, and intervals via normal Go struct fields or options with zero-value production defaults.
- Never use `time.Sleep` for synchronization; wait on explicit channels, `ctx.Done()`, locks, or DB state predicates.
- Never pass or fail a test on measured duration, wall-clock speed, or host CPU count; timeouts only bound hangs.
- Force concurrency interleavings explicitly rather than hoping loops hit a race, and cache synthetic media fixtures once per test binary.
- Test application behavior only (never docs, static assets, CI YAML, or source shape). Every test must be able to fail; show a bug's test catches the bug.
- Fail clearly on missing dependencies—never skip—and never mask failures with retries or longer timeouts.
- Real ffmpeg, real elapsed time and full matrices are only for questions nothing else can answer. Prove a default value or a decision with a unit test.
- A test that takes more than 60 s runs nightly on `main` and when the code it covers changes. A pull request's checks aim to finish in 10 minutes.
- Run affected packages whole before merging, and isolate all containers, processes, goroutines, and DB state per test with cleanup in `t.Cleanup`.

## How work lands

- One agent per item: read the code and docs it touches, write tests that can fail, build, and get CI green on a pull request that closes the item.
- You own your pull request until it is merged: fetch and rebase onto the latest `origin/main` before pushing and whenever main moves, resolve conflicts and review fixes yourself, and report the work done only once it is merged. You may wait while review runs; another agent does not take over your branch for rebasing.
- A second model reviews before merging only changes to sign-in or access, changes that raise the engine's output version, and migrations.
- The owner merges.

## Safety
- Work only in your assigned checkout; do not commit or push unless asked.
- Use disposable infrastructure on Docker-assigned ports; never connect to pre-existing local services or stop containers you did not start.
- Wait on long commands with a single foreground or background run—never a polling loop.
- Public repository: never write personal names, credentials, real film titles, local paths, or private server/network details into any file, commit, PR, issue, or comment.
