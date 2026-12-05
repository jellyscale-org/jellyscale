# Playing films

The `stream` role sends films to players. Apps press Play through `api`, and are given a link that `stream` answers.

## Running it

```sh
jellyscale stream --config FILE
```

- It reads the same configuration file and database password as every role, and needs the same location credentials (`JELLYSCALE_LOCATION_<NAME>_*`) and disk mounts as the worker: it reads films where they are kept.
- It starts like the worker. Every problem with the file or the locations is refused in one run, each location is asked and reported (`Location films answers.`), Postgres is opened, and only then does it write `Ready: jellyscale stream.` A database it can't use stops it with a line that starts `Not started:`.
- It needs at least 4,096 open files: with a lower hard limit (`ulimit -Hn`) it stops with `Not started: the open-file limit is {limit}; jellyscale stream needs 4,096.`
- Run as many replicas as bandwidth needs. Any replica answers any link.

## Routing

Apps reach `api` and `stream` at one address. Send every path under `/api/stream/` to `stream`, and every other path to `api`. `api` answers `not-offered` for a film's link, and `stream` for anything else.

`stream` must be reached at the server's own address: it never redirects, and a player is never sent to object storage.

## What a link does

- It opens one playback only, and needs nothing but itself: no sign-in, cookie or header.
- It is checked against the database on every request, and while a film is being sent at least every five seconds. When the playback ends, falls silent for two minutes, or its device is signed out, every replica stops sending it within seconds.
- While the database can't be reached, a link is refused as `unavailable` and a film being sent stops.
- A film is never cut off for taking long to send; a player that stops reading for 30 seconds is.
- A device holds at most eight playbacks: a ninth Play ends its oldest.
- One playback has at most four requests being sent at once on a replica; another ends its oldest.
- A replica looks up at most eight links it hasn't accepted yet at once. Others wait up to ten seconds and are then refused as `too-busy`, and the replica logs how many were in each minute. Links it has accepted are never held up by them.
- No log carries a link. A proxy that logs paths writes links that work only while their playback lives.

## Records

A playback's record is deleted seven days after it ended, or fell silent. Every `api` replica deletes such records hourly; a failure is logged with its reason, and the next hour tries again. Watch history is not kept in these records, and deleting them leaves it alone.

## Where viewers were

The position an app reports is kept in Postgres as the person's place, one for each person and title, so a database backup holds it. It is kept apart from the record of the playback that reported it.
