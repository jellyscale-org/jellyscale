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

## Routing

Apps reach `api` and `stream` at one address. Send every path under `/api/stream/` to `stream`, and every other path under `/api` to `api`, behind every address apps are given; paths outside `/api` go to Octave Web if your proxy serves it (see [sign-in.md](sign-in.md)). `api` answers `not-offered` for a film's or a poster's link, and `stream` for anything else.

`stream` must be reached at the server's own address: it never redirects, and a player is never sent to object storage. Every link the server gives is a path, which apps use at the address they reached the server at, so a proxy that ends HTTPS or rewrites the host needs nothing more.

## What a link does

- It opens one playback only, and needs nothing but itself: no sign-in, cookie or header.
- It is checked against the database on every request, and while a film is being sent at least every five seconds. When the playback ends, falls silent for two minutes, or its device is signed out, every replica stops sending it within seconds.
- While the database can't be reached, a link is refused as `unavailable` and a film being sent stops.
- A film is never cut off for taking long to send; a player that stops reading for 30 seconds is.
- A device holds at most eight playbacks: a ninth Play ends its oldest.
- One playback has at most four requests being sent at once on a replica; another ends its oldest.
- A replica looks up at most eight links it hasn't accepted yet at once. Others wait up to ten seconds and are then refused as `too-busy`, and the replica logs how many were in each minute. Links it has accepted are never held up by them.
- No log carries a link. A proxy that logs paths writes links that work only while their playback lives.

## Posters

- A film's or show's poster is the picture kept beside its files that the scan chose ([collection.md](collection.md)), sent as it is stored. A picture over 10 MiB is not chosen, and the scan report names it.
- Posters are public: anyone with a poster's link gets it, without signing in (owner decision). A link names the title and a digest of its picture, nothing else, and changes when the picture does; browsers and proxies may keep a poster for a year under its link.
- Each replica looks up at most four posters in the database at once, so that anyone asking for posters leaves the database connections that films being played need. It opens at most 32 posters from storage at once, and sends at most 256 at once. A request that finds no turn free at any of these waits up to 10 seconds for it, then is refused as `too-busy`, which apps show as a placeholder. A poster is never cut off for taking long to send; a client that stops reading for 30 seconds is.
- Nothing is for the operator to set. Someone who knows the server's address and a poster's link can make posters go blank for a while by holding sends open, and can use upload; films, sign-in and browsing keep working. A proxy in front may limit each client, if the operator wants that.

## Records

A playback's record is deleted seven days after it ended, or fell silent. Every `api` replica deletes such records hourly; a failure is logged with its reason, and the next hour tries again. Watch history is not kept in these records, and deleting them leaves it alone.

## Where viewers were

The position an app reports is kept in Postgres as the person's place, one for each person and title, so a database backup holds it. Whether they have played the title is kept beside it, in the same backup. Both are kept apart from the record of the playback that reported them.
