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
  checkout) — `mise install go` installs the version from `go.mod`, or provide
  Go yourself.
- Node 20 or later (`mise install node` installs the pinned version from
  [mise.toml](../../mise.toml), or provide Node yourself), and the browser
  tier's tools, for the reference player: `npm ci` in `test/browser`, then
  `npx playwright-core install chromium-headless-shell` there (see
  `test/browser.sh` for the full tier; `--browser-dir` names the tier's folder
  when it is not `test/browser`).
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
| `--films-dir DIR` | The originals' folder, hashed before and after; G2 identifies its films by it. |
| `--log FILE` | A server log; may repeat. On a deployment give each worker pod's file as `worker-a=FILE` so its lines are credited to that worker. |
| `--timeout DUR` | One start's bound; past it, the start failed. |
| `--allow-not-run` | Exit zero despite not-run gates or checks (a miss or failure still exits non-zero). |
| `--sign-in-wait DUR` | How long to wait for a TV approval. |
| `--browser-dir DIR` | The browser tier's folder (default `test/browser`). |
| `--hls-js FILE` | hls.js itself (default under `--browser-dir`). |
| `--recovery-title NAME` | The recovery gate's film, with a sound track and an in-file text subtitle to pick (default: the fixture matrix's F5). |
| `--sustain-titles A,B,…` | The sustain gate's cold films, one per stream (default: the `--cold-prefix` copies). |
| `--recovery-trials N` | Worker-kill recovery trials (default 10; the gate needs 10 valid ones). |
| `--recovery-wait DUR` | How long after a kill to watch for the stall and the resumed frame (default 20 s). |
| `--recovery-start DUR`, `--recovery-spacing DUR` | Where in the film the first trial starts, and how much further each next one does (defaults 30 s and 50 s). |
| `--frontier DUR` | The most buffer ahead the player may hold when the kill is issued (default 6 s). |
| `--frontier-wait DUR` | How long a trial plays waiting to get that close (default 60 s). |
| `--kill-mode MODE` | How the recovery gate kills: `devserver` (by pid, a devserver on this host) or `command` (`--kill-command`). Required for G3. |
| `--kill-command CMD` | With `--kill-mode command`, the operator command that kills the named worker. |
| `--duration DUR` | How long the sustain gate holds its highest clean step (default 20 m). |
| `--step-wait DUR` | How long each step is watched before the next stream is added (default 15 s). |
| `--max-streams N` | The most streams the sustain gate steps up to (default 8; needs as many cold films). |
| `--workers N` | The deployment's worker count: 1 or 2 for the sustain gate, 2 for recovery. |
| `--worker-cpu CORES` | Cores each worker may use (`1`, `2.72`, `uncapped`), published beside every number (default: undeclared). |
| `--client-cpu CORES` | Cores the sustain gate's reference player may use; a number caps it with `systemd-run` (default: undeclared). |
| `--baseline-results FILE` | The other worker count's sustain `results.json`, for the ratio. |
| `--subtitle-cue TEXT` | Text the recovery gate's presented cue must also contain. |
| `--extra-token-files A,B` | More TV credential files for sustain streams beyond one device's eight playbacks. |
| `--saturation` | Run the saturation probe (G5 only), which steps up conversions until one is refused; only on a deployment set up for it. |
| `--saturation-titles A,B,…` | The probe's two-version films, one per stream, at most eight (default: the first eight `Caldrevane Ladder` titles). |
| `--saturation-hold DUR` | How long the probe holds its streams after the refusal (default 1 m). |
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

**G2 — one worker against two, sustained.** Conversion capacity, like for
like. hls.js players step up one at a time in one page, each its own
playback of its own cold copy from `--sustain-titles` (F3, which every
player must re-encode), with the same statement. A step fails when any
stream — not only the newest — waits after its first presented frame,
hls.js reports `BUFFER_STALLED`, a stream fails, the server moves a stream,
or a film runs out. The players follow a move as the client contract says,
but a moved stream no longer plays the picture being sized, so it is not
held; the row says how many moves happened. The
failed step's newest stream is closed and the rest are held for
`--duration` (20 m); a hold any stream fails is not sustained, so the newest
stream is closed and the rest held again. A stall the failed step left open
must end within one `--step-wait` before the hold starts, and one still open
fails that hold. The sustained count is the last hold that ran its whole
length clean, and nothing else.

