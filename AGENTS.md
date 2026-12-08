# jellyscale

A self-hosted streaming server in Go for a private collection of films and shows, exposing its own API for client apps (Octave first).

This repository is the backend only: the server, its capabilities, and its published API contract. Octave is a separate client repository; never modify Octave's repository or treat client work as backend work.

## Goal

Deliver a functioning, horizontally scalable streaming server. Build from viewer, operator, and deployer outcomes rather than internal mechanisms or feature parity with other servers.

## Where to read first

| For | Read |
|---|---|
| System architecture and role boundaries | [ARCHITECTURE.md](ARCHITECTURE.md) |
| Domain ownership and dependency rules | [DOMAINS.md](DOMAINS.md), `docs/domains/<domain>.md`, and `docs/domains/platform.md` |
| Code layout, naming, contract, and migration conventions | [docs/lanes.md](docs/lanes.md) |
| Video engine invariants and storage behavior | [docs/engine/README.md](docs/engine/README.md) and the page for the area you touch |
| Empirical player behavior | [docs/players.md](docs/players.md) |
| Testing strategy and commands | [docs/testing.md](docs/testing.md) |

Product specs, roadmap, and operator guides live in the private `$JELLYSCALE_NOTES` checkout when available.

## Commands

```sh
go test ./...                               # Fast unit tier (no external dependencies)
test/integration.sh                         # Full integration tier (disposable Postgres, SeaweedFS, Garage, ffmpeg)
INTEGRATION_SHARD=0/12 test/integration.sh  # One CI shard
test/ffmpeg61.sh go test -tags integration ./internal/transcode -run X  # Under Ubuntu 24.04 ffmpeg 6.1 (as CI)
test/browser.sh                             # Playwright Chromium and Firefox browser tier
```

## Rules

### Reasoning and verification
- Prefer retrieval-led reasoning: read the relevant code, contracts, and current documentation before making assumptions.
- Observe real players rather than guessing player behavior, and verify claims against real stores or players before calling them working.
- Report every command you ran with its real outcome, and state plainly anything you did not verify.

### Documentation
- Keep documentation minimal, accurate, and long-lived: document only durable architectural boundaries, domain invariants, contracts, and verified technical facts that remain true across changes.
- Update existing documents in place when a durable fact changes, and delete documents that no longer describe the current system.
- Do not create point-in-time documents in the repository (incident logs, failure diaries, per-PR summaries, temporary workflow or model notes, or one-off experiment write-ups); commit messages, git history, and pull requests hold point-in-time context.
- Never put task IDs or tracking labels in application code, tests, comments, strings, or file names.

### Code and API design
- Write for humans: keep code simple, legible, and files small.
- Keep the main path in the main body of a function and edge cases in their own branches.
- Prefer duplication over hasty abstraction; match surrounding style and comment why, not what.
- Publish a capability in the contract before the server serves it, and design contract changes before implementing them.
- Let nothing fail silently: surface every error or refusal with a clear reason.

### Testing
Follow [docs/testing.md](docs/testing.md):
- Prove each behavior at the cheapest deterministic layer that can verify it: unit tests for logic and state machines, disposable Postgres/S3 with controllable seams for SQL and coordination, and real `ffmpeg`/PocketID/browsers for media and player seams.
- Use small, opt-in seams (clock, encoder runner, OIDC test provider, explicit core ceiling) that default to production behavior so timing, backoff, and coordination tests run deterministically in milliseconds.
- Never use `time.Sleep` for synchronization; wait on explicit channels, contexts, locks, or state predicates.
- Never pass or fail a test on measured duration, wall-clock speed, or host CPU count.
- Every test must be able to fail; show that a bug fix's test catches the bug.
- Fail on missing dependencies—never skip—and never mask failures with retries or longer timeouts.
- Test application behavior only (never docs, static assets, CI YAML, or source structure).
- Verify changes to ffmpeg arguments, probing, or media fixtures under `test/ffmpeg61.sh`.

### Safety
- Work only in the checkout you were assigned. Do not commit or push unless asked.
- Use disposable infrastructure on Docker-assigned ports; never connect to pre-existing local services or stop containers you did not start.
- Wait on long commands with a single foreground or background invocation—never a polling loop.
- This repository is public: never put personal names, credentials, real film titles, local filesystem paths, or private server/network details into any file, commit, PR, issue, or comment.
