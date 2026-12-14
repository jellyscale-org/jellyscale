# Pilot client and server compatibility record

This is the one record a pilot operator or client developer reads to learn which
Jellyscale build was tested with which Octave client builds and contract pin. It
records the exact measured commits and the operator-built image digests; it is
not a release tag, a release claim, or an Octave adoption commitment. The
measurements are the [JEL-43 pilot reference results](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7);
the product decision behind the pinned identity is in the
[Distributed Playback Pilot PRD](https://linear.app/jellyscale/document/distributed-playback-pilot-prd-02d29300d013).

The runnable client test environment is [the development server](../client-development.md)
and [the conformance suite](conformance.md). The contract each client pins is
the [generated client contract reference](../client-contract.md); this record
names the bytes that reference was generated from.

## Identity of the tested pair

| Item | Value | Evidence |
|---|---|---|
| Server build named for compatibility | `9e9571e45e7a93f8aaa8cc311886d95539417251` (`Lower an unlimited worker's capacity from its slow jobs' own threads`, PR 515; image tag `0.0.0-9e9571e4`) | [JEL-43 results, Basis and limits](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |
| Operator-built image digest for that build | `sha256:2ecf5d3b716d82bffe2712a76dd054f5fd8c8ba5c8fcec32fe622704db688c29` for `git.theandre.family/hank/jellyscale:0.0.0-9e9571e4` | Registry manifest read 2026-12-14 |
| Octave Web client build | `84c077145f5a6bdcc19d141202e43f8c62267532` on `main` ([PR 824](https://github.com/jellyscale-org/octave-web/pull/824), merged 2026-12-12) | [source.json](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/spec/contract/source.json) |
| Octave Android TV client build | `591fe9f47d4df6ed81dcfddc53800b7f162eb2e5` on `main` ([PR 62](https://github.com/jellyscale-org/octave-android/pull/62), merged 2026-12-12) | [source.json](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/spec/contract/source.json) |
| Jellyscale pin both clients use | `6f02f48f4600e70c24a3520319260d623221a3c3` | Both `source.json` files above |
| v1 fragments both clients join | `contract`, `finding`, `operations`, `people`, `playback` (files `contract.json`, `finding.json`, `operations.json`, `people.json`, `playback.json`) | Both `source.json` files above |
| Joined document both clients hold | `spec/contract/contract.json`, SHA-256 `c6f5033dc268fdb80a6efa85b06db4a264656d1cef8837402af91865fb4ee7b0` | [Web contract](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/spec/contract/contract.json) and [Android TV contract](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/spec/contract/contract.json), byte-for-byte identical |

The earlier supported-pilot identity `6f02f48f4600e70c24a3520319260d623221a3c3`
stays a separate product decision in the PRD: both clients pin it, but the gates
were measured later. No operator-built image tag for `0.0.0-6f02f48` was found
in the registry, so no digest is claimed for it. Compatibility here is claimed
for the measured build `9e9571e45e7a93f8aaa8cc311886d95539417251` and the
gates recorded below, not for the PRD identity alone.

## Measured builds behind each gate

Each row names the build the evidence records, not a release tag. Image digests
are from read-only manifest queries of the tags named, on 2026-12-14. Where two
tags resolve to the same manifest, the table says so rather than inventing a
second digest.

| Gate | Build (full commit; short tag) | Operator-built image digest | Evidence |
|---|---|---|---|
| G1 startup, disk/SMB and S3 | `9e9571e45e7a93f8aaa8cc311886d95539417251`; `0.0.0-9e9571e4` | `sha256:2ecf5d3b716d82bffe2712a76dd054f5fd8c8ba5c8fcec32fe622704db688c29` | [JEL-43 results, Gate results and Disk G1 correction](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |
| G2 one worker against two, dedicated cores | `63e783428a1df1658a8406c4e24eef0fcf94a05c`; `0.0.0-63e78342` | `sha256:85c8378767ee66d2711e0a392e7af2c62d90153b8ae97ccc722bdf524296ad4f` | [JEL-43 results, Dedicated-core G2](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |
| G3 recovery, initial S3 pass | `9e9571e45e7a93f8aaa8cc311886d95539417251`; `0.0.0-9e9571e4` | `sha256:2ecf5d3b716d82bffe2712a76dd054f5fd8c8ba5c8fcec32fe622704db688c29` | [JEL-43 results, Gate results](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |
| G3 recovery, disk rerun | Runner fix built from `559478efd8b73e6c52d0e3915d812ad0cb3a9de4` (`0.0.0-559478ef`); samples on `dcc3d6f9f28d7006b57044f0950c40ed7d60f8a1` (`0.0.0-dcc3d6f9`, nine) and `105a5a89f7c51055cf373223f93aa5171b394294` (`0.0.0-105a5a89`, one) | `0.0.0-559478ef` and `0.0.0-dcc3d6f9` both resolve to `sha256:5d346f9fdcfe83ef179ee70f7d7ef42a71f2d7edf0b5067ba59db8a0ec340583`; `0.0.0-105a5a89` resolves to `sha256:9c1e04f298590451b57c2f5419fac4faf275ec275c628682f01e24ae6e6327b3` | [JEL-43 results, G3 disk rerun](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |
| G4 cross-device resume | `9e9571e45e7a93f8aaa8cc311886d95539417251`; `0.0.0-9e9571e4` | `sha256:2ecf5d3b716d82bffe2712a76dd054f5fd8c8ba5c8fcec32fe622704db688c29` | [JEL-43 results, Gate results](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |
| G5 privacy, hard limits, revocation, originals | `9e9571e45e7a93f8aaa8cc311886d95539417251`; `0.0.0-9e9571e4` | `sha256:2ecf5d3b716d82bffe2712a76dd054f5fd8c8ba5c8fcec32fe622704db688c29` | [JEL-43 results, Gate results](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |
| G5 saturation, core binding | `63e783428a1df1658a8406c4e24eef0fcf94a05c`; `0.0.0-63e78342` | `sha256:85c8378767ee66d2711e0a392e7af2c62d90153b8ae97ccc722bdf524296ad4f` | [JEL-43 results, Dedicated-core G2 and saturation](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |
| G5 saturation, memory budget | `10d186f26b91cb96b273f248355223a18694e80d`; `0.0.0-10d186f2` | `sha256:85c8378767ee66d2711e0a392e7af2c62d90153b8ae97ccc722bdf524296ad4f` (the registry resolves `0.0.0-10d186f2` to the same manifest as `0.0.0-63e78342`: `git diff --stat` between those commits changes only `internal/transcode/slow_pair_test.go` and `tools/pilot`, so the server image is byte-identical) | [JEL-43 results, memory saturation rerun](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7) |

The G2 gate passes as a viewer-capacity gate: one worker held 2 streams and two
workers held 4 in both layouts with clean 20-minute holds, ratio 2.00 against
the 1.8 gate. It is not proof of CPU scaling, because admission bounded the
counts. G3 recovery measured a graceful pod delete with job release; a hard
crash with lease lapse and Android TV startup timing are unmeasured and are not
presented as evidence. The fixture matrix and the gate runner are in
[the pilot runner guide](pilot.md); the films it makes are F1 (direct-play MP4),
F2 (conversion), F3 (full re-encode), F4 (alternate audio) and F5 (in-file text
subtitle), with episodes E1–E3.

## Documented behaviors and their evidence

Each behavior names what the published v1 operations offer, then links to the
fixture-matrix measurement and to the client-side tests that exercise the same
steps. The client tests are pinned at the commits in the identity table; the
conformance flows are run with [the conformance suite](conformance.md) against
[the runnable development server](../client-development.md).

| Behavior | Published v1 surface | Fixture-matrix evidence | Client-test evidence |
|---|---|---|---|
| Sign-in | `signIn`, `signInReturn`, `webSignIn`, `startTvSignIn`, `findTvApproval`, `approveTvSignIn`, `finishTvSignIn`, `finishWebSignIn`, `me`, `signOut`, `signOutDevice` | [JEL-43 G5 privacy, limits and revocation](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7); [pilot runner credentials](pilot.md#signing-in) | Web [sign-in](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/e2e/sign-in.spec.ts) and [TV approval](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/e2e/approve-tv.spec.ts); Android TV [sign-in](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/app-tv/src/test/kotlin/dev/octave/tv/SignInTest.kt); conformance `bearer-tv-sign-in` with web sign-in and TV approval by a person documented only |
| Browse | `listFilms`, `listShows`, `listFilmLetters`, `listShowLetters`, `getTitle`, `getPoster`, `getPicture`, `listDevices`, `identity` | [JEL-43 G4 resume and G5 privacy](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7); [fixture matrix F1–F5 and episodes E1–E3](pilot.md#the-gates) | Web [browse against the server](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/e2e/browse-server.spec.ts); Android TV [titles](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/app-tv/src/test/kotlin/dev/octave/tv/ServerTitlesTest.kt) and [home](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/app-tv/src/test/kotlin/dev/octave/tv/HomeServerPlayTest.kt); conformance `browse` |
| Playback | `startPlayback`, `getPlaybackPlaylist`, `getPlaybackStreamPlaylist`, `getPlaybackSegment`, `getPlaybackFile`, `headPlaybackFile`, `getPlaybackSubtitle`, `endPlayback` | [JEL-43 G1 startup, G2 capacity, G3 recovery](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7); [F1 direct play, F2 conversion, F3 re-encode, F4 alternate audio, F5 subtitle](pilot.md#the-gates) | Web [direct play](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/e2e/play-server.spec.ts) and [converted HLS](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/e2e/play-converted-server.spec.ts); Android TV [server playback](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/app-tv/src/test/kotlin/dev/octave/tv/ServerPlaybackTest.kt); conformance `play` and `hls-first-frame` |
| Progress | `reportPlayback`, `listContinueWatching`, `startPlayback` with `startMs` | [JEL-43 G4 resume and G3 position confirmation](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7); [pilot runner resume gate](pilot.md#the-gates) | Web [Continue watching](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/e2e/continue-server.spec.ts); Android TV [continue watching](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/catalog/src/test/kotlin/dev/octave/catalog/ContinueWatchingTest.kt); conformance `reports` and `cross-device-resume` |
| Failure | Every refusal in [the generated client contract](../client-contract.md), with its published reason, status, action and next step; notably `not-signed-in`, `provider-unavailable`, `no-access`, `device-cannot-play`, `cannot-convert-now`, `machines-busy`, `film-gone`, `playback-ended`, `track-unavailable` | [JEL-43 G5 privacy, hard limits, revocation and originals, and both saturation cases](https://linear.app/jellyscale/document/jel-43-pilot-reference-results-2026-12-13-7781d628c6c7); [pilot runner G5](pilot.md#the-gates) | Web [contract tolerance cases](https://github.com/jellyscale-org/octave-web/blob/84c077145f5a6bdcc19d141202e43f8c62267532/spec/cases/contract-tolerance.json); Android TV [answers](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/contract/src/test/kotlin/dev/octave/contract/AnswersTest.kt) and [server problems](https://github.com/jellyscale-org/octave-android/blob/591fe9f47d4df6ed81dcfddc53800b7f162eb2e5/app-tv/src/test/kotlin/dev/octave/tv/ServerProblemsTest.kt); conformance `contract-refusals-observed` |

The conformance report records which of its six flows were exercised and which
two are documented only. It is an oracle for comparing a client by hand, not a
certificate, and neither this record nor the suite assigns Octave work or makes
an Octave release commitment.

## Support window and re-recording

This is pilot-only support. It starts with the two contract re-pin merges on
2026-12-12 (Web PR 824 at 03:24 UTC, Android TV PR 62 at 03:36 UTC) and lasts
until Octave records a different contract pin or supersedes the pilot. No
calendar expiry is committed. Under v1 contract rules, an older client that
omits new optional fields remains compatible; a reason, action or field the
client does not know is handled by the published rules, not by a new server
version.

A later Jellyscale commit or a client re-pin requires an explicit re-record of
this page: a new measured build or a changed pin, fragment set or joined
contract hash must be named here with fresh evidence. Nothing is reused
silently because a commit is on `main` or because a hash looks close to the one
above. The operator-built image digest must be read again for each new tag.
