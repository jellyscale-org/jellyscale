# Pilot measurements

The pilot runner measures a deployment against the gates a release claim is
checked with, and writes the measurements down. It is a tool, not a test: a
gate row records what happened — attempts, successes, failures by reason,
and the percentiles of the successes alone with the failed share beside
them — and the verdict is read in the summary, never passed or failed by a
runner. A timed-out start counts as failed; its bound is never read as its
time. No result belongs in this repository: `--out` is yours to keep, and a
published worksheet copies from it.

## What it needs

- Go, to build the runner (`go run ./tools/pilot …` from the top of a
  checkout).
- Node 20 or later, and the browser tier's tools, for the reference player:
  `npm ci` in `test/browser`, then `npx playwright-core install
  chromium-headless-shell` there (see `test/browser.sh` for the full tier;
  `--browser-dir` names the tier's folder when it is not `test/browser`).
- A deployment to measure: a disposable `tools/devserver`, or any running
  jellyscale. The films measured are the deployment's own; the fixture
  matrix (`pilot fixtures`) makes the reference set, and a deployment that
  holds some other library names its films with the title flags below.
- A person to approve TV sign-ins, or a phone credential (below).

## Signing in

The runner signs in once per credential it needs, as a TV device
(`android-tv`): it asks for a code, a person approves it in Octave Web at
the code's `approveAt` address or from a phone app, and the credential the
approval earns is kept only in the token file named by `--token-file`
(readable by its owner alone, and never printed, logged or written to a
result). Keep token files outside the repository. Later runs reuse the file
while the credential still signs in.

Two credentials more may be earned: `--token-file-b`, a second TV of the
same person for the resume gate, and `--other-token-file`, a second person's
TV for the privacy check. With `--approver-token-file` (and
`--other-approver-token-file` for the second person) holding a phone
credential, the runner approves its own TV codes through that phone instead
of waiting for a person — the way to run unattended against a disposable
server. A TV credential cannot approve anything.

## Running it

```sh
go run ./tools/pilot run \
  --target http://localhost:8420 \
  --token-file ~/.config/jellyscale-pilot/tv.token \
  --token-file-b ~/.config/jellyscale-pilot/tv-b.token \
  --other-token-file ~/.config/jellyscale-pilot/tv-other.token \
  --out ~/pilot-results
```

Against a disposable server: start `tools/devserver` (add `-storage s3` to
measure films kept in object storage instead of on disk), let it print its
address, then run the above at that address, naming the server's films:
`--direct`, `--conversion`, and for the cold path either `--cold-titles` (a
comma-separated list, each title played once) or `--cold-prefix`.

The gates are named with `--gates g1,g4,g5` (all three by default). Each
browser timing is **reference-player evidence**: the stand-in player in a
test browser, wrapping the same first-frame measurement the browser tier
drives, with hls.js where the server sends HLS, behind a local front that
forwards `/api` to the target. Where Octave Web later makes its own
`octave:play-pressed` and `octave:first-frame` marks, the stand-in page
leaves the same marks and depends on neither.

| Flag | Meaning |
|---|---|
| `--target URL` | The deployment to measure (required). |
| `--token-file FILE` | The TV credential's file, outside the repository (required). |
| `--token-file-b FILE` | A second TV, same person, for the resume gate. |
| `--other-token-file FILE` | A second person's TV, for the privacy check. |
| `--approver-token-file FILE` | A phone credential approving the TV codes. |
| `--out DIR` | Where `results.json` and `summary.md` are written (required). |
| `--starts N` | Measured starts per startup path (default 30). |
| `--resume-trials N` | Paired resume trials (default 10). |
| `--gates g1,g4,g5` | Which gates to run. |
| `--direct NAME` | The direct-play film (default: the fixture matrix's F1). |
| `--conversion NAME` | The warm-conversion film (default: F2). |
| `--cold-titles A,B,…` | Fresh films for the cold path, each played once. |
| `--cold-prefix TEXT` | Or the shared name prefix of the fresh cold films. |
| `--resume-title NAME` | The resume gate's film (default: `--direct`). |
| `--privacy-title NAME` | The probes' film (default: `--direct`). |
| `--films-dir DIR` | The originals' folder, hashed before and after. |
| `--log FILE` | A server log to scan for leaks; may repeat. |
| `--timeout DUR` | One start's bound; past it, the start failed. |
| `--allow-not-run` | Exit zero despite not-run gates or checks (a miss or failure still exits non-zero). |
| `--sign-in-wait DUR` | How long to wait for a TV approval. |
| `--browser-dir DIR` | The browser tier's folder (default `test/browser`). |
| `--hls-js FILE` | hls.js itself (default under `--browser-dir`). |
| `--revoke-command CMD` | The operator's account command prefix that signs the pilot's device out; the runner appends its `sign-out`, account and device words. Without it the revocation check is not run. |

## The gates

**G1 — startup.** From the Play request to the first presented frame, per
path: direct play of a compatible film, warm, against 2 s; cold conversion —
a fresh copy of the re-encode film per start, so nothing is ever re-used —
against 8 s; and warm conversion, reported with no gate. One uncounted
warm-up start precedes the warm paths. Every row publishes the delivery the
server chose, and a cold start the server did not send as a conversion
fails as not-a-conversion however fast it presented: the cold path is only
evidence of conversion when the row says so. Cold films may not double as
the direct or warm-conversion films.

**G4 — cross-device resume.** Device A plays to a place nobody chose and
waits for the server to acknowledge the report. Device B, a second
credential of the same person, presses Play with no start of its own and
lands on its first frame. The stand-in player seeks the way the contract
tells a client to (a file to `startMs` on its clock; HLS to
`startMs − streamStartMs`) and its presented place is read off the media
element and put on the version's clock, so a client that ignored the saved
place measures far from A's acknowledged place. The distance between B's
landing place and A's last acknowledged place is the measurement, against
5 s, over paired trials.

**G5 — privacy, hard limits, originals.** Asked live, each able to fail and
each named in the summary:

- Every original under `--films-dir` is hashed (SHA-256, size and time)
  before the run and again after; any change fails, and reading no files at
  all fails too — an empty snapshot proves nothing. The published detail
  carries counts and changed files' hashes only, never a file's name: a
  real run's results may be published, and a name is a title. Without
  `--films-dir` the check says it was not run.
- `--log` files, every answer body the run read (refusal bodies included),
  and the errors the run itself captured are scanned for a credential or a
  media link anywhere (a link is permission, and no log carries one), and
  for a title in what a viewer could be shown. An operator's refusal line
  may name its title; that is its purpose. A refusal reason reaches the
  results only if it is in the contract's reason vocabulary.
- The documented hard limits are probed: a ninth Play ending the device's
  oldest playback, and a fifth concurrent send ending the playback's oldest
  send (a read that finds no answer is inconclusive, never a cut). A
  malformed, never-issued credential refused as not signed in is probed
  and labelled as exactly that — testing a malformed credential only.
- A second person cannot read or move the first person's place: their
  report to the first person's playback is refused, and their Play on the
  same title starts at their own beginning, not at the first person's
  acknowledged place.
- With `--revoke-command`, a live device is signed out through the operator's
  own account commands while its playback serves, then Play, that playback's
  media link and a report are asked again: all three must be refused. The
  devserver prints its operator account command path when it starts; pass
  that path as the prefix to measure that disposable deployment. On any
  deployment the prefix is an operator's `jellyscale account ... --config FILE`
  command, run where the database password is available. Without the flag the
  check is reported as not run, never passed.

One question the runner cannot yet ask is reported as not run, with its reason,
never passed: declining a new conversion at the derived-data budget with a
capacity reason without evicting active work, which needs a deployment set up
to saturate. The pilot does not pretend a check it did not ask.

## Reading the results

`results.json` is the record; `summary.md` is its reading order. Each gate
row carries its attempts, successes and failure reasons, the failed share,
the delivery observed, and p50/p95/max over the successes alone, labelled
reference-player evidence. The process exits non-zero when any gate misses
or any check fails or was not run; `--allow-not-run` excuses the not-run
part for a deliberate partial run, and nothing excuses a miss or a failure. Publish the worksheet from these files with the versions,
topologies and conditions of the run recorded beside them — media fixtures,
client and browser versions, CPU, storage arrangement and warm or cold
state are context only a run can honestly supply, so supply them where the
worksheet lives, never in this repository.

Supported arrangements are the tested ones: the same fixture library read
only, on disk and on S3-compatible storage, with or without relocating
originals to change worker count (`tools/devserver -storage s3` is the
disposable form). A single-node-only filesystem arrangement is not
recovery-capable and should be recorded as such, not measured around.
