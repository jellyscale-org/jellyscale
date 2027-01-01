# Architecture

What the server looks like and why. For a visual overview with diagrams, see [How It Works](docs/how-it-works.md). [DOMAINS.md](DOMAINS.md) gives the domain rules, and [docs/engine/](docs/engine/README.md) documents the video engine's technical invariants. Where the code departs from this file, either the code is wrong or this file changes with a reason.

## Shape

One binary whose role is chosen at start, run as separate deployments. Roles version together, so a change to the database or to what is made never has to span separately built services.

| Role | Job | Holds | Scales on |
|---|---|---|---|
| `api` | Answers clients: sign-in, finding, starting and steering a playback, operator match corrections | Connections; optionally the made location (never films) for immediate match artwork | Requests |
| `stream` | Sends bytes: films, playlists, segments, subtitles, pictures. Looks at a film's file when `api` asks, through Postgres, before playing it | Connections; what it needs to keep serving stored bytes while Postgres is briefly away | Bandwidth |
| `worker` | Runs media tools: conversion, extraction, pictures, reading files | Scratch space only | Cores, and the work queued |

Postgres and the stores (local disk or S3-compatible) are the only things the roles share.

## Rules

1. **Only workers run media tools.** `api` and `stream` move bytes and coordinate, so their images need no ffmpeg. A viewer waiting for a result doesn't put the work in the role answering them.
2. **Roles never call each other.** Work goes through Postgres and results through the stores, so either side can be replaced or scaled alone.
3. **Work is pulled.** A worker takes a job only when it can hold it beside the jobs it has, so overload is a queue, and the queue is the signal to add machines.
4. **Workers are replaceable.** Jobs are leased, and what a job makes depends on what was asked for, not on which worker made it.
5. **No required service beyond Postgres.** Anything added must earn its place against a measurement ([docs/engine/scale.md](docs/engine/scale.md) has the one made so far).
6. **Cost is more than CPU.** A design states its network, storage and database cost at the scale the product names. Copying a film is cheap in CPU and expensive in reads from object storage, for example.
7. **Images follow what a role needs,** not one image per service.
8. **No state another replica needs lives in one process.** Any replica answers any request.
9. **`stream` starts like the worker:** configuration refused in one run, locations asked and reported, Postgres opened, then ready.

## Video engine boundary

The video engine (`internal/transcode`, `internal/spec`, `internal/subtitles`) lives inside the Making domain, alongside file-reading in Collection (`internal/library`, `internal/mediatool`) and storage in Platform (`internal/store`).

- The engine knows no HTTP, account, or viewer. Work arrives as a stored plan's spec, never as raw request text.
- The engine's documented invariants ([docs/engine/](docs/engine/README.md)) stay accurate: update them in the same change when behavior changes.

## Open for the design

Known questions the first designs must answer. None is decided here.

- What clients say about a device, in place of the device statement the engine's decision reads today.
- How the picture steps with the connection: the engine makes one re-encoded quality today ([docs/engine/picture.md](docs/engine/picture.md)).
- Audio as its own stream, so a language switch doesn't make the picture again. The join proof must be made again for it.
- How `stream` keeps serving one playback's stored bytes while Postgres is away, without honouring an account's credential from memory.
