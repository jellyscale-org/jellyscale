# Installing on Kubernetes

How to install jellyscale on Kubernetes: with the [reference install](#reference-install) in `deploy/kustomize/`, or by hand from what this page describes.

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

A worker takes transcodes up to two budgets it reads at its start and logs as `transcode budgets`:

| Key | Budget | When not set |
|---|---|---|
| `worker.memory` | The worker's memory in whole MiB, less 800 MiB it keeps for subtitle, picture and chapter jobs. | Its container memory limit, less the same 800 MiB. With no limit either, 0. |
| `worker.scratch` | The scratch space its transcodes may hold, in whole MiB. | The space free in `/tmp` at its start. |

A 4K re-encode needs 1.9 GiB of memory, so the 4 Gi limit above holds one 4K and one 1080p re-encode at once. A budget of 0 holds nothing: the worker takes no transcode and logs an error, so a worker with no memory limit (on bare metal, say) needs `worker.memory`. Workers that share one filesystem each count its whole free space, so each must set `worker.scratch` to its share.

An operator reads the worker's transcode capacity in its log. At start the `transcode capacity` line gives `cores`, `source` (`assumed` from the CPU limit, or half the processors without one, `ceiling` when `transcodeCores` or `transcodeSlots` holds it below them, or `learned` from its jobs), `processors`, `quota`, the CPU limit counted whole (0 when none bounds the worker and it started from half its processors), and `bound`, what that limit is: `quota` (a `cpu.max`), `cpuset` (CPUs the process may run on, fewer than the machine's) or `none`. A quota is read only from cgroup v2: on a cgroup v1 host the worker sees no quota, so set `transcodeCores` there unless a CPU set bounds it. A later change logs `transcode capacity moved` with `before`, `after` and `source`. No process serves `/metrics` yet, so the log is where these figures are read.

To give workers cores of their own on Kubernetes, run each worker's node with the kubelet's static CPU manager: `cpu-manager-policy=static` and a CPU reservation (`reserved-cpus`, or `kube-reserved` or `system-reserved`). Changing the policy needs the node drained and the kubelet's `/var/lib/kubelet/cpu_manager_state` removed before the kubelet starts again. Make the worker pod Guaranteed, with every container's CPU and memory requests equal to its limits and the worker's CPU in whole cores. The reference install's worker is already made this way: `base/worker.yaml` requests and limits 4 whole CPUs and 4 Gi of memory, so the pod is Guaranteed; on a static-policy node each of its two replicas holds a restricted set of 4 CPUs no other pod uses, and stays Pending until 4 allocatable CPUs are free for it. Its container runs on that restricted CPU set, and its start line gives `quota` that many CPUs. The [feature gate](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/) `DisableCPUQuotaWithExclusiveCPUs` (beta and on by default since Kubernetes 1.33) stops the kubelet enforcing a CPU quota for Guaranteed pods: there the line reads `bound=cpuset`. With the gate off, or on an older kubelet, the container also has a quota of the same CPUs, and the line reads `bound=quota` with the same figures. A worker on the shared pool counts the whole pool and lowers from its jobs when busy neighbours slow them ([workers.md](../engine/workers.md)); give it cores of its own or set `transcodeCores`.

Use the `Recreate` strategy: an upgrade that changes the database needs every old pod stopped first. Films playing then stop, and the apps play them again from where the viewer was.

This release adds database migration 31, which only adds the playback failure trace table: no schema is removed or changed, so older releases keep working against a migrated database — but they neither write nor delete failure records, so during a rollback those records wait until a new pod runs again. It needs no stop-first upgrade for the schema's sake, though the `Recreate` strategy above still applies to upgrades that change the database in a later release. The worker removes made pieces nobody has watched for a day, and finished job rows a day after they ended; the sweep of a job's other files stays off. A copy that falls back to an encode is counted as `jellyscale_copy_fallbacks_total`, but no process serves `/metrics` yet, so read it in the worker's log.

## Routing

On the one address: `/api/stream/` to `stream`, the rest of `/api` to `api`, and everything else to Octave Web. Don't rewrite paths. If your web server serves Octave Web, any address that is not a file must answer `index.html`, or a TV's `/tv` approval page is missing.

