# Contributing

Thanks for helping. Please open an issue before starting substantial work.

Read [DOMAINS.md](DOMAINS.md) for the rules a change must keep, and [AGENTS.md](AGENTS.md) for the rules of working here; they hold for people as for agents.

## Setup

Run `mise install go` ([mise](https://mise.jdx.dev)) and activate mise (or prefix commands with `mise exec --`) to use the Go version in `go.mod` — `mise install` also installs Node.js and `govulncheck` from [mise.toml](mise.toml) — or provide Go matching `go.mod`. Because [mise.toml](mise.toml) configures `[settings]`, mise asks to trust it once per checkout (`mise install go` or `mise trust` clears this). Docker, and ffmpeg with libx264, libx265, libsvtav1 and libass, and a font, are for the integration tier (or run under the pinned container via `test/ffmpeg.sh`).

```sh
go test ./...        # Tests that need nothing outside Go
test/integration.sh  # Everything, with disposable Postgres, SeaweedFS and Garage and real ffmpeg
```

[AGENTS.md](AGENTS.md#testing) describes the testing strategy and rules.

## Rules

- **Copy no other server's code.** jellyscale is written for its own product, from its own design and from what real players are observed to do.
- **Show that it works.** Include the commands you ran. For a player's behaviour, observe a real player and say what you saw in the pull request.
- **Tests must be able to fail.** A bug fix needs a test that fails without it. Concurrency claims need real contention.
- **A missing dependency fails a test.** A CI failure is never fixed by adding a skip, a retry or a longer timeout.
- **Keep the engine's facts true.** A change to the video engine that makes a line in [docs/engine/](docs/engine/README.md) untrue changes that line.
- **Nothing private.** No names, credentials, real film titles or paths in code, tests, fixtures, issues or commits.

Pull requests are squash-merged, so the title becomes the commit message.

## Releases

Pre-release; no public release or container image is published yet.

By contributing, you agree your work is licensed under GPL-3.0-or-later.
