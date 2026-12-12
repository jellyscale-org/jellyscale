# Installing on Kubernetes

How to install jellyscale on Kubernetes by hand, until manifests and a Helm chart exist.

## What you provide

- Postgres, with its password and, for TLS, its CA certificate.
- An identity provider: set it up first ([sign-in.md](sign-in.md)).
- Where films are kept (a disk mount or an object store), and where made files go (`made.location`).
- One HTTPS address.
- A server image built from commit `6f02f48f4600e70c24a3520319260d623221a3c3`, the supported pilot image; record its digest with the deployment ([backup-restore-and-removal.md](backup-restore-and-removal.md)). The `Dockerfile` builds it with what it needs: `ffmpeg` 9.1 (what CI tests), `fontconfig`, a font and CA certificates, and runs as a non-root user.
- An Octave Web image, if you want the web app.

## Configuration

One file, read by every role with `--config FILE`:

```ini
listen = 0.0.0.0:8420
publicAddress = https://films.example.org

database.host = postgres.example.svc
database.port = 5432
database.name = jellyscale
database.user = jellyscale
database.caFile = /etc/jellyscale/db-ca/ca.crt

identity.issuer = https://id.example.org
identity.clientId = jellyscale
identity.operatorGroup = jellyscale-operators

location.films.kind = disk
location.films.path = /films
location.made.kind = s3
location.made.endpoint = http://object-store.example.svc:3900
location.made.bucket = made
location.made.region = garage
made.location = made
```

Secrets come from the environment only:

| Variable | Roles |
|---|---|
| `JELLYSCALE_DATABASE_PASSWORD` | all |
| `JELLYSCALE_IDENTITY_CLIENT_SECRET`, `JELLYSCALE_IDENTITY_SEAL_KEY` | `api` |
| `JELLYSCALE_LOCATION_<NAME>_ACCESS_KEY_ID`, `..._SECRET_ACCESS_KEY` | `worker`, `stream` |

## Roles

Each is a Deployment of the same image.

| Role | Command | Needs | Memory limit used |
|---|---|---|---|
| `api` | `jellyscale api` | Postgres, identity secrets. Reads no films. Ready when `GET /api` answers 200. | 512 Mi |
| `worker` | `jellyscale worker` | Postgres, every location, the films mounted read-only, writable `/tmp` (4 Gi). Serves no port. | 4 Gi |
| `stream` | `jellyscale stream` | Postgres, every location, the same film mounts at the same paths. At least 4,096 open files. | 512 Mi |

All run with a read-only root filesystem, `HOME=/tmp` and a writable `/tmp`. On bare metal, give each worker its own scratch folder: workers sharing a `/tmp` share its space.

Use the `Recreate` strategy: an upgrade that changes the database needs every old pod stopped first. Films playing then stop, and the apps play them again from where the viewer was.

This release runs database migration 26, and the database refuses older releases from then on, so every old pod must stop before a new one starts (the `Recreate` strategy above). The worker removes made pieces nobody has watched for a day, and finished job rows a day after they ended; the sweep of a job's other files stays off. A copy that falls back to an encode is counted as `jellyscale_copy_fallbacks_total`, but no process serves `/metrics` yet, so read it in the worker's log.

## Routing

On the one address: `/api/stream/` to `stream`, the rest of `/api` to `api`, and everything else to Octave Web. Don't rewrite paths. If your web server serves Octave Web, any address that is not a file must answer `index.html`, or a TV's `/tv` approval page is missing.

## Check it

1. Each role's log says `Ready: jellyscale <role>.`, and each location says it answers.
2. The worker logs `Scan … finished:` with the numbers you expect.
3. Play a film that converts. The log carries one conversion's life by its job: queued by the stream replica that made it (`a conversion job was queued`, naming no worker), then active on its worker (`transcode started`), reused instead when its delivery is already made, and falling behind by name before a playback ends for it.
4. Sign in on Octave Web and open Films and Shows. Check that a person you didn't let in can't.

## Replacing the earlier server

Nothing is carried over: accounts and watch history start fresh. Point the new server at the same film folders, read-only. Keep the old database until you are sure, then remove it.
