# Playing films

The `stream` role sends films to players. Apps press Play through `api`, and are given a link that `stream` answers.

## Running it

```sh
jellyscale stream --config FILE
```

- It reads the same configuration file and database password as every role, and needs the same location credentials (`JELLYSCALE_LOCATION_<NAME>_*`) and disk mounts as the worker: it reads films where they are kept.
- It starts like the worker. Every problem with the file or the locations is refused in one run, each location is asked and reported (`Location films answers.`), Postgres is opened, and only then does it write `Ready: jellyscale stream.` A database it can't use stops it with a line that starts `Not started:`.
- Run as many replicas as bandwidth needs. Any replica answers any link.

## Routing

Apps reach `api` and `stream` at one address. Send every path under `/api/stream/` to `stream`, and every other path to `api`. `api` answers `not-offered` for a film's link, and `stream` for anything else.

`stream` must be reached at the server's own address: it never redirects, and a player is never sent to object storage.

## What a link does

- It opens one playback only, and needs nothing but itself: no sign-in, cookie or header.
- It is checked against the database on every request, and while a film is being sent at least every five seconds. When the playback ends, falls silent for two minutes, or its device is signed out, every replica stops sending it within seconds.
- While the database can't be reached, a link is refused as `unavailable` and a film being sent stops.
- A film is never cut off for taking long to send; a player that stops reading for 30 seconds is.
- No log carries a link. A proxy that logs paths writes links that work only while their playback lives.

## Where viewers were

The position an app reports is kept in Postgres as the person's place, one for each person and title, so a database backup holds it. It is kept apart from the record of the playback that reported it.
