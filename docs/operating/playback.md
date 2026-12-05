# Playing films

The `stream` role sends films to players, and posters to anyone. Apps press Play through `api`, and are given a link that `stream` answers; lists and title details give poster links that `stream` answers too.

## Running it

```sh
jellyscale stream --config FILE
```

- It reads the same configuration file and database password as every role, and needs the same location credentials (`JELLYSCALE_LOCATION_<NAME>_*`) and disk mounts as the worker: it reads films where they are kept.
- It starts like the worker. Every problem with the file or the locations is refused in one run, each location is asked and reported (`Location films answers.`), Postgres is opened, and only then does it write `Ready: jellyscale stream.` A database it can't use stops it with a line that starts `Not started:`.
- It refuses to start when its hard open-file limit is below 4,096: `Not started: the open-file limit is 1024; jellyscale stream needs 4,096.` Each poster or film being sent holds a file or a connection to object storage open.
- Run as many replicas as bandwidth needs. Any replica answers any link.

## Routing

Apps reach `api` and `stream` at one address. Send every path under `/api/stream/` to `stream`, and every other path to `api`, behind every address apps are given. `api` answers `not-offered` for a film's or a poster's link, and `stream` for anything else.

`stream` must be reached at the server's own address: it never redirects, and a player is never sent to object storage. Every link the server gives is a path, which apps use at the address they reached the server at, so a proxy that ends HTTPS or rewrites the host needs nothing more.

## What a link does

- It opens one playback only, and needs nothing but itself: no sign-in, cookie or header.
- It is checked against the database on every request, and while a film is being sent at least every five seconds. When the playback ends, falls silent for two minutes, or its device is signed out, every replica stops sending it within seconds.
- While the database can't be reached, a link is refused as `unavailable` and a film being sent stops.
- A film is never cut off for taking long to send; a player that stops reading for 30 seconds is.
- No log carries a link. A proxy that logs paths writes links that work only while their playback lives.

## Posters

- A film's or show's poster is the picture kept beside its files that the scan chose ([collection.md](collection.md)), sent as it is stored. A picture over 10 MiB is not chosen, and the scan report names it.
- Posters are public: anyone with a poster's link gets it, without signing in (owner decision). A link names the title and a digest of its picture, nothing else, and changes when the picture does; browsers and proxies may keep a poster for a year under its link.
- Each replica opens at most 32 posters from storage at once, and sends at most 256 at once. A request that finds none free waits up to 10 seconds, then is refused as `too-busy`, which apps show as a placeholder. A poster is never cut off for taking long to send; a client that stops reading for 30 seconds is.
- Nothing is for the operator to set. Someone who knows the server's address and a poster's link can make posters go blank for a while by holding sends open, and can use upload; films, sign-in and browsing keep working. A proxy in front may limit each client, if the operator wants that.
