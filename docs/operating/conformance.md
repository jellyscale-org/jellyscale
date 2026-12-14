# Conformance suite

One command a client developer points at a jellyscale server. It reads the server's live contract at the version the target's identity publishes (`GET /api/{version}/contract`) at run time — reasons, actions, per-operation refusals, optional fields and operation shapes all come from that document, never from a copied list — then exercises six flows and writes a report.

**This suite is an oracle for comparing a client by hand, not a certificate.** It says what a server did when the suite's own client walked the flows; it certifies no client, and it runs no client driver. Point your client at the same server, walk the same steps, and compare. The [pilot compatibility record](client-compatibility.md) names the exact server build, client builds, Jellyscale pin and joined contract hash the pilot measured, and links each behavior to its fixture and client-test evidence.

## Run

```sh
go run ./tools/conformance run \
  --target http://localhost:8420 \
  --token-file ~/.config/jellyscale-conformance/tv.token \
  --token-file-b ~/.config/jellyscale-conformance/tv-b.token \
  --approver-token-file ~/.config/jellyscale-conformance/phone.token \
  --out ~/conformance-report
```

Against `tools/devserver`, name one of its films with `--title` (for example `Mubbrelin`, which plays as it is). The browser tier's tools must be installed for the two player flows (`npm ci` in `test/browser`, then `npx playwright-core install chromium-headless-shell`); without them those flows fail plainly, naming what is missing.

The report is `report.json` and `report.md` in `--out`: each flow with whether it was exercised and its result, each contract check, and the flows that are documented only. A flow the run never attempted (a prerequisite flow failed, or `--token-file-b` was not given) is written `exercised=false` with result `not-exercised` — never as passed. The run exits non-zero when any exercised flow fails, any flow was not exercised, or any contract check finds drift. No credential, media link, film title or server free text reaches the report: an unpublished refusal reason is reported by its length only, and any userinfo in `--target` is stripped before the target is printed anywhere.

## The flows

| Flow | What it does |
|---|---|
| `bearer-tv-sign-in` | Earns a fresh TV device credential every run. With `--approver-token-file` the suite approves its own TV code with that phone credential; without one it prints the `approveAt` address and polls until `--sign-in-wait`, the attended path. |
| `browse` | Lists the films to the end of the list and reads the chosen title's versions. |
| `play` | Asks to play, offering file and HLS delivery, and checks the answer carries a link, a delivery and a length. |
| `reports` | Reports a paused position on the live playback and expects the 204 acknowledgement, then ends it. |
| `hls-first-frame` | In the reference player (the pilot's stand-in player: hls.js, first presented frame), a device offering only HLS must be sent HLS and present its first frame. |
| `cross-device-resume` | Device A reports a place and ends; device B (from `--token-file-b`) presses Play with no start of its own, and its first frame must land within 5 s of A's report. The actual delta is always in the report. |

Two flows are listed in every report as **documented only** — described, never exercised:

- `web-sign-in`: the browser proof flow needs a person at the provider; walk it as [../client-development.md](../client-development.md) describes.
- `tv-approval-by-signed-in-person`: approval in Octave Web or a phone app is the attended path; the suite approves its own codes instead and never drives a person's browser.

## Contract checks

Each run also checks the target's live contract against what the suite calls:

- `contract-operations`: every operation the suite calls is published, with the method and path the call goes to.
- `contract-completeness`: every reason publishes a meaning, an owner and a sane status, no two reasons share a meaning, and every action publishes its meaning. (Whether actions and refusals resolve at all is refused by the shared reader at read time, so it is not checked twice.)
- `contract-request-shapes`: the fields the suite's Play sends — and its device statement's fields and their types — match the live schemas, and every required field is sent.
- `contract-refusals-observed`: every refusal the server actually sent during the run carries a published reason (and, where the suite could read it, the published status, action and per-operation refusal).

A server whose contract drifted from what the suite calls — a renamed operation, a moved path, a refusal outside the published list — fails these checks by name. That is the point: an assertion copied from a snapshot would pass a drifted server.

## Generated reference

```sh
go run ./tools/conformance docs --target http://localhost:8420 --out docs/client-contract.md
```

regenerates [../client-contract.md](../client-contract.md) — every reason, action and operation with its refusals and optional fields — from a server's live contract. Never edit that page by hand; a test regenerates it from the joined contract and fails when the committed page differs.

## Sign-in approval, unattended

For a run nobody attends, `--approver-token-file` holds a phone credential (kept outside the repository, never printed) that approves the suite's TV codes itself, the way the pilot runs unattended. A TV credential cannot approve anything; the phone credential is earned once by the ordinary sign-in flows and then reused like any token file. Without an approver file the suite prints where a person approves the code and polls until `--sign-in-wait`.

| Flag | Meaning |
|---|---|
| `--target URL` | The server to point the suite at (required). |
| `--token-file FILE` | The TV credential's file, outside the repository (required). |
| `--token-file-b FILE` | A second TV device's file, same person; required for `cross-device-resume`. |
| `--approver-token-file FILE` | A phone credential that approves the TV codes itself, for unattended runs. |
| `--out DIR` | Where `report.json` and `report.md` are written (required). |
| `--title NAME` | The film to play, by name (default: the first film the server lists). |
| `--timeout DUR` | How long one start may take before its flow fails (default 60s). |
| `--sign-in-wait DUR` | How long to wait for a TV code to be approved (default 10m). |
| `--run-timeout DUR` | One deadline for the whole run, under every flow's context (default 30m; 0 means none). |
| `--browser-dir DIR` | The browser tier's folder, whose node_modules drive the reference player (default `test/browser`). |
| `--hls-js FILE` | hls.js itself (default: under `--browser-dir`). |
