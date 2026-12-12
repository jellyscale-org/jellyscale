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

The gates are named with `--gates g1,g4,g5` (all three by default; `g2` and
`g3` run only when named, since one holds streams for `--duration` and the
other kills workers). Each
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
| `--recovery-title NAME` | The recovery gate's film, with a sound track and an in-file text subtitle to pick (default: the fixture matrix's F5). |
| `--sustain-titles A,B,…` | The sustain gate's films, one conversion job per stream (default: the `--cold-prefix` copies). |
| `--recovery-trials N` | Worker-kill recovery trials (default 10). |
| `--recovery-wait DUR` | How long after a kill to watch for the resumed frame (default 20 s). |
| `--duration DUR` | How long the sustain gate holds its highest sustaining step (default 20 m). |
| `--step-wait DUR` | How long each added stream is watched before the next is added (default 15 s). |
| `--max-streams N` | The most streams the sustain gate steps up to (default 8). |
| `--workers N` | The deployment's worker count, declared for the sustain and recovery gates. |
| `--worker-cpu TEXT` | Cores each worker may use (`1`, `2.72`, …), published beside every sustain number (default: undeclared). |
| `--kill-command CMD` | The operator command that kills the named worker in a deployment; empty kills by pid on this host (see G3). |
| `--baseline-results FILE` | An earlier sustain run's `results.json` at the other worker count, for the ratio. |
| `--subtitle-cue TEXT` | Text the recovery gate's confirmed subtitle cue must contain, when the film's cues are known. |
| `--extra-token-files A,B` | More TV credential files for sustain streams beyond one device's eight playbacks. |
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

**G2 — one worker against two, sustained.** hls.js players step up one at a
time in one page — each its own playback of its own film from
`--sustain-titles`, the same statement and so the same per-stream quality —
until the first rebuffers: a `waiting` event after its first frame, or
hls.js reporting `BUFFER_STALLED`. The failed step's player is closed and
the highest sustaining step is held for `--duration` (20 m by default), its
players reporting their places and beginning again at a short film's end.
One invocation measures the deployment as it stands: declare `--workers`
and `--worker-cpu`, run it once per count with the same media and settings,
and hand the first run's `results.json` to the second with
`--baseline-results`; the second run's row then carries both absolute
counts, the ratio, and its verdict against 1.8×. The detail publishes the
CPU cap beside the count, the rebuffers seen stepping up and while held,
the falling-behind warnings the server log recorded meanwhile (counted
from `--log` files), each side's CPU over the hold — workers by their
process trees against the cap, the reference player against one core —
and the bottleneck those numbers name. Against a deployment the workers'
own CPU is not the runner's to read, and the detail says so; the
falling-behind count and the client still are. A stream is its own
device's playback from the ninth on one device the oldest ends, so streams
past eight take `--extra-token-files` in turn. Against devserver the
workers' pids are read from the `--log` file devserver's own output was
teed to (its `pid=` lines), which the CPU sampling needs.

**G3 — worker recovery.** With `--workers 2` declared and a film holding
both a sound track and an in-file text subtitle (`--recovery-title`, the
fixture matrix's F5 by default), a playback with both picked plays steadily
for a few seconds while the runner kills the worker holding its conversion
job, found in the `--log` through the job's records: the queued record
names the playback's job, the started record names the worker holding it
(never a helper). Against a disposable server on this host the kill is by
pid — the log's label for that worker, the pid devserver printed for it,
unwrapped from its `systemd-run` scope when capped, the whole process tree
killed as a deleted pod would die — and devserver replaces the worker, as
a Deployment replaces its pod, so the next trial has one to kill. Against
any deployment give `--kill-command CMD`: the runner runs it through the
shell with `{worker}`, `{job}` and `{playback}` filled in (and the same
ids as `PILOT_WORKER`, `PILOT_JOB`, `PILOT_PLAYBACK` in its environment;
`{pod}` also receives the worker id), and finding which pod that worker is
and deleting it is the operator command's own business — the runner kills
nothing by any other means. Devserver is a test server: tee its output to
a file and pass that file as `--log`, which carries both the claim records
and the `pid=` lines. The measurement is the kill to the next presented
frame with no reload, against 10 s, confirming the place is within 1 s of
where uninterrupted playing puts it (`position-drift`), the played sound
is the picked track (`audio-mismatch`), and the subtitle cue covering the
resumed place is the cue the same playback's subtitle carried before the
kill (`subtitle-mismatch`, or `--subtitle-cue` when its text is known).
Trials rotate through the film's sound tracks, because the first trial's
conversion makes that pick's delivery and the next trial on it would find
no job to kill. A trial the player's buffer covers — no stall inside
`--recovery-wait` — measures its first frame after the kill and the detail
counts it as no-stall, so a reader can see how much of the row is buffer
and how much is takeover. A trial nobody retook (`no-spare-capacity`), one
whose retook job failed (`source-unreachable`), or one that simply never
resumed (`no-resume`) is counted in its bucket, never as a time; a playback
the server sent as a file has no worker to kill (`not-hls`).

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
