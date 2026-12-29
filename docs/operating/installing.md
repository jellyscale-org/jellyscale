# Installing on Kubernetes

Deploy jellyscale with the published OCI Helm chart (`oci://ghcr.io/jellyscale-org/charts/jellyscale`) or the raw Kustomize manifests in `deploy/kustomize/`. CI checks both paths render identical Kubernetes manifests. For system internals see [How It Works](../how-it-works.md); for supported capabilities, tested versions, and known limitations see [alpha-status.md](alpha-status.md).

## Prerequisites

- **Identity provider:** set up any standard OIDC provider (tested with PocketID `2.19.3+`, Keycloak `26.8.2`, and Zitadel `v4.22.0`) on its own `https://` origin first, with redirect URI `https://<your host>/api/v1/sign-in/return` ([sign-in.md](sign-in.md)).
- **CloudNativePG `1.31.0`** (runs the default single Postgres `18.4` instance; not HA):

  ```sh
  kubectl apply --server-side -f https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v1.31.0/cnpg-1.31.0.yaml
  ```

  To use an existing Postgres instead, set `database.cnpg.enabled: false` and provide `database.host` and `database.existingSecret`.
- **HTTPS ingress:** a hostname for jellyscale, its TLS certificate, and a default ingress class that does not rewrite paths, does not cache `/api`, and passes the headers listed in [sign-in.md](sign-in.md#addresses-https-and-reverse-proxies).
- **Compute capacity:** workers request and limit 4 CPUs and 4 GiB memory per replica × 2 replicas (8 CPUs and 8 GiB RAM for workers alone, plus ~300m CPU and 1.5 GiB across `api`, `stream`, and Postgres). Lower `worker.replicas` or resource requests in `values.yaml` if needed.
- **Storage:**

  | Mode | `films` (read-only) | `made` (read-write-delete) |
  |---|---|---|
  | `filesystem` | Existing `ReadOnlyMany` PV named `jellyscale-films` (`persistentVolumeReclaimPolicy: Retain`, `storageClassName: ""`, capacity ≥ `1Gi`, readable by UID `1000`). A root-owned NFS share ignores `fsGroup`, so make it world-readable or owned by UID `1000`. | Default storage class supporting `ReadWriteMany`. |
  | `s3` | Bucket with `s3:ListBucket` and `s3:GetObject` only (no write or delete). | Separate bucket with `s3:ListBucket`, `s3:GetObject`, `s3:PutObject`, and `s3:DeleteObject` (required for sweep cleanup). Path-style requests (`UsePathStyle: true`). |

- **Server image:** defaults to `ghcr.io/jellyscale-org/jellyscale:<appVersion>`. For digest pinning, set `image.digest` from `release.json`. Client CI and `main` testing can pull immutable `main-<12-char-sha>` tags or the floating `main` tag ([configuration.md](configuration.md#the-server-image)).
- **Web UI (optional):** jellyscale is headless and bundles no web client; serve a web client (such as Octave Web) separately at `/` on the same origin ([configuration.md](configuration.md#routing)).

## Install with Helm

1. Create the namespace and secrets. Store the seal key in your secret store apart from backups.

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

2. Create `values.yaml` (full reference: `helm show values oci://ghcr.io/jellyscale-org/charts/jellyscale --version <version>`):

   ```yaml
   image:
     digest: sha256:<digest-from-release.json> # optional; pins exact bytes
   ingress:
     host: jellyscale.example.org
   identity:
     issuer: https://id.example.org
     clientId: your-client-id
     operatorGroup: jellyscale-operators
   storage:
     mode: filesystem # or s3
     # s3:
     #   films:
     #     endpoint: https://s3.example.org
     #     bucket: films
     #     region: us-east-1
     #   made:
     #     endpoint: https://s3.example.org
     #     bucket: made
     #     region: us-east-1
   # Optional GPU decode (no vendor device plugin required; see scaling-and-gpu.md):
   # worker:
   #   gpu:
   #     enabled: true
   #     hostPath:
   #       enabled: true
   #     supplementalGroups: [109] # node's `render` group GID
   #   # Or use a device plugin instead of hostPath:
   #   #   enabled: true
   #   #   resourceName: gpu.intel.com/i915
   # Optional KEDA autoscaling (see scaling-and-gpu.md):
   # autoscaling:
   #   enabled: true
   ```

3. Install and wait for readiness (roles restart until Postgres is ready on first install):

   ```sh
   helm install jellyscale oci://ghcr.io/jellyscale-org/charts/jellyscale \
     --version <version> \
     --namespace jellyscale \
     -f values.yaml
   kubectl -n jellyscale wait cluster/jellyscale-db --for=condition=Ready --timeout=10m
   for role in api worker stream; do kubectl -n jellyscale rollout status deploy/jellyscale-$role --timeout=10m; done
   ```

## Smoke check

```sh
kubectl -n jellyscale logs deploy/jellyscale-api        # Ready: jellyscale api, …
kubectl -n jellyscale logs deploy/jellyscale-stream     # Location films answers. … Ready: jellyscale stream.
kubectl -n jellyscale logs -l app.kubernetes.io/component=worker --prefix   # Location films answers. … Scan … finished:
kubectl -n jellyscale exec deploy/jellyscale-worker -- jellyscale scan report --config /etc/jellyscale/jellyscale.conf
curl -fsS https://<your host>/api                       # 200, with "service":"jellyscale"
```

Sign in with a client (such as Octave Web), open Films and Shows, and confirm an unpermitted person cannot sign in. When a film converts, logs show `a conversion job was queued` on `stream` and `transcode started` on `worker`.

> **Metrics network access:** `metricsListen` (default port `9091`) is unauthenticated and never exposed by the Ingress. Restricting who can scrape it is opt-in: set `metrics.networkPolicy.enabled: true` in Helm, or on a CNI that enforces NetworkPolicy apply `deploy/networkpolicy-metrics.yaml` (allows port `9091` only from namespace label `kubernetes.io/metadata.name: monitoring` while keeping client port `8420` open). See [metrics.md](metrics.md).

## Graceful shutdown and zero-disruption node drains

The `api` and `stream` Deployments use `strategy: RollingUpdate` (`maxUnavailable: 0, maxSurge: 1`), `readinessProbe` on `GET /readyz`, and `terminationGracePeriodSeconds: 40`. On `SIGTERM` or `SIGINT`, each pod flips `/readyz` to `503` immediately, keeps the HTTP listener open for 5 s while endpoint updates propagate, drains in-flight requests for up to 20 s, shuts down background loops (`stream` deletes its `transcode_nodes` row within 5 s) and the metrics listener, flushes queued failure traces, closes Postgres, and exits `0`.

The `worker` Deployment uses `strategy: RollingUpdate` (`maxUnavailable: 0, maxSurge: 1`) and `terminationGracePeriodSeconds: 60`. On `SIGTERM` or `SIGINT`, the worker stops taking new jobs, subtitle extractions, scans, reads, and enrichment immediately, yields watch leadership, marks `transcode_nodes.draining = true` (so admission and autoscaling stop counting it as available capacity while its heartbeat stays alive), sets `jellyscale_worker_draining` to `1`, cancels background `prepare` jobs promptly, lets active live viewer jobs finish and upload their current in-progress segment(s) within 30 s before handing off to a peer or replacement via the made store, then stops liveness (10 s stop bound), removes its row and closes Postgres within 5 s, and exits `0`. A second `SIGTERM`/`SIGINT` exits immediately. On single-node or tight-capacity clusters that cannot fit a surge worker during rolling updates, set `worker.strategy.rollingUpdate.maxSurge: 0` and `worker.strategy.rollingUpdate.maxUnavailable: 1`.

The default single replica for `api` and `stream` handles rolling restarts without downtime, but a voluntary node drain still leaves a brief gap unless you run at least 2 replicas. Optional `PodDisruptionBudget` resources (`minAvailable: 1`) are therefore disabled by default and gated on `replicas > 1` (or `autoscaling.minReplicaCount > 1` for autoscaled workers) so a 1-replica deployment never blocks node drains:

- **Helm:** set `api.replicas: 2`, `api.podDisruptionBudget.enabled: true`, `stream.replicas: 2`, `stream.podDisruptionBudget.enabled: true`, and `worker.podDisruptionBudget.enabled: true`.
- **Kustomize:** add `components/pdb` to your overlay's `components:` list (scales `api` and `stream` to `2` replicas and adds `PodDisruptionBudget` objects for `api`, `stream`, and `worker`).

## Upgrade

Database migrations are forward-only, and `minimum_revision` is checked only at pod startup. Stop **all** replicas (`api`, `worker`, `stream`) before upgrading so an upgraded `api` pod never migrates Postgres under running old pods:

```sh
# If KEDA autoscaling is enabled, pause it first so it does not restart old workers:
kubectl -n jellyscale annotate scaledobject jellyscale-worker autoscaling.keda.sh/paused-replicas=0

kubectl -n jellyscale scale deployment/jellyscale-api deployment/jellyscale-worker deployment/jellyscale-stream --replicas=0
kubectl -n jellyscale wait --for=delete pod -l app.kubernetes.io/name=jellyscale --timeout=5m
helm upgrade jellyscale oci://ghcr.io/jellyscale-org/charts/jellyscale \
  --version <new-version> \
  --namespace jellyscale \
  -f values.yaml

# If KEDA autoscaling is enabled, resume it and restore the warm replicas so a failing scaler never leaves workers at 0:
kubectl -n jellyscale annotate scaledobject jellyscale-worker autoscaling.keda.sh/paused-replicas-
kubectl -n jellyscale scale deployment/jellyscale-worker --replicas=2

kubectl -n jellyscale wait cluster/jellyscale-db --for=condition=Ready --timeout=10m
for role in api worker stream; do kubectl -n jellyscale rollout status deploy/jellyscale-$role --timeout=10m; done
```

Active playbacks stop during the upgrade and resume from where the viewer left off. See [alpha-status.md](alpha-status.md#upgrade-expectations) for migration and rollback rules.

**Scheduled scans upgrade note:** Workers now run scheduled scans every `15m` by default (coordinated in Postgres across replicas), covering both disk and S3 locations. To change the interval or turn scheduled scans off, set `scan.interval` (for example `scan.interval = 1h` or `scan.interval = off`) after upgrading all roles; remove `scan.interval` and ensure no `scheduled` scan is waiting or running before rolling back to an older release. See [collection.md](collection.md#scanning) for the 60-minute half-done move grace limit and estimated S3 listing costs.

**Local disk watching upgrade note:** On Linux, workers now watch locally watchable disk locations automatically by default (`location.<name>.watch = auto`) using `inotify`, covering `ext4`, `xfs`, `btrfs`, `zfs`, `tmpfs`, `overlayfs`, `f2fs`, and `bcachefs` and falling back cleanly on `nfs`, `cifs`/`smb`, `smb2`, `9p`, `ceph`, `fuse`, unknown filesystem types, and `kind = s3`. Set `location.<name>.watch = off` to disable watching for a location. Turning `scan.interval = off` for a long reorganization no longer stops additions on watched locations unless `location.<name>.watch = off` is also set; with scheduled scans off, missed events and fallen-back locations get no additions until a requested scan or worker start. Upgrade all roles before adding `location.<name>.watch`, and remove it before rolling back ([collection.md](collection.md#local-disk-watching)).

## Remove

Back up first if you may want to restore ([backup-restore-and-removal.md](backup-restore-and-removal.md#back-up)), then uninstall the release and delete the namespace:

```sh
helm uninstall jellyscale --namespace jellyscale
kubectl delete namespace jellyscale
```

`helm uninstall` keeps the bundled CloudNativePG `Cluster` (`jellyscale-db`) and its volume because of `helm.sh/resource-policy: keep` (switching `database.cnpg.enabled: false` keeps it too). Deleting the namespace removes it, or delete `cluster/jellyscale-db` explicitly if keeping the namespace.

If your storage class uses `persistentVolumeReclaimPolicy: Retain`, delete only the released database and made volumes — **never delete `jellyscale-films`**:

```sh
kubectl get pv
kubectl delete pv <the released database volume> <the released made volume>
```

For `s3`, delete the `made` bucket's objects yourself. Originals are never deleted (`jellyscale-films` is mounted read-only, and the S3 `films` key cannot write). To reinstall on the same `jellyscale-films` PV, clear its claim reference first:

```sh
kubectl patch pv jellyscale-films --type json -p '[{"op":"remove","path":"/spec/claimRef"}]'
```

## Raw manifests (Kustomize)

`deploy/kustomize/` remains supported for operators who prefer raw manifests:

1. Copy `deploy/kustomize/` and replace placeholders (`grep -rnE 'example|your-client-id|0000000000000000' deploy/kustomize`) in `base/ingress.yaml`, your overlay's `jellyscale.conf`, and `kustomization.yaml` (image `newName` and pinned `digest`).
2. Create the same namespace and secrets listed above.
3. Apply: `kubectl apply -k deploy/kustomize/overlays/filesystem` (or `overlays/s3`).
4. Upgrade by scaling `api`, `worker`, and `stream` to `0` (if KEDA autoscaling is enabled, annotate `scaledobject/jellyscale-worker` with `autoscaling.keda.sh/paused-replicas=0` first; after applying, remove it with `autoscaling.keda.sh/paused-replicas-` and run `kubectl -n jellyscale scale deployment/jellyscale-worker --replicas=2`), updating `digest`, and re-applying `kubectl apply -k`.
5. Remove with `kubectl delete -k deploy/kustomize/overlays/filesystem` (or `overlays/s3`) and `kubectl delete namespace jellyscale`.

Optional GPU decode and KEDA worker autoscaling components are documented in [scaling-and-gpu.md](scaling-and-gpu.md).

## Reference docs

- [configuration.md](configuration.md) — `jellyscale.conf`, secrets, roles, capacity/budgets, routing, and building/pinning images.
- [sign-in.md](sign-in.md) — OIDC setup, operator groups, accounts, and profiles.
- [scaling-and-gpu.md](scaling-and-gpu.md) — optional GPU decode and KEDA worker autoscaling.
- [metrics.md](metrics.md) — Prometheus `/metrics` listener and metric tables.
- [backup-restore-and-removal.md](backup-restore-and-removal.md) — backups, restores, and full removal procedures.
- [alpha-status.md](alpha-status.md) — capabilities, tested versions, known limitations, and upgrade expectations.
