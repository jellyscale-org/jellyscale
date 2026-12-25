# Installing on Kubernetes

Deploy jellyscale with the Kustomize manifests in `deploy/kustomize/`. For system internals see [How It Works](../how-it-works.md); for supported capabilities, tested versions, and known limitations see [alpha-status.md](alpha-status.md).

## Prerequisites

- **Identity provider:** set up any standard OIDC provider (tested with PocketID `2.19.3+`, Keycloak `26.8.2`, and Zitadel `v4.22.0`) on its own `https://` origin first, with redirect URI `https://<your host>/api/v1/sign-in/return` ([sign-in.md](sign-in.md)).
- **CloudNativePG `1.31.0`** (runs the single Postgres `18.4` instance; not HA):

  ```sh
  kubectl apply --server-side -f https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v1.31.0/cnpg-1.31.0.yaml
  ```

- **HTTPS ingress:** a hostname for jellyscale, its TLS certificate, and a default ingress class that does not rewrite paths, does not cache `/api`, and passes the headers listed in [sign-in.md](sign-in.md#addresses-https-and-reverse-proxies).
- **Compute capacity:** `base/worker.yaml` requests and limits 4 CPUs and 4 GiB memory per replica × 2 replicas (8 CPUs and 8 GiB RAM for workers alone, plus ~300m CPU and 1.5 GiB across `api`, `stream`, and Postgres). Lower `replicas` or resource requests in your copied overlay if needed.
- **Server image:** pin `ghcr.io/jellyscale-org/jellyscale` by index digest from `release.json`, or build and push your own from a commit ([configuration.md](configuration.md#the-server-image)).
- **Web UI (optional):** these manifests do not bundle a web client; serve a web client (such as Octave Web) separately at `/` on the same origin ([configuration.md](configuration.md#routing)).

## Choose an overlay

`deploy/kustomize/base/` deploys `api` (1), `worker` (2), `stream` (1) with strategy `Recreate`, one Postgres instance, and the Ingress. Nothing in the reference install is highly available.

| Overlay | `films` (read-only) | `made` (read-write-delete) |
|---|---|---|
| `overlays/filesystem` | Existing `ReadOnlyMany` PV named `jellyscale-films` (`persistentVolumeReclaimPolicy: Retain`, `storageClassName: ""`, capacity ≥ `1Gi`, readable by UID `1000`). A root-owned NFS share ignores `fsGroup`, so make it world-readable or owned by UID `1000`. | Default storage class supporting `ReadWriteMany`. |
| `overlays/s3` | Bucket with `s3:ListBucket` and `s3:GetObject` only (no write or delete). | Separate bucket with `s3:ListBucket`, `s3:GetObject`, `s3:PutObject`, and `s3:DeleteObject` (required for sweep cleanup). Path-style requests (`UsePathStyle: true`). |

Optional Kustomize components for Intel i915 VAAPI GPU decode and KEDA PostgreSQL worker autoscaling are documented in [scaling-and-gpu.md](scaling-and-gpu.md).

## Deploy

1. Copy `deploy/kustomize/` and replace every placeholder (`grep -rnE 'example|your-client-id|0000000000000000' deploy/kustomize`):
   - Hostname in `base/ingress.yaml`.
   - `publicAddress`, `identity.*` (`identity.operatorGroup` or `identity.operators`), and for `s3`, each location's endpoint, bucket, and region in your overlay's `jellyscale.conf`.
   - Image `newName` and pinned `digest` in your overlay's `kustomization.yaml`.
2. Create the namespace and secrets. Store the seal key in your secret store apart from backups.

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

3. Apply your overlay and wait for readiness (roles restart until Postgres is ready on first apply):

   ```sh
   kubectl apply -k deploy/kustomize/overlays/filesystem   # or overlays/s3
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

Sign in with a web client (such as Octave Web), open Films and Shows, and confirm an unpermitted person cannot sign in. When a film converts, logs show `a conversion job was queued` on `stream` and `transcode started` on `worker`.

> **Metrics network access:** `metricsListen` (default port `9091`) is unauthenticated and never exposed by the Ingress. Restricting who can scrape it is opt-in: on a CNI that enforces NetworkPolicy, apply `deploy/networkpolicy-metrics.yaml` (allows port `9091` only from namespace label `kubernetes.io/metadata.name: monitoring` while keeping client port `8420` open). See [metrics.md](metrics.md).

## Upgrade

Database migrations are forward-only, and `minimum_revision` is checked only at pod startup. Stop **all** replicas (`api`, `worker`, `stream`) before applying a new image so an upgraded `api` pod never migrates Postgres under running old pods:

```sh
kubectl -n jellyscale scale deployment/jellyscale-api deployment/jellyscale-worker deployment/jellyscale-stream --replicas=0
kubectl -n jellyscale wait --for=delete pod -l app.kubernetes.io/name=jellyscale --timeout=5m
sed -i 's/^    digest:.*/    digest: sha256:<new digest>/' deploy/kustomize/overlays/filesystem/kustomization.yaml   # or overlays/s3
kubectl apply -k deploy/kustomize/overlays/filesystem   # or overlays/s3
kubectl -n jellyscale wait cluster/jellyscale-db --for=condition=Ready --timeout=10m
for role in api worker stream; do kubectl -n jellyscale rollout status deploy/jellyscale-$role --timeout=10m; done
```

Active playbacks stop during the upgrade and resume from where the viewer left off. See [alpha-status.md](alpha-status.md#upgrade-expectations) for migration and rollback rules.

## Remove

Back up first if you may want to restore ([backup-restore-and-removal.md](backup-restore-and-removal.md#back-up)), then remove the overlay and namespace:

```sh
kubectl delete -k deploy/kustomize/overlays/filesystem   # or overlays/s3
kubectl delete namespace jellyscale
```

If your storage class uses `persistentVolumeReclaimPolicy: Retain`, delete only the released database and made volumes — **never delete `jellyscale-films`**:

```sh
kubectl get pv
kubectl delete pv <the released database volume> <the released made volume>
```

For `s3`, delete the `made` bucket's objects yourself. Originals are never deleted (`jellyscale-films` is mounted read-only, and the S3 `films` key cannot write). To reinstall on the same `jellyscale-films` PV, clear its claim reference first:

```sh
kubectl patch pv jellyscale-films --type json -p '[{"op":"remove","path":"/spec/claimRef"}]'
```

## Reference docs

- [configuration.md](configuration.md) — `jellyscale.conf`, secrets, roles, capacity/budgets, routing, and building/pinning images.
- [sign-in.md](sign-in.md) — OIDC setup, operator groups, accounts, and profiles.
- [scaling-and-gpu.md](scaling-and-gpu.md) — optional GPU decode and KEDA worker autoscaling.
- [metrics.md](metrics.md) — Prometheus `/metrics` listener and metric tables.
- [backup-restore-and-removal.md](backup-restore-and-removal.md) — backups, restores, and full removal procedures.
- [alpha-status.md](alpha-status.md) — capabilities, tested versions, known limitations, and upgrade expectations.
