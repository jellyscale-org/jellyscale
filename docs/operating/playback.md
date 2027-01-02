# Playing films

The `stream` role sends films to players, and posters to anyone. Apps press Play through `api`, and are given a link that `stream` answers; lists and title details give poster links that `stream` answers too.

## Running it

```sh
jellyscale stream --config FILE
```

- It reads the same configuration file and database password as every role, and needs the same location credentials (`JELLYSCALE_LOCATION_<NAME>_*`) and disk mounts as the worker: it reads films where they are kept.
- It starts like the worker. Every problem with the file or the locations is refused in one run, each location is asked and reported (`Location films answers.`), Postgres is opened, and only then does it write `Ready: jellyscale stream.` A database it can't use stops it with a line that starts `Not started:`.
- It needs at least 4,096 open files: with a lower hard limit (`ulimit -Hn`) it stops with `Not started: the open-file limit is {limit}; jellyscale stream needs 4,096.`
- Run as many replicas as bandwidth needs. Any replica answers any link.

## Memory

- A film's size doesn't change what `stream` needs: films are sent 32 KB at a time. More viewers cost a little each; four playbacks of a 69 GB film, with seeks and slow readers, took under 30 MiB.
- Posters asked for at a smaller size (`w`) take the most: sizing one takes memory by its pixels and how it is coded. All that are sized at once share 200 MiB per replica. One that finds no room waits up to 10 seconds, then is refused as `too-busy`. A size a worker has already kept is sent as it is and takes none of this.
- A picture that alone needs more than that is answered `failed`, and the log names its size and format. A 3840×2160 picture of any common kind fits. Much larger progressive JPEGs and 16-bit or interlaced PNGs may not, nor a four-colour progressive JPEG of that size: save those as baseline JPEG.
- The Kubernetes and Helm manifests give `stream` 512 MiB and set `GOMEMLIMIT=384MiB`. Where you run it under a limit of your own, set `GOMEMLIMIT` to about three quarters of that limit, and give it at least 512 MiB: without it, memory that is no longer used can build up until a burst of large pictures passes the limit.

## Routing

Apps reach `api` and `stream` at one address. Send every path under `/api/stream/` to `stream`, and every other path under `/api` to `api`, behind every address apps are given; paths outside `/api` go to your web client (such as Octave Web) if your proxy serves one (see [sign-in.md](sign-in.md)). `api` answers `not-offered` for a film's or a poster's link, and `stream` for anything else.

`stream` must be reached at the server's own address: it never redirects, and a player is never sent to object storage. Every link the server gives is a path, which apps use at the address they reached the server at, so a proxy that ends HTTPS or rewrites the host needs nothing more.

## What a link does

- It opens one playback only, and needs nothing but itself: no sign-in, cookie or header.
- It is checked against the database on every request, and while a film is being sent at least every five seconds. When the playback ends, falls silent for two minutes, or its device is signed out, every replica stops sending it within seconds.
- While the database can't be reached, a link is refused as `unavailable` and a film being sent stops.
- A film is never cut off for taking long to send; a player that stops reading for 30 seconds is.
- A device holds at most eight playbacks: a ninth Play ends the one whose last report is oldest, counting an unreported one by its start.
- One playback has at most four requests being sent at once on a replica; another ends its oldest.
- A replica looks up at most eight links it hasn't accepted yet at once. Others wait up to ten seconds and are then refused as `too-busy`, and the replica logs how many were in each minute. Links it has accepted are never held up by them.
- No log carries a link. A proxy that logs paths writes links that work only while their playback lives.

## Converted films