A run is **invalid** — no count, no ratio — unless every stream's Play
answer says its picture is re-encoded and the `--log` shows the playback's
first job record queuing a job at segment 0 (not joining one, which would be
warm; a later segment means the store already held the start), with no
earlier record of that spec under another job, whose start re-encodes. The
log cannot show film made before it began, so use fresh copies and a fresh
log. Every stream must share one media and one quality, from the Play
answers, and the jobs one engine output version. The devserver's workers
must be exactly the declared ones, and the kernel must hold each to the
declared `--worker-cpu` (read from its cgroup). The films are identified by
content, so G2 needs `--films-dir`.
The streams must also outlast stepping plus the hold; make the copies with
`pilot fixtures -duration` long enough, since a film that ends invalidates
the run.

Run once per worker count, `--workers 1` and `--workers 2`, against fresh
deployments (made film is warm), and hand the first run's `results.json` to
the second with `--baseline-results`. The runner refuses a baseline of other
settings (the player page, step, start bound, hold and `--max-streams`) or
network class before it measures, and calls a run **incomparable** when the
streams' quality or the engine output version differ. Two loopback runs must
also share the host (a digest of its CPU model and count), the worker and
client caps and the films' content digest, and a field either run could not
establish (unknown or undeclared) never matches. Two runs against the same
kind of deployment target instead compare settings, network class, the
films' description, quality and engine output, and report the rest — host,
worker caps, an undeclared client cap and the content digest of fresh cold
copies — as not compared, so a deployment ratio is taken with its limits
stated, each with its reason; the network is a class, never the address, so
its being the same deployment is the operator's to give. The films played
must still be uniform — one description across every stream, or the run is
invalid — so a one-worker run that reached fewer films than a two-worker run
from the same collection compares on that description; deployments need
uniform films, as the pilot fixtures are. A count bounded by a machines-busy
refusal is cpu scaling only when the refusal was for cores and every
worker's logged capacity reflected its full allotment (a learned figure, or
cores at or above its processors): an assumed half start or a worker.cores
ceiling below the processors, a memory or scratch refusal, or missing
capacity evidence in either run makes the comparison **incomparable** as cpu
scaling — the ratio still publishes, with the reason stated. The row carries
the bottleneck kind, the refusal and its cause, and each worker's capacity
and source as structured fields a later run reads back — a capacity line
naming no worker (no log label, worker or pod) is missing evidence, since
which worker it came from cannot be told apart. Collect a deployment's logs
one file per worker pod (`kubectl logs <pod>` per pod) and give each as
`--log worker-a=FILE`, `--log worker-b=FILE`, so each pod's capacity lines
are credited to its worker; a single unlabeled file cannot prove any
worker's allotment. A baseline written
before they were recorded is incomparable as cpu scaling for that reason
alone. The
row carries both absolute
counts and two workers against one as a ratio against 1.8×, with workers
and caps beside every number. A count that reached `--max-streams` is a
floor: a one-worker floor makes the ratio incomparable, and a two-worker
floor below 1.8× is **insufficient**. A hold shorter than the gate's 20
minutes is `insufficient`, with or without a baseline, never `pass`, `miss`
or an unjudged count.

The bottleneck is read over the whole run. Every second the runner reads
each declared worker's process tree, counting the time of ffmpeg processes
that already ended, and the reference player's tree, and reports each
worker's cores on its own, or `unknown` for one it did not read at both
ends. It names the **workers** only when every declared worker was measured
at 85% of its cap through the step or hold that failed, and the **client**
only when its cap was reached the same way. Falling-behind warnings count
only for the run's own streams and jobs. Anything else is **unknown**,
including a run against a deployment whose worker processes the runner
cannot read. Disposable runs are valid only with capped workers
(`tools/devserver -worker-cpu`) and a capped client (`--client-cpu`). A
stream is its own device's playback, and the ninth on one device ends the
oldest, so streams past eight take `--extra-token-files` in turn.

