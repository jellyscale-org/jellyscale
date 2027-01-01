# Backing up, restoring and removing an instance

For the operator: how to back up the state jellyscale needs, restore it, and remove an instance without touching the original library. This page covers alpha and pilot instances; it implies no claim of continuous availability or zero data loss.

## What state there is

| State | Where it lives | Backed up by |
|---|---|---|
| Titles, readings, watch progress and played marks, profiles, accounts and devices, sealed provider grants, jobs and playback records | Postgres | The database dump |
| Made films and assets: segments, extracted tracks and subtitles, fonts, chapter pictures, picture copies and sizes | The made location (`made.location`) | Copying the whole made location |
| Addresses, the identity provider's issuer and client id, database and location settings — no secrets, by construction | The configuration file | Copying the file |
| The seal key (`JELLYSCALE_IDENTITY_SEAL_KEY`), the provider client secret, the database password, location credentials, and the optional TMDB key (`JELLYSCALE_TMDB_API_KEY`, if used) | The environment and your secret store | **Never in a backup.** Kept separately (below) |
| The original films, and pictures kept beside them | The films locations | Not jellyscale's backup: the server never writes there |

A database dump alone holds progress, played marks, accounts and devices, and the sealed bytes of provider grants. It holds no made bytes, and no key that opens those seals. A restore therefore needs the dump, the made copy, the configuration file, and the same seal key put back separately.

## The image and its digest