- A film whose container or sound a device can't play has its picture sent as it is and only the rest converted, and the viewer is told what was converted and why.
- A seek reads 150–154 MB and 9 requests for 20 s of a 20.65 Mbps 1080p film. An object store sends 188–208 MB of it. About 108–114 MB is the two reads the design makes for converted sound, not read-ahead, which is 21–59 MB.
- A seek reaches its first segment in 1.3–1.4 s (1.8 s with 50 ms before every request). Four at once take 1.35–1.88 s, and eight copies run at 4.5× each, so the store is not the limit. A seek away from what the viewer's own job is making first waits 350 ms for the viewer to stop seeking, which these figures do not include.
- A 2-hour film at this bitrate is 18.6 GB, so 1,000 seeks read 150–154 GB (an object store sends 188–208 GB). Count this traffic and egress if the store is metered. A higher-bitrate film reads proportionally more.
- Nothing is for the operator to tune.
- A re-encode too heavy for one worker is made by two together, but only if each has 0.65 of that film's cost free: run at least two workers with that much spare, and add a worker to let more such plays start. On one worker the film is refused `machines-too-slow`. If the machines, the made location or the film's storage fall behind, the viewer plays on while the film made ahead lasts, with its app warned from the first report that finds the conversion two segments (8 s) behind real time (a shared pair, whose film is made in steps, over 12 s or when its end is forecast), and is told it has ended if the conversion is still behind once that film is spent; one warning line gives the cause (naming the made location on a store cause), and no title or path. On a 60 s 38.57 Mbps 4K HDR HEVC shared play (two 2.72-core workers at 0.85×, two viewers), source reads measured 2.54×–2.63× the film's size (44.0 GB/h Garage, 45.6 GB/h disk, 45.7 GB/h SeaweedFS), made puts 5.61 GB/h, made gets 11.2 GB/h (two viewers), and chunk existence checks read zero bytes (195–199 opens/min).
- Measured on one shared 16-CPU machine with one synthetic 20.65 Mbps 1080p H.264 Matroska (5.1 AC-3, indexed, no subtitles or image tracks) and single-node SeaweedFS 4.50 and Garage 2.1.0, warm, on the same machine. Not measured: AWS S3, a cold store, a real network, a real player's click to a picture, HDR, HEVC, AV1, MP4, no index, 40 Mbps, long films, the fallback, play from 0, and production scale.

## Posters

- A film's or show's poster is the picture kept beside its files that the scan chose ([collection.md](collection.md)), sent as it is stored. A picture over 10 MiB is not chosen, and the scan report names it.
- Posters are public: anyone with a poster's link gets it, without signing in. A link names the title and a digest of its picture, nothing else, and changes when the picture does; browsers and proxies may keep a poster for a year under its link.
- Each replica looks up at most four posters in the database at once, so that anyone asking for posters leaves the database connections that films being played need. It opens at most 32 posters from storage at once, and sends at most 256 at once. A request that finds no turn free at any of these waits up to 10 seconds for it, then is refused as `too-busy`, which apps show as a placeholder. A poster is never cut off for taking long to send; a client that stops reading for 30 seconds is. Chapter pictures are sent the same way and share these limits.
- Nothing is for the operator to set. Someone who knows the server's address and a poster's link can make posters go blank for a while by holding sends open, and can use upload; films, sign-in and browsing keep working. A proxy in front may limit each client, if the operator wants that.

## Limiting playbacks per account

