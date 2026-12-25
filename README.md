![Jellyscale distributed video streaming](docs/images/jellyscale-hero.jpg)

# jellyscale

A self-hosted, horizontally scalable, video-only streaming server for private collections of films and shows, with an open, published `v1` HTTP client API so anyone can build clients ([Octave](https://github.com/jellyscale-org/octave) is the first). Originals stay read-only on local disks or S3-compatible object storage, with PostgreSQL as the only shared coordination service.

**Status: Alpha.** Early-adopter Kubernetes software; not recommended for general production use, and no web UI is bundled. See [alpha status and expectations](docs/operating/alpha-status.md).

## Quick Start (Kubernetes)

Prerequisites:
- Kubernetes with a default HTTPS ingress controller and **CloudNativePG `1.31.0`** (`kubectl apply --server-side -f https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v1.31.0/cnpg-1.31.0.yaml`).
- **Any standard OIDC identity provider** (tested with PocketID `2.19.3+`, Keycloak `26.8.2`, and Zitadel `v4.22.0`) with redirect URI `https://<your-host>/api/v1/sign-in/return` ([sign-in setup](docs/operating/sign-in.md)).
- Read-only `films` storage plus read-write-delete `made` storage (`filesystem` or `s3`), and a release image digest pinned in your copied `deploy/kustomize/` overlay ([installing guide](docs/operating/installing.md)).
- Placeholders replaced in `deploy/kustomize/base/ingress.yaml`, your overlay's `jellyscale.conf`, and `kustomization.yaml`.

1. Create namespace and secrets:

   ```sh
   kubectl create namespace jellyscale
   kubectl -n jellyscale create secret generic jellyscale-identity \
     --from-literal=client-secret=<client-secret> \
     --from-literal=seal-key="$(head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=')"
   kubectl -n jellyscale create secret tls jellyscale-tls --cert=<cert-file> --key=<key-file>
   # s3 overlay only:
   kubectl -n jellyscale create secret generic jellyscale-films-key \
     --from-literal=access-key-id=<id> --from-literal=secret-access-key=<secret>
   kubectl -n jellyscale create secret generic jellyscale-made-key \
     --from-literal=access-key-id=<id> --from-literal=secret-access-key=<secret>
   ```

2. Apply the storage overlay:

   ```sh
   kubectl apply -k deploy/kustomize/overlays/filesystem   # or overlays/s3
   ```

3. Wait and verify:

   ```sh
   kubectl -n jellyscale wait cluster/jellyscale-db --for=condition=Ready --timeout=10m
   for role in api worker stream; do kubectl -n jellyscale rollout status deploy/jellyscale-$role --timeout=10m; done
   curl -fsS https://<your-host>/api
   ```

## Deploy & Operate

Get Jellyscale running and operated without learning internals:

- [docs/operating/installing.md](docs/operating/installing.md): Kubernetes install, smoke check, upgrade, and removal.
- [docs/operating/configuration.md](docs/operating/configuration.md): `jellyscale.conf`, secrets, roles, routing, and image pinning/building.
- [docs/operating/sign-in.md](docs/operating/sign-in.md): OIDC identity provider setup and account management.
- [docs/operating/scaling-and-gpu.md](docs/operating/scaling-and-gpu.md): optional Intel i915 VAAPI GPU decode and KEDA worker autoscaling.
- [docs/operating/metrics.md](docs/operating/metrics.md): Prometheus `/metrics` listener and metric reference.
- [docs/operating/backup-restore-and-removal.md](docs/operating/backup-restore-and-removal.md): backup, restore, and removal procedures.
- [docs/operating/alpha-status.md](docs/operating/alpha-status.md): supported capabilities, tested versions, known limitations, and upgrade expectations.

## How It Works

Architecture, playback decisions, and contributor docs:

- [docs/how-it-works.md](docs/how-it-works.md): visual guide with Mermaid diagrams for cluster topology, playback decisions, and worker coordination.
- [ARCHITECTURE.md](ARCHITECTURE.md): roles (`api`, `stream`, `worker`) and system invariants.
- [DOMAINS.md](DOMAINS.md): domain boundaries and rules.
- [docs/engine/README.md](docs/engine/README.md): video engine invariants and measurements.
- [docs/client-contract.md](docs/client-contract.md): generated `v1` client API contract reference.
- [docs/client-development.md](docs/client-development.md): run a local development server for building and testing clients.
- [CONTRIBUTING.md](CONTRIBUTING.md): how to contribute (open an issue before starting).

## License

GPL-3.0-or-later. No code is copied from other media servers.