**G3 — worker recovery.** Two workers (`--workers 2`) and a film holding a
sound track and an in-file text subtitle (`--recovery-title`, F5 by default,
whose cues cover the whole film). Each trial plays a forced re-encode: the
statement names the version's as-it-is picture as one the player cannot
play. Each trial starts `--recovery-spacing` further into the film, so it
finds film no earlier trial made. It plays until the player's buffer ahead
is within `--frontier`, which in practice is at its first frame; whether the
player was really near what the job had made is shown afterwards, by a
stall after the kill and the takeover in the log, never assumed. The runner
then finds the current holder in the `--log`: the last host start (never a
helper's) of the playback's current picture job — the job of the last record
that queued a picture for the playback or joined the playback to one, never
an earlier one and never its sound's job — with no ended, interrupted or failed record after it. It must be a
re-encode. The runner kills that holder and stamps the moment the kill was
issued.

- `--kill-mode devserver`: the target must be on loopback. The holder's
  start must have been logged by the process devserver last printed for its
  label (`pid=… start=…`, the kernel's start time): a start from before that
  label respawned names a process that is gone. Devserver's `systemd-run`
  scope is unwrapped, and the worker is killed first, then its ffmpeg, each
  through a pidfd opened before its start time is checked, so a reused pid
  is never killed. The runner waits for devserver to restart the worker before
  the next trial; devserver restarts a worker that ended only after a 30 s
  back-off, so the takeover must come from the spare. Tee devserver's
  output to the `--log` file. Serve the fixture matrix with
  `tools/devserver -films DIR`.
- `--kill-mode command`: the runner kills only by running `--kill-command`
  through the shell, with `{worker}`, `{job}`, `{playback}` and `{pod}`
  filled in, and the same ids as `PILOT_WORKER`, `PILOT_JOB` and
  `PILOT_PLAYBACK` in its environment.

A trial is a **sample** only when all of these hold:

- The player stalled after the kill.
- The log shows another worker starting that playback's job, usually under
  a new job id, in a record whose own time falls after the kill and before
  the resumed frame. The killed worker's devserver respawn does not count,
  and a start with no time, or one logged after the frame, is a failure
  (`takeover-unproven`).
- The new job makes the same spec as a re-encode.
- New film played after the stall, within `--recovery-wait` of the kill: a
  frame at or past the end of what the player had buffered when it started
  waiting, never a frame it held, followed by three more frames at
  playback pace. Pace is judged over those four frames as a whole: the
  element's time advances, and the media time advances by at least a
  quarter of the wall time they took, so one slow callback as playback
  restarts does not reject a recovery while a second stall does. The
  buffer's last frame never ends a stall, whether the player presents it a
  few ms after it starts waiting or holds it until playback restarts.

Its time runs from the kill issued to that frame, on one wall clock. Each
sample is also confirmed:

- The resumed frame's media time is within 1 s of the last frame before the
  stall (`position-drift`).
- The picked sound is the playback's, and the media element's one enabled
  sound track at the resumed frame is in the picked track's language
  (`audio-mismatch`). The stream has one init segment, read at the start,
  so that shows what the player was sent; the takeover keeps the sound by
  making the same spec, whose hash covers the sound track (also
  `audio-mismatch`). Audio decodes after the resume (`audio-not-playing`).
  The trial picks a sound track whose language no other track of the
  version shares, and Chromium lists the stream's tracks with the
  `AudioVideoTracks` feature on.
- The subtitle as served after the takeover has a cue covering the resumed
  frame's own media time, and it is the cue the subtitle carried before the
  kill for that time (`subtitle-mismatch`).

These are **reported apart**, neither samples nor failures:

- `buffer-covered`: no stall, even when the film ended.
- `kill-not-needed`: the player stalled and resumed, but no job was started
  after the kill, so it never needed what the killed job was making.
- `frontier-not-reached`
- `stalled-before-kill`
- `stall-unmeasured`: the player gave no buffer end when it started
  waiting, or fewer than two frames before it, so new film cannot be told
  from film it held.
- The cases that cannot recover: `no-spare-capacity` (fewer than two workers
  declared) and `source-unreachable` (the job failed for the film's own
  reason).

A trial whose stream the server moved is a failure (`stream-moved`): what
resumed is another stream's picture. The row says how many moves happened.

Anything else is a failure (`no-resume`, `seek-or-jump` (a frame from the
one before the resume on moves the media time more than four of the film's
frame steps either way, measured before the stall), `not-a-reencode`, `holder-not-found`, `kill-failed`, and the confirmations
above). The verdict is `pass` only with at least 10 samples, every one
within 10 s, and no failure. Fewer samples is `insufficient`, and any
failure or slow sample is a `miss`.

A stall is only possible while the player is near what the job has made. A
worker faster than real time builds up to its 60 s lead, and from then on a
kill is covered by buffer. On a fast host most trials are reported apart
(`frontier-not-reached`, `buffer-covered`). Real G3 samples come only from
the reference deployment, with real films and loaded workers.

F5 is made at the long length (`pilot fixtures -long`, 25 minutes by
default), which at the default start and spacing holds about 12 trials: a
few reported apart can leave fewer than ten samples in one run. A trial
whose start leaves less than a minute of film stops the run as a set-up
error.

Devserver flags used by the gates: `-workers N`, `-worker-cpu CORES` (each
worker in a `systemd-run` scope with that CPUQuota), `-worker-memory MIB`
(each worker's `worker.memory`, default 8192), `-films DIR` (serve a
folder, such as the fixture matrix, read only, instead of the invented
films), and `-rig-slow-worker` (below). Devserver restarts a worker that
ended after a 30 s back-off.

`tools/devserver -rig-slow-worker` is a test rig for the runner, never
evidence. It pins each worker to one CPU while telling it it has four
(`GOMAXPROCS=4`), so it deliberately misstates capacity to the server: the
server admits a re-encode that the worker then makes near real time, and a
kill stalls the player. It exists to exercise the G3 logic end to end:
verified takeover, a real stall, and timing from the kill. The runner reads
the rig's marker, which devserver prints on every worker's `pid=` line,
from the `--log` and labels the run "rig: forced frontier,
not exit evidence" in `results.json` and the summary. Under the rig, G3's
verdict is only `rig-validated` (at least one sample, no failure) or
`rig-failed`, never `pass` or `miss`, and G2 is `invalid`.

Only a devserver's own output can show the rig is off: its worker `pid=`
lines without the marker. A deployment's collected log holds no such lines,
so a G2 or G3 verdict read from it is `unverified-deployment`, with the
measured verdict kept in the detail; like `insufficient`, it exits non-zero
unless `--allow-not-run`.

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

- With `--saturation`, the derived-data budget is filled. hls.js players
  step up one at a time, each a playback of its own ladder title (a 1080p
  and a 480p version of one film, `pilot fixtures -ladder N`), with
  `--step-wait` between streams, until a Play is refused. The rest are held
  for `--saturation-hold`. The probe needs the `--log` from the workers' start,
  and a fresh deployment where nothing else converts. It fails when:
  - the refusal is not `machines-busy` with the action `retry` and a
    `Retry-After`;
  - the operator's `a Play was refused` line names no fix;
  - any job start takes its worker past the memory budget in that worker's
    own `transcode budgets` line, a lighter version's job included (each job
    is priced as the server prices it, by its kind and from the film's height
    in its Play answer);
  - a stream rebuffers after its first frame, is moved, has its own job
    stopped or failed (a helper given up for a new viewer is not one), or ends before
    the hold ends more than 10 s short of its film's end, as a stream the
    server stopped does;
  - a job starts or is queued that no stream's Play asked for.

  The probe prices memory only: a client cannot know a stream's bitrate,
  which prices scratch. It is not run, with why, when:
  - no Play was refused;
  - the refusal was for another limit (cores or scratch, say);
  - no stream fell back to a lighter version;
  - a stream was not a cold re-encode (a copy included), or its film ran
    out (ended within 10 s of its end: the film was too short, not cut);
  - the log lacks a budget line from a worker that started a job, a
    refusal line, or one of the run's markers.

  The run is read on the server's clock alone. Before its first stream and
  after its hold, before it ends any playback, the page asks to play at a
  version no title has; the server's `a Play was refused` lines for those two
  marker Plays bound the run. The page ends its playbacks only once the end
  marker is answered, so its own teardown falls outside the run by cause. A log collected from several machines needs
  their clocks to agree. Each worker's lines must carry its label as
  devserver writes them (`worker-1 | …`), so each job start is matched to
  its own worker's budget. The probe loads the deployment, so without the
  flag it is not run.

  Against a devserver, `-worker-memory 3100` gives one worker a 2200 MiB
  budget (900 MiB is kept for its slotted jobs). That holds two 1080p
  re-encodes (850 MiB each) and one 480p fallback (160 MiB), each with its
  sound (100 MiB), so the fourth Play is refused:

  ```sh
  go run ./tools/pilot fixtures -out pilot-fixtures -ladder 4
  go run ./tools/devserver -films pilot-fixtures -workers 1 -worker-memory 3100 | tee devserver.log
  go run ./tools/pilot run … --gates g5 --saturation --log devserver.log
  ```

The pilot does not pretend a check it did not ask.

## Reading the results

`results.json` is the record; `summary.md` is its reading order. Each gate
row carries its attempts, successes and failure reasons, the failed share,
the delivery observed, and p50/p95/max over the successes alone, labelled
reference-player evidence. A gate may also list attempts reported apart,
neither samples nor failures, and its target is published only as a
network class (`loopback`, `private-address`, `named-host`,
`public-address`), never as an address. The process exits non-zero when any gate misses,
is invalid or incomparable, or any check fails or was not run, or a gate has
too few valid trials (`insufficient`); `--allow-not-run` excuses the not-run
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

## Bandwidth drop and viewer caps (`caps`)

The `caps` subcommand measures viewer-chosen bitrate limits (`maxBitrate`),
mid-playback bandwidth drops, and the server work caused by limits:

```sh
go run ./tools/pilot caps \
  --target http://localhost:8420 \
  --token-file ~/.config/jellyscale-pilot/tv.token \
  --titles "direct-1080p=Aldervane,hdr-4k=Emberfell" \
  --caps "0,16000000,8000000,4000000,2000000,1000000" \
  --drop-after 8s --drop-kbps 1500 --drop-hold 28s --drop-recover-after 16s \
  --log devserver.log \
  --storage-proxy-url http://127.0.0.1:36951/__counts__ \
  --films-dir pilot-fixtures \
  --out ~/pilot-caps-results
```

It writes `caps-results.json` and `caps-summary.md` incrementally after each
trial, publishing anonymous labels (`label=Title`, or `title-1`, `title-2`, …
when omitted) rather than film names, a host class digest, and an optional
media content digest (`--films-dir`). Refusal reasons and actions are admitted
only through the target's live contract vocabulary, and player errors through
a fixed code vocabulary.

- **Proxy throttling and connection reset:** every HTTP response flows through
  a local loopback reverse proxy (`/__pilot/throttle?kbps=N` and
  `/__pilot/unthrottle`). When throttling starts, the proxy resets active
  media TCP connections (`SetLinger(0)` + close) so already-buffered bytes on
  a long direct-file response cannot bypass the cap; the browser re-requests
  from its unread offset under the shared token-bucket pacer. Only `2xx` media
  segment responses (excluding playlists, captions, and `init.mp4`) count in
  `mediaBytes`, `mediaRequests`, and `firstSegmentMs`.
- **Resume control and measurements:** every Play sends an explicit
  `startMs` (default `0`) and seeks direct files and HLS streams accordingly.
  Each device statement gates claimed codecs and containers on the measuring
  browser's `canPlayType` and `MediaSource.isTypeSupported`. Rebuffers count
  `waiting` events outside seeks (ignoring `stalled`), and seek jumps are
  subtracted from `playedFilmS`. `effectiveKbps` divides `mediaBytes` by the
  page's playback window rather than driver lifetime.
- **Server-work attribution:** each configured `--log` file keeps its own
  record cursor, and job/warning counts are scoped to the trial's playback IDs
  after waiting for started jobs to finish. Missing or unreadable configured
  sources (`--log`, `--made-dir`, `--storage-proxy-url`) fail the run;
  unconfigured sources are omitted (`-`), never reported as zero.
- **Cold vs warm multi-viewer runs:** `--multi-caps` runs concurrent viewers
  with distinct token files (`--extra-token-files`). Pass `--multi-first` or
  `--skip-sweep` to measure concurrent caps on an untouched title before the
  sequential sweep; the report explicitly records `cold`, `warm`, or `unknown`
  state for each multi-viewer run.
- **Refusal cap:** any cap below the server's published
  `minimums.startPlayback.maxBitrate` (1,006,800 bps by default) is labelled as
  a refusal probe. Caps between 1 and 999 bps are rejected as likely unit typos.

## Playback benchmark (`benchmark`)

`tools/pilot benchmark` runs repeatable, client-independent server-side playback
scenarios against any live deployment using only the published `v1` HTTP
playback contract (no browser or client application required). It writes
`benchmark.json` and `benchmark.md` to `--out` (outside the repository),
publishing anonymized title labels (`title-01`, `title-02`, …) rather than raw
film names.

```sh
go run ./tools/pilot benchmark \
  --target http://localhost:8420 \
  --token-file ~/.config/jellyscale-pilot/tv.token \
  --metrics-urls http://worker-1:9091/metrics,http://stream:9091/metrics \
  --source-dir /path/to/source-media \
  --out ~/pilot-benchmark-results
```

All ten scenarios can be run together or selected with `--scenarios`:
`direct-play`, `remux`, `audio-convert`, `cpu-transcode`, `gpu-transcode`,
`concurrent`, `seek`, `worker-loss`, `cold-subtitle`, and `prepared`.
Each scenario accepts an explicit `TITLE` or `TITLE@VERSION` selector (for
example `--direct-title`, `--cpu-transcode-title`, `--cold-subtitle-title`),
or discovers a matching ready title from the deployment library.

- **Clear outcome states:** every scenario reports `pass`, `fail`,
  `not-available`, or `skipped` with an exact reason. `gpu-transcode` reports
  `not-available` when `--metrics-urls` is omitted or no worker exposes VAAPI
  encode capability (decode-only `jellyscale_worker_gpu_decode_profile` does
  not qualify encode; pass `--gpu-encode-capable` on a known GPU encode
  cluster whose counter starts at `0`, and the scenario still requires an
  observed VAAPI encode counter delta `> 0`). `cpu-transcode` and `prepared`
  likewise require `--metrics-urls` to verify CPU-only execution and zero new
  video encoding respectively. `worker-loss` reports `skipped` when
  `--kill-command` is omitted.
- **Dedicated benchmark profile:** run `tools/pilot benchmark` under a
  dedicated benchmark profile (with its own device token file) so repeated
  seeks, playback reports, and scenario runs do not pollute household viewing
  history, watched status, or Continue Watching.
- **Acceptance criteria & pacing:** models a bounded forward playback buffer
  (`--buffer-seconds`) separating downloaded media from consumed time, measures
  TTFB separately from full segment completion, derives direct-file pacing from
  actual `Content-Range` size and `lengthMs` rather than an assumed bitrate,
  and enforces configurable thresholds (`--min-sustain-duration`,
  `--min-segments`, `--min-delivery-ratio`, `--max-stalls`, `--max-stall-ms`,
  `--max-startup-ms`, `--max-recovery-ms`, `--max-seek-error-ms`,
  `--max-retries`, `--retry-budget`).
- **Sustained delivery & latency:** records time to `Play`, playlist, TTFB, and
  first completed segment; sustained real-time delivery ratio and effective
  bitrate over `--sustain-duration`; raw wait and TTFB percentiles (`p50`,
  `p95`, `p99`, `max`); real-time stalls; HTTP status breakdowns; and
  retry/recovery behavior (requiring verified disruption and continuation
  beyond the pre-kill buffer for `worker-loss`).
- **Picture quality:** probes fetched media bytes with `ffprobe` for codec,
  resolution, bitrate, pixel format, and color/transfer tags. When
  `--source-dir` or `--source-map` supplies the source file, decodes a bounded
  window (`--quality-seconds`) with local `ffmpeg` to compute SSIM, PSNR, and
  (when `libvmaf` is compiled in) VMAF, falling back to SSIM and PSNR with an
  explicit note when `libvmaf` is absent.
- **Resources:** `--metrics-urls` snapshots Prometheus `/metrics` endpoints
  before, during, and after each scenario (CPU, RAM, active jobs, queue depth,
  stalls, refusals, `made` store bytes, and GPU encode/decode counters).
  `--resource-command` captures optional shell command output alongside.