`playback.accountLimit` ([configuration.md](configuration.md#configuration)) is the most live playbacks one account may hold at once: those of all its profiles on all its signed-in devices, paused ones included, each live by the same two-minute silence as everywhere else. Unset, there is no limit.

A Play that would pass the limit is refused `account-stream-limit` (409, action `retry`: the same Play works once a playback of the account ends). It starts nothing, ends no playback that runs, and makes a device already holding eight replace none. A playback an app leaves open, by a crash, a closed tab or a Play that does not end the one before it, counts until it has been silent for two minutes, so a viewer can be refused by their own earlier playback for that long; an app that ends the playback it replaces frees the place at once. The viewer stops a playback of the account or waits for one to end; you can end one with `jellyscale playback stop` ([below](#listing-and-stopping-live-playbacks)) or raise the limit. Plays are counted as they are asked, under a lock of the account, so Plays of one account on several devices or `api` replicas cannot pass the limit together.

The `api` role reads the setting when it starts: a change applies to Plays asked after the restart, and a replica not yet restarted judges by its old value. Lowering the limit under what is playing ends nothing; new Plays are refused until enough playbacks have ended. Removing the line lifts the limit. A device that signs out stops counting at once, though `jellyscale playback list` shows its playbacks until they fall silent. Each refusal is logged as `a Play was refused` with its `cause` and `fix` and counted in `jellyscale_play_refusals_total` ([Watching playbacks](#watching-playbacks)).

## Limiting picture size

`playback.maxPicture` ([configuration.md](configuration.md#configuration)) is the largest picture this server delivers, by width and height. A viewer's smaller limit still applies. A film held only in larger versions then needs a ready prepared copy that fits, or a machine able to convert it; without either, Play is refused `server-picture-limit-not-met`, or `cannot-convert-now` or `machines-busy` where converting would work once a machine is running or free. Apps are told which versions and list marks are over the limit, and file facts still name the file's own size.

Set it only once the apps in use know `server-picture-limit-not-met`, `server-picture-limit` and `overServerLimit`: an app that does not may blame the device.

## Records

A playback's record is deleted seven days after it ended, or fell silent, and with it what its Play kept of [why it chose its delivery](#why-a-play-chose-its-delivery). Every `api` replica deletes such records hourly; a failure is logged with its reason, and the next hour tries again. Watch history is not kept in these records, and deleting them leaves it alone. A refused Play and a playback that ends mid-film also leave a failure record — the film, version, viewer's reason, cause and fix, and the moment, never who watched or on what device — deleted on the same hourly cycle after the same seven days. A Play refused `machines-too-slow` also keeps what it counted when it decided — the workers with the cores each held and had started with, the conversion's cost and a summary of the conversion asked for, none of it naming a file, place, viewer or device — in the same record, for the same seven days. The writer's saved, failed and dropped records and its recoveries are counted while metrics are on ([Watching playbacks](#watching-playbacks)).

## Watching playbacks

Where `metricsListen` is set, every role serves the playback metrics listed under [Metrics](metrics.md): `jellyscale_playbacks_active{app,state,delivery}` for live playbacks by `playing`/`paused` state and `file`/`converted`/`reencoded` delivery, `jellyscale_play_refusals_total{app,reason,cause}` for Plays refused by playback start (HTTP validation, title lookup and non-playable titles before it are not counted), `jellyscale_play_capped_total{result}` for started Plays under a viewer's data cap, by what was delivered (`file`, `copy`, `prepared`) or why the film's own picture was not sent (`unmeasured`, `counting`, `over_cap`, `no_copy`; the log says it too, as `a capped film's own picture is not sent`), `jellyscale_playback_ended_total{app,reason,cause}` for playbacks that ended mid-film, `jellyscale_playback_trace_records_total{result}` for failure-trace records `saved`, `failed` or `dropped`, and `jellyscale_playback_trace_recoveries_total` when the trace writer saves records again after failed writes. Counters count from a process's start on the role that handled the event and reset on restart; the active gauge is read from Postgres at scrape time and every role reports the same cluster-wide number, so take one, not a sum. A playback ended for falling behind real time is also counted in `jellyscale_playback_fall_behind_total{cause}` (`machine`, `store` or `film`). Whether a fall behind was a sustained deficit or a passing one is read from two figures together: the film made ahead of the viewer and whether a segment ask was held. `jellyscale_playback_report_film_ahead_seconds{event,held}` has the first for every report of a re-encoded playback, with `held` saying a segment ask of the playback waited a second or more since the report before, and the fall-behind warning and end lines carry the same `film_ahead_s` and `held`. An ask held for more than 4 s (one segment), and still held more than 4 s after the report that warned of a fall behind, is counted once for that stall in `jellyscale_playback_held_after_warning_total`, however many reports the stall outlasts, and logged by the `stream` role as `a segment ask was held more than 4 s after the report that warned of a fall behind`, with its `playback` and `held_s`; a playback that recovers, or whose span begins afresh at a pause or a seek, and warns again is counted afresh. The report that ends a playback is not counted this way: the `held` of its end line and of its `event="ended"` series says whether an ask was held before it. A held ask is not by itself a starved viewer: a player that asks ahead of what it plays holds asks while it still has film buffered, so read it beside the film ahead. These figures change nothing a playback is given or when it ends. No label carries a title, viewer, device, link or path; `cause` is the short identifier whose phrase the operator log carries, and the reason and cause vocabularies are published under [Metrics](metrics.md).

A playback waits out what the server cannot give it yet, a segment ask no worker took in time or a made location that keeps failing: the player plays on what it has buffered, asks again, and keeps the delivery it was given, never a lower rendition. What the viewer waits on such refusals is charged to one recovery budget of 20 seconds, however often the player asks again: each refused ask is charged its whole hold of 7 seconds, however soon it was refused. A refusal that follows a quiet spell begins an incident, counted in `jellyscale_playback_recoveries_total{app,event,cause}` as `started` and logged as `a playback's ask was refused; it waits and asks again within its recovery budget`; incidents share the budget until it is whole again. A playback whose budget cannot pay the next hold ends at once at the viewer's place as `conversion-stopped` (`exhausted`, logged as `a playback's recovery budget is spent; it ends at the viewer's position`); forty seconds of playback at real time restore the budget (`reset`), and a pause, a seek or a player faster or slower than real time restores nothing. `jellyscale_playback_recovery_spent_seconds{event}` has the budget an incident had spent when it ended. The 20 and 40 seconds are engineering defaults, not part of the API.

## Following one device in the log

Every role logs JSON lines to its standard output. A line about a playback names it in `playback`, the TV, browser or phone it runs on in `device`, and that device's kind of app in `app` (`web`, `android-tv`, `android-mobile`, `apple-mobile` or `other`). Both ids are the ones `jellyscale playback list` prints, and `device` is the one `jellyscale account devices` lists beside the device's name. These lines name no device name, account, profile, address or credential.

Each playback has one line when it starts and one when it ends, apart from the command-line ends below:

- Start: `a playback started` for a file sent as it is (`kind` `file`), or for a converted one `a playback needs a new conversion`, `a playback reuses a delivery already made` or `a playback reuses a conversion in progress` (`kind` `picture-as-it-is` or `re-encode`; `whether a playback's delivery is made already could not be read` stands in for one of the three when Postgres does not say which). Each names the `title` and `version`.
- End: `a playback ended` with `reason` `ended` (its app), `replaced`, `silent` or `access-changed`; or `a playback ended mid-film` with `reason` `conversion-stopped`, `film-changed` or `film-gone` and its `cause` and `fix`. Each names the `title`, `version` and `position_ms`, where in the film it was. The end of a player that fell silent is written by the `api` role within 15 seconds of the two-minute silence running out. A playback ended by `jellyscale playback stop`, or by an account losing its approval from the command line, has no end line in the server's log.

A refused Play is `a Play was refused`, with its `device`, `app` and `title` and no `playback`. A seven-day-old playback record is gone, but its lines last as long as your logs do.

To follow a TV, take its `device` id and keep the lines that carry it, in time order; to follow one of its plays, keep those of one `playback`. With the replicas' logs gathered into one file, using `jq`:

```sh
jq -cRn '[inputs | fromjson? | select(.device == "DEVICE")] | sort_by(.time)[]' jellyscale.log
jq -cRn '[inputs | fromjson? | select(.playback == "PLAYBACK")] | sort_by(.time)[]' jellyscale.log
```

The second also finds lines that name the playback but not its device, as a worker's conversion job lines do; a line that names only a `spec` is found by the `spec` of the playback's start line.

## Listing and stopping live playbacks

Both commands read and write Postgres only: they call no running server, need no secret but the database password, and refuse a database this release has not brought up to date.

```sh
jellyscale playback list --config FILE
```

prints one tab-separated line for each live playback, oldest start first:

```text
id	profile	device	title	delivery	state	startedAt	reportedAt
```

`title` is the title's catalogue name: a film's name or an episode's name, `delivery` is `file`, `converted` or `reencoded` as the active-playback metric names it, and `state` is `playing` or `paused` from its latest report. Times are RFC 3339 in UTC. Only live playbacks are listed: not ended, and reported within the two-minute silence. A playback whose device was signed out or whose account was turned off stays listed until it is stopped or falls silent for two minutes, even though its link already answers `playback-ended`. It names no link or link secret, watched history, preference, credential, network or location fact. A playback of a person removed since it started still shows that person's `profile`; `jellyscale people list` names them ([sign-in.md](sign-in.md#removed-people)).

```sh
jellyscale playback stop --config FILE --playback ID
```

prints `Playback ID stopped.` It ends that one live playback at once, without signing its device out or turning its account off. As with `account` commands, playback IDs are accepted in capitals or small letters. Its link then answers `playback-ended`, a running send is cut at its next recheck, and its next report is refused `playback-ended`. Any conversion job only this playback was watching is cancelled; another playback's job and requests continue. The device stays signed in and its other playbacks stay live. Stopping a playback that is no longer live, or an id that names none, answers `Not done: no live playback has that id.` and changes nothing. Signing a device out and turning an account off keep their existing behavior ([sign-in.md](sign-in.md)).

## Tracing a failed playback

When a viewer reports a film that was refused or stopped, find it by the film's name and the approximate time:

```sh
jellyscale playback trace --config FILE --title "Film Name" --at 2026-12-12T15:04:05Z
```

It prints, nearest first (up to five distinct failures, each with its distance from the given time), the film and year, version, refused or ended, how many times it repeated with its first and last moments, the viewer's reason and next action, and the cause with what to change. Titles are matched as the catalogue matches them — accents, capitals and punctuation do not matter — and films of the same name are searched together with the year shown. A playback before the retained seven days answers `Unavailable:` with the time failures are kept from, rather than a guess. Film titles appear only in this command's output, never in the shared logs.

The last column, `inputs`, holds one line of JSON from the occurrence nearest the given time (when identical failures are grouped, `inputs` comes from that nearest occurrence only). It is blank for failures that keep no inputs and for those written before inputs were kept. For a `machines-too-slow` refusal it holds: `workers`, one entry for each worker counted, with the `cores` it held then and the cores it `startedWith` before it learned its own; `cost`, the cores the conversion costs; and `spec`, a summary of what was asked for (its `hash`, size, source codec, tone mapping and sound re-encode, never a name, file or place). A worker missing from `workers` was not counted. `"slowPair": true` marks the refusal that follows a pair of workers falling behind real time: the workers listed may hold the job. For a `track-unavailable` refusal it holds the server-resolved refused track id(s) (`audioTrackId`, `subtitleTrackId`). For a `track-not-found` refusal it holds only which kind(s) failed to match (`audioMissing`, `subtitleMissing`), never a raw client-supplied track id.

## Why a Play chose its delivery

```sh
jellyscale playback explain --config FILE --title "Film Name"
jellyscale playback simulate --config FILE --title "Film Name" --device device.json [--max-bitrate BITS] [--version ID] [--user-agent STRING]
```

`explain` answers for Plays that happened, and `simulate` for a device you describe, both from Play's own decision. Like the commands above they call no running server and need no secret but the database password; give `simulate` the `api` role's configuration file, since what a Play may prepare depends on it. Titles are matched as `trace` matches them. Both print JSON: `plays`, one for each playback or title, with its `explain`. Neither names an account, person or device, or holds a path or link.

`explain` lists the newest ten playbacks of the title still on record, ended ones included, each with its `playback` id and `startedAt` in UTC. A refused Play keeps none: `trace` names its cause, and `simulate` weighs it again.

`simulate` weighs a Play of the `--device` file, which holds the `device` object an app sends with a Play, as the API contract describes it; a field this server does not know is refused, as is a file holding anything beside that one object or over 1 MiB. It starts, queues and reserves nothing, writes nothing and runs no media tool. It weighs a viewer and device new to the server: no saved tracks or languages, no place, no playback history, nothing playing that this Play would replace and no limit on the account, from the start of the film. `capacity` says when it looked: whether a worker has room holds for that moment only, and `simulate` does not wait, as a Play does for a moment, for a worker that has just lost its database connection. `--max-bitrate` is a viewer's data cap in bits a second, `--version` a version's id, and `--user-agent` the app's `User-Agent`, by which some players' faults are known.

In `explain`:

- `delivery` is what is sent: its `way` (`file`, `remux`, `audio-conversion`, `live` or `prepared`), `why` it converts, as Play answers it, `ranked`, why it stands ahead of what else the device permits below it (or, when automatic selection weighed an untouched picture against a re-encode of another version, `higher-fidelity-reencode`, `marginal-fidelity`, `uncertain-fidelity`, `preserves-audio`, `preserves-language`, or `unsustainable-reencode`), and the `picture` and `sound` as sent, with the film's own in `from` where one was changed, and `subtitle` where one is sent beside them (`webvtt`, `recognised-webvtt` or `bitmap-cues`). It is absent when nothing is sent, and `refused` then holds the reason a Play answers. Optional upgrades use first-come capacity admission: one may consume remaining available worker capacity needed by a later viewer, never interrupts an existing playback, never waits on joining workers when a direct file can start immediately, and is skipped (`preserves-audio`, an interim limitation until independent media renditions can upgrade video without downgrading audio) when it would degrade reproducible surround, lossless, or immersive audio.
- `fallback` is present only when a mid-play fallback replaced what Play planned: its monotonic `revision`, `reason` (such as `keyframe-index-wrong`), `lost` picture/HDR properties (such as `hdr10-plus`, `dolby-vision-rpu`, `dolby-vision-el`, `hdr`, or `resolution`), and `delivered`, the current `how` in Play's schema. The `stream` role also logs one warning naming the playback, fallback reason, and lost properties when a copy switches to its fallback encode.
- `maxBitrate` is the data cap the Play was held to, where it had one.
- `versions` holds at most eight of the title's versions, the one sent first (`moreVersions` counts the rest). `rejected` lists the ways ranked above what a version sends and why each was passed over, such as `sound-not-played`, `keyframe-index-withdrawn`, `data-cap-over-cap`, `machines-too-slow` or `failed-before`. `below` is why a version ranks under the one sent. `preferred-language`, in either, says the file or version was passed over for one that sends the preferred audio language. `picture-limit` says a picture over the size limit of that Play was passed over, whether the app's limit or the server's. A version that can't play has `refused` and, where the reason alone doesn't say, `cause`, the identifier the log and metrics carry.
- `evidence` says how much was known of a version's file: its peak bitrate `exact`, a `bound` or `unmeasured`, its keyframe index `usable`, `withdrawn` or `none`, and `estimated` where the re-encode's length is.

## Auditing library playback readiness

To check an inspected library for compatibility, fidelity, or idle-cluster capacity problems before viewers press Play, run:

```sh
jellyscale playback readiness --config FILE [--profile LIST] [--device FILE]... [--location NAME] [--scope all|library|cluster] [--severity error|warn|info] [--category CODE] [--format text|json|--json] [--limit N] [--fail-on none|error|warn]
```

It reads Postgres only, runs inside a single read-only repeatable-read snapshot in keyset-paginated batches, reads no viewer/profile/account tables, performs no media-store I/O, and queues no background work.

- `--profile` defaults to `web-sdr,tv-4k-hdr,home-theater-earc`; pass `--device FILE` (repeatable) to include custom device capability JSON objects (pass `--profile ""` to evaluate only custom devices).
- Output separates **transient cluster and background state** (busy workers, live jobs, joining workers, unconfirmed rehearsals, pending backfills, and latest scan notes pointing to `jellyscale scan report`), **intrinsic file/container/track issues** (such as unreadable files, unsupported discs, remembered conversion faults, Dolby Vision Profile 5/7 FEL, missing/withdrawn keyframe indexes, lossless audio forced to convert over HLS, cueless bitmap subtitles, MP4 empty edits, and unusable side files), and the **profile compatibility matrix and structural cluster limits** evaluated against an idle cluster with qualified GPU encode and ready prepared renditions accounted for.
- Exit codes: `0` when the report succeeds (or no findings meet `--fail-on`), `1` on config, flag, or database error, and `2` when matching intrinsic or structural findings meet `--fail-on error|warn` (transient load never triggers exit code `2`).

## Where viewers were

The position an app reports is kept in Postgres as the person's place, one for each person and title, so a database backup holds it. Whether they have played the title is kept beside it, in the same backup. Both are kept apart from the record of the playback that reported them. The backup and restore procedure is in [backup-restore-and-removal.md](backup-restore-and-removal.md): the database backup holds places and played marks, while made bytes and the seal key are kept outside it.