## Check it

1. Each role's log says `Ready: jellyscale <role>.`, and each location says it answers.
2. The worker logs `Scan … finished:` with the numbers you expect.
3. Play a film that converts. The log carries one conversion's life by its job: queued by the stream replica that made it (`a conversion job was queued`, naming no worker), then active on its worker (`transcode started`), reused instead when its delivery is already made, and falling behind by name before a playback ends for it.
4. Sign in on Octave Web and open Films and Shows. Check that a person you didn't let in can't.

## Reference install

`deploy/kustomize/` installs one pilot instance with Kustomize: `base/` holds the three roles (one `api`, two workers, one `stream`, all `Recreate`), one Postgres instance and the Ingress, and each overlay adds a storage topology:

- `overlays/filesystem`: films on a share you already have, mounted read-only at `/films`; made files on a volume every worker and stream pod writes, at `/made`.
- `overlays/s3`: films in an S3-compatible bucket read with a read-only key; made files in a bucket of their own.

Nothing in it is highly available: not the database, the storage or the identity provider.

### Before you install

The identity provider is a prerequisite, set up on its own before this install, which neither deploys nor manages it ([sign-in.md](sign-in.md)). Tested with PocketID 2.19.3; supported: PocketID 2.19.3 or later, version 2 only. It must be on its own `https://` address, and its client's redirect address is `https://<your host>/api/v1/sign-in/return`.

You also provide:

