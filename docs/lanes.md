# Code, contract, and migration conventions

Conventions for package ownership, API contracts, database migrations, configuration, naming, and tests.

## Package ownership

| Area | Owns |
|---|---|
| Collection | `internal/store`, `library`, `media`, `collection`, `finding` |
| People | `internal/people` |
| Playback & Making | `internal/playback`, `spec`, `transcode`, `subtitles` |
| Place | `internal/place` |

- `config`, `db`, `contract`, `testenv`, `cmd`: shared packages; keep domain logic in domain packages and only wire registration in shared files.

## Code

- One package per domain, `internal/<domain>`. Domains know no HTTP.
- Handlers are `internal/contract/<domain>.go`, with no SQL.
- Only a domain's package writes its tables. Another may read them, or call the owner to write.
- No `ON DELETE CASCADE` from one domain's table to another's: history outlives a title.

## Contract

- `internal/contract/v1/<domain>.json` holds that domain's paths, schemas and reasons. `v1/contract.json` holds only `info`, the actions and the shared reasons.
- The server serves only `/api`. A page of Octave Web is named only as `publicAddress` plus a path agreed with Octave, such as `/tv`, and an address the server gives out is built from `publicAddress`, never from the request's host.
- The server joins them at start. It refuses to start on a name defined twice (operation, path and method, schema, reason), an operation with no handler or a handler with no operation, or an unknown `x-who-may-call`.

## Database

- One sequence: `internal/db/migrations/NNNN_<domain>_<what>.sql`.
- Take the next free number. If main has taken it when you land, renumber yours. The server refuses to start on a repeated or missing number, so the merge queue catches it. Recreate your disposable database after renumbering.
- Never edit a migration on main.
- Until the first release, an unused table may be dropped once nothing references it.

## Configuration and commands

- One file for every role. Every role knows every key, so one file never fails on another role's key.
- A new key or check reports in the form `Not started: ...`, every problem in the file in one run, no secret printed. Secrets come only from `JELLYSCALE_*` environment variables.
- Operator commands are `jellyscale <noun> <verb> --config <file>` (`account add`; a scan request likewise). They write Postgres, never call a running server, and take no secret as an argument.
- Roles: `api`, `worker` and `stream`.

## Names

| Thing | Form |
|---|---|
| JSON keys, parameters, operation ids | `camelCase` |
| Path words, reason and action values | lower case with hyphens |
| Schema names | `PascalCase` |
| SQL tables and columns | `snake_case`, tables plural |
| Configuration keys | dotted, `camelCase` parts |
| Identifiers in the contract | opaque strings: `id`, `titleId` |
| Times | RFC 3339 UTC, `addedAt`; SQL `timestamptz`, `added_at` |
| App values | `<platform>-<form>`: `android-mobile`, `android-tv`, `apple-mobile`, `web` |
| Lengths and positions | whole milliseconds, `positionMs`; SQL `position_ms` |

A folder or bucket films are kept in is a **location** in code, configuration and the contract. **Place** means only where a person stopped.

## Tests

- Domain tests live in their package (`package <domain>_test`) and follow [AGENTS.md](../AGENTS.md#testing) and any package-local `AGENTS.md`.
- Construct another domain's state through its public API or exported test helper (`peopletest`, `collectiontest`, `librarytest`) rather than inserting its rows directly.

## Documents

- Keep durable architecture and domain rules in `ARCHITECTURE.md`, `DOMAINS.md`, and `docs/domains/<domain>.md`.
- Operator and client-developer guides live in `docs/operating/` and `docs/client-development.md`, and change with the behaviour they describe.
- Settle `go.mod` conflicts with `go mod tidy`.
