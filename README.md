# jellyscale

A self-hosted streaming server for a private collection of films and shows, shared with a household, friends and family, or a community. It runs across machines, keeps films on local disks or S3-compatible object storage, and is built for its own apps, [Octave](https://github.com/jellyscale-org/octave). Video only.

**Status: Alpha.** Pre-release software for technically competent early adopters running Kubernetes who are comfortable provisioning PostgreSQL (CloudNativePG), an OIDC identity provider (PocketID), HTTPS ingress, and read-only media storage. It is not yet recommended for general-purpose or production deployments, and it does not bundle a web UI. See [Installing on Kubernetes](docs/operating/installing.md) for supported capabilities, tested clients and versions, known limitations, and upgrade expectations.

- [docs/operating/installing.md](docs/operating/installing.md): Kubernetes install (`deploy/kustomize/`), configuration, metrics, and alpha expectations.
- [docs/operating/sign-in.md](docs/operating/sign-in.md): OIDC identity provider setup and account management.
- [docs/operating/backup-restore-and-removal.md](docs/operating/backup-restore-and-removal.md): backup, restore, and removal procedures.
- [docs/client-contract.md](docs/client-contract.md): generated `v1` client API contract reference.
- [ARCHITECTURE.md](ARCHITECTURE.md): system architecture. [DOMAINS.md](DOMAINS.md): domain boundaries and rules.
- [CONTRIBUTING.md](CONTRIBUTING.md): open an issue before starting anything. [AGENTS.md](AGENTS.md): the rules of working here.

## License

GPL-3.0-or-later. No code is copied from other media servers.