For a published release, record the image index digest from `release.json` ([configuration.md](configuration.md#the-server-image)). When running from a commit without a release, build the image from that commit and record its digest with the deployment — in the backup metadata below, and pinned by digest wherever you deploy it, so every node runs the same image:

```sh
git checkout <commit>
docker build -t <your-registry>/jellyscale:<tag> .
docker push <your-registry>/jellyscale:<tag>   # prints the digest it pushed, sha256:...
docker image inspect --format '{{index .RepoDigests 0}}' <your-registry>/jellyscale:<tag>
# -> <your-registry>/jellyscale@sha256:<digest>; pin deployments by this reference
printf '%s\n' '<your-registry>/jellyscale@sha256:<digest>' > image.txt
```

Record the digest of the image you actually deployed. A later rebuild may digest differently (base images and packages move), so restore with the recorded image, not a fresh guess. Migrations are forward-only: a newer image migrates a restored database forward when it starts, and an older image refuses a database whose minimum revision it cannot read. Restore onto the recorded image first; upgrade afterwards as in [installing.md](installing.md#upgrade).

## Back up

Stop every replica (`api`, `worker`, `stream`) first, so the dump and the made copy are taken at the same moment and no job is writing made files between them.

1. **The database**, in Postgres custom format:

```sh
export PGPASSWORD=<database password>   # from your secret store, never from the config file
pg_dump -h <database.host> -p <database.port> -U <database.user> -d <database.name> \
  -Fc -f <backup-dir>/jellyscale-<stamp>.dump
pg_restore --list <backup-dir>/jellyscale-<stamp>.dump >/dev/null && echo dump-readable
```

2. **The made location — all of it**, disk or object storage. With no `location.made.prefix`, it is the whole bucket; with one, it is that prefix.

Disk:

```sh
tar -cf <backup-dir>/made-<stamp>.tar -C <location.made.path> .
```

Object storage (rclone shown; any S3 sync tool copying the same objects does):

```sh
rclone sync :s3:<location.made.bucket>[/<location.made.prefix>] <backup-dir>/made-<stamp>/ \
  --s3-endpoint <location.made.endpoint> --s3-region <location.made.region> \
  --s3-provider Other --s3-force-path-style \
  --s3-access-key-id "$JELLYSCALE_LOCATION_<MADE>_ACCESS_KEY_ID" \
  --s3-secret-access-key "$JELLYSCALE_LOCATION_<MADE>_SECRET_ACCESS_KEY"
```

Everything made can be made again from the originals, so this copy can be skipped at a price: after a restore, viewers wait while workers re-make segments and assets, and the originals are read again to do it. Films and history are unaffected. **Prepared versions restored without the made copy are not remade automatically**, because Postgres still records them as ready. Copy the made location anyway where you can — it is the difference between resuming playback and re-encoding.

3. **The configuration file and the image record** (the config copied is the one the dump was taken with):

```sh
cp <config-file> <backup-dir>/config.ini
printf '%s\n' "<your-registry>/jellyscale@sha256:<digest>" > <backup-dir>/image.txt
(cd <backup-dir> && sha256sum jellyscale-<stamp>.dump config.ini image.txt > SHA256SUMS)
```

4. **Copy the backup directory to storage separate from the instance** — not the disk holding Postgres or a disk made location, and not the made bucket. Verify no secret came along: the config file holds none by construction (the server refuses a secret written there), and this must print nothing:

```sh
grep -rF -- "${JELLYSCALE_IDENTITY_SEAL_KEY:?set the seal key first}" <backup-dir>
```

The seal key itself is kept apart from backups, in your secret store, labelled with this deployment. Losing it does not lose the dump, but sealed grants in it will not open again (see Restore). Keep the client secret and the other environment secrets with it, on the same terms.

## Restore

Restore onto the recorded image, into a fresh empty database and an empty made location, with the backed-up configuration. Database host, location endpoints and paths may point at the new home; `identity.issuer`, `identity.clientId` and `publicAddress` must stay as the backed-up config had them — sealed grants are bound to the issuer and client, and the provider's redirect is bound to the address ([sign-in.md](sign-in.md)).

1. **The database**, into an empty database:

```sh
export PGPASSWORD=<database password for the new database>
pg_restore -h <database.host> -p <database.port> -U <database.user> -d <database.name> \
  --no-owner --exit-on-error <backup-dir>/jellyscale-<stamp>.dump
```

Restoring over a live instance means stopping every replica and dropping and recreating its database first. That destroys everything after the backup; there is no merge.

2. **The made copy**, back into the made location (reverse of the backup commands):

```sh
tar -xf <backup-dir>/made-<stamp>.tar -C <location.made.path>
rclone sync <backup-dir>/made-<stamp>/ :s3:<location.made.bucket>[/<location.made.prefix>] \
  --s3-endpoint <location.made.endpoint> --s3-region <location.made.region> \
  --s3-provider Other --s3-force-path-style \
  --s3-access-key-id "$JELLYSCALE_LOCATION_<MADE>_ACCESS_KEY_ID" \
  --s3-secret-access-key "$JELLYSCALE_LOCATION_<MADE>_SECRET_ACCESS_KEY"
```

3. **The secrets**, recreated in the environment from your secret store — separately from the backup, as they were kept: the **same seal key** (a new one if the backed-up server still runs: [below](#sign-ins-after-a-restore)), the client secret (it may instead be rotated at the provider and the new value set here), the database password, location credentials for the target endpoints, and `JELLYSCALE_TMDB_API_KEY` if you use TMDB enrichment.

4. **Start the roles** with the recorded image ([installing.md](installing.md)), then check:

- Each role's log has a `Ready: jellyscale <role>` line (the `api` line also names its contract versions), and `worker` and `stream` say each location answers.
- `jellyscale scan report --config <config-file>` shows the numbers you expect. Untouched originals on the same store keep the readings in the dump; originals put back at different versions — re-uploaded, or with new times on disk or new ETags in object storage — are checked before they are ready ([collection.md](collection.md)).
- `jellyscale account list --config <config-file>` says `ok` in the `check` column for signed-in devices. `not checked (seal key changed)` means the seal key in use does not open the restored grants: unless you gave the restored server a new key on purpose ([below](#sign-ins-after-a-restore)), stop, and put the backed-up deployment's key back from your secret store. Nobody is signed out by a wrong key, but provider removals are not noticed for those devices until each person signs in again.
- Spot-check from a viewer's account: Continue watching and played marks are as they were, and a film plays — from the restored made copy, where one was taken.

### Sign-ins after a restore

The server renews each account's newest sign-in about once an hour, and a provider that replaces renewal tokens on use, as PocketID does, refuses a replaced one.

- **Expect some people to sign in again.** If the server renewed a sign-in after the backup was taken, the restored server is refused on its first check and signs that person out on every device, unless an older sign-in of theirs still works. Their account and watch progress are unaffected.
- **While the backed-up server still runs** (a rehearsal, or a second copy), give the restored one a new random seal key ([sign-in.md](sign-in.md) shows how to make one). With the old key both servers renew the same sign-ins, so sooner or later one presents a token the other has replaced; the provider then ends that sign-in, and people can be signed out of the running server. With a new key the restored server cannot open the tokens and never presents them: devices stay signed in, unchecked, and `account list` reads `not checked (seal key changed)`. Operator status that came from a provider group is dropped there until that person signs in on the restored server; that sign-in does not disturb the running one.

## Remove an instance

Removal deletes the instance's own state and nothing else. The original library is not jellyscale's to delete: the worker mounts films locations read-only, every write the server makes goes to the made location, and the configuration refuses locations that overlap. The steps below never name a films location.

1. Stop every replica, and remove the instance's address and routing.
2. Drop only this instance's database (confirm `database.name` in its config first), or delete the Postgres instance that held only it.
3. Empty or delete only the made location the config's `made.location` names: the contents of that disk folder, or the objects under that bucket and prefix (the made location is its own; delete nothing outside it).
4. Remove the deployment's configuration file and its environment secrets. If the provider client was made for this instance alone, revoke or rotate its secret at the provider.
5. Check the originals are still there — list the films locations and spot-check their files — before calling the removal done.
6. Backups are kept or deleted under your own retention, in their separate storage. Removing the instance does not touch them unless you say so.

## Outages: what the pilot does and does not promise

- **A single-node disk arrangement is not recovery-capable.** If the Postgres data, a disk made location and the backups all live on one node's disk, losing that disk or node loses the live state and its backups together. More replicas on the same node share the same fate. It is a pilot convenience, not recovery: recovery means backups copied to storage that survives the instance's disk and bucket, and a restore done at least once from them.
- **A database outage is not covered.** While Postgres cannot be reached, the pilot promises no service: links are refused `unavailable` and a film being sent stops ([playback.md](playback.md)), sign-in checks are delayed, and account commands cannot run. The recovery path is restore, above.
- **A store outage is survived only where copies remain.** A films location that does not answer changes nothing in a scan, and films held only there cannot be read or played until it answers again; a copy in another location keeps playing. If the made location cannot be reached, what is made cannot be served or made until it answers. No playback from an unreachable store is promised.

These procedures promise recovery only from a backup taken and stored as above, onto the recorded pilot image. They imply no production deployment, and no claim of continuous availability or zero data loss.