- The [CloudNativePG](https://cloudnative-pg.io) operator, which runs the Postgres instance. Tested with 1.31.0. Install that exact release:

  ```sh
  kubectl apply --server-side -f https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v1.31.0/cnpg-1.31.0.yaml
  ```
- A host name of jellyscale's own, its TLS certificate, and an ingress controller as the cluster's default class. The controller must not rewrite paths or cache `/api`, and must pass the headers [sign-in.md](sign-in.md#addresses-https-and-reverse-proxies) lists unchanged.
- For `filesystem`: a PersistentVolume named `jellyscale-films` for your films share, `ReadOnlyMany`, with `persistentVolumeReclaimPolicy: Retain`. It must bind to the claim in `overlays/filesystem/volumes.yaml`: its `storageClassName` empty, like the claim's, or the same as the claim's if you change the claim's; its capacity at least the claim's request (1 Gi); and an access mode the claim asks for. The share must be readable by UID 1000, which every role runs as. A root-owned NFS share ignores the pods' `fsGroup`: make the share readable by everyone, or owned by UID 1000, rather than relying on group access. And a default storage class that offers `ReadWriteMany`, for made files.
- For `s3`: two buckets and a key for each: `films`, read-only — `s3:ListBucket` and `s3:GetObject`, nothing that writes or deletes; and `made`, read-write-delete — `s3:ListBucket`, `s3:GetObject`, `s3:PutObject` and `s3:DeleteObject`. The delete matters: the worker's sweep removes made pieces nothing has watched for a day, and without it that sweep fails on every delete.
- The pilot server image, built, pushed where your cluster pulls from and recorded by digest as [The pilot image and its digest](backup-restore-and-removal.md#the-pilot-image-and-its-digest) says.

These manifests don't serve Octave Web. To serve it, run your Octave Web release and add a `/` path for it to the Ingress, as [Routing](#routing) says.

### Deploy

1. Copy `deploy/kustomize/`, and replace every placeholder (`grep -rn example deploy/kustomize` lists them): the host in `base/ingress.yaml`; in your overlay's `jellyscale.conf`, `publicAddress`, the `identity.` keys and, for `s3`, each location's endpoint, bucket and region; in its `kustomization.yaml`, the image's name and the digest you recorded.
2. Make the namespace and the secrets. Keep the seal key in your secret store as well, apart from your backups.

   ```sh
   kubectl create namespace jellyscale
   kubectl -n jellyscale create secret generic jellyscale-identity \
     --from-literal=client-secret=<the client's secret> \
     --from-literal=seal-key="$(head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=')"
   kubectl -n jellyscale create secret tls jellyscale-tls --cert=<certificate file> --key=<key file>
   # s3 only:
   kubectl -n jellyscale create secret generic jellyscale-films-key \
     --from-literal=access-key-id=<id> --from-literal=secret-access-key=<secret>
   kubectl -n jellyscale create secret generic jellyscale-made-key \
     --from-literal=access-key-id=<id> --from-literal=secret-access-key=<secret>
   ```

3. Apply your overlay and wait for it. On the first apply the roles restart, saying `Not started: cannot reach Postgres`, until Postgres is ready.

   ```sh
   kubectl apply -k deploy/kustomize/overlays/filesystem    # or overlays/s3
   kubectl -n jellyscale wait cluster/jellyscale-db --for=condition=Ready --timeout=10m
   for role in api worker stream; do kubectl -n jellyscale rollout status deploy/jellyscale-$role --timeout=10m; done
   ```

To upgrade, stop every old pod first, then apply the new image. `Recreate` stops only a Deployment's own old pods, so applying while another role's old pods still run would let a new `api` pod migrate the database under them, and migration 26 makes older releases refuse a database it has upgraded (see [Roles](#roles)):

```sh
kubectl -n jellyscale scale deployment/jellyscale-api deployment/jellyscale-worker deployment/jellyscale-stream --replicas=0
kubectl -n jellyscale wait --for=delete pod -l app.kubernetes.io/name=jellyscale --timeout=5m
sed -i 's/^    digest:.*/    digest: sha256:<new digest>/' deploy/kustomize/overlays/filesystem/kustomization.yaml   # or overlays/s3
kubectl apply -k deploy/kustomize/overlays/filesystem    # or overlays/s3
kubectl -n jellyscale wait cluster/jellyscale-db --for=condition=Ready --timeout=10m
for role in api worker stream; do kubectl -n jellyscale rollout status deploy/jellyscale-$role --timeout=10m; done
```

Films playing then stop, and the apps play them again from where the viewer was.

### Smoke check

The steps of [Check it](#check-it), with these manifests:

```sh
kubectl -n jellyscale logs deploy/jellyscale-api        # Ready: jellyscale api, …
kubectl -n jellyscale logs deploy/jellyscale-stream     # Location films answers. … Ready: jellyscale stream.
kubectl -n jellyscale logs -l app.kubernetes.io/component=worker --prefix   # each worker: Location films answers. … Scan … finished:
kubectl -n jellyscale exec deploy/jellyscale-worker -- jellyscale scan report --config /etc/jellyscale/jellyscale.conf
curl -fsS https://<your host>/api                       # 200, with "service":"jellyscale"
```

Then sign in on Octave Web, as step 3 says.

### Remove

Back up first if you may want the instance back ([Back up](backup-restore-and-removal.md#back-up)), then remove it as [Remove an instance](backup-restore-and-removal.md#remove-an-instance) says. With these manifests, steps 1, 2 and 4, and step 3 for `filesystem`, are:

```sh
kubectl delete -k deploy/kustomize/overlays/filesystem    # or overlays/s3: the roles, the Ingress, the database and its volume, the made volume
kubectl delete namespace jellyscale                       # the secrets
```

If your storage class keeps volumes after their claims are deleted (`persistentVolumeReclaimPolicy: Retain`), the database and made volumes are left behind, `Released`, when the claims go. Check, and remove those two only — never the `jellyscale-films` volume, which is your own definition for your share:

```sh
kubectl get pv
kubectl delete pv <the released database volume> <the released made volume>
```

For `s3`, delete the made bucket's objects yourself. Films are never deleted: the `jellyscale-films` volume is kept and was only ever mounted read-only, and the films bucket was read with a key that cannot write. To install again on the same films volume, free it first: `kubectl patch pv jellyscale-films --type json -p '[{"op":"remove","path":"/spec/claimRef"}]'`.

## Replacing the earlier server

Nothing is carried over: accounts and watch history start fresh. Point the new server at the same film folders, read-only. Keep the old database until you are sure, then remove it.
