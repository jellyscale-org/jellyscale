# Building in lanes

Three lanes build side by side (D-20261128-build-lanes-approved). These rules keep them from editing the same files; the tech lead decides them (D-20261128-lane-layout and its companions).

## Lanes and owners

| Lane | Tasks | Owns |
|---|---|---|
| Collection | JS-302, 303, 304, 306, 307 | `internal/store`, `library`, `media`, `collection`, `finding` |
| People | JS-305, 310, 311, 317 | `internal/people` |
| Playback | JS-308, 312 to 316, 318 | `internal/playback` (new), `spec`, `transcode`, `subtitles` |
| After | JS-309, 319 | `internal/place` |

Playback creates `internal/place` with only recording and reading a place and its places migration. The After lane owns it from then on and may reshape both. Playback calls only those two.

- Change your own packages. In another lane's, add a new file; ask the lead before changing what is there.
- Until JS-304 lands, Collection may change engine code that reads its stores or tables.
- `config`, `db`, `contract`, `testenv`, `cmd`: shared. Add files named for your domain; keep edits to shared files to the line that registers them.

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
- Until the first release of the new server, a table may be dropped as soon as nothing uses it.

## Configuration and commands

- One file for every role. Every role knows every key, so one file never fails on another role's key.
- A new key or check reports in JS-301's form: `Not started: ...`, all file problems in one run, no secret printed. Secrets come only from `JELLYSCALE_*` environment variables.
- Operator commands are `jellyscale <noun> <verb> --config <file>` (`account add`; a scan request likewise). They write Postgres, never call a running server, and take no secret as an argument.
- Roles: JS-303 adds `worker`. JS-308 adds `stream`; JS-306's design says how `api` and `stream` share one address.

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

- A domain's server tests live in its package (`package <domain>_test`) and start the real server with `testenv/servertest`, each on its own database.
- Make another domain's state through the server (its commands and operations), never by inserting its rows. Its owner provides the helper (`peopletest`, `collectiontest`) when a second domain needs it. The engine's own tests keep `librarytest`, which Collection keeps working.
- Run one whole integration tier at a time on a machine: starved runs lose leases ([testing.md](testing.md)).

## Documents

- Designs: `docs/design/JS-<n>.md`, and operator pages, one per domain under `docs/operating/`, are in the notes checkout at `$JELLYSCALE_NOTES`.
- Edit only your domain's page under `docs/domains/`. `DOMAINS.md`, `platform.md`, `contract.md`, `ARCHITECTURE.md`, AGENTS.md and this page change through the lead.
- `$JELLYSCALE_NOTES/docs/status.md`: add your line under your domain's heading.
- A new dependency goes to the tech lead first. Settle `go.mod` conflicts with `go mod tidy`.
