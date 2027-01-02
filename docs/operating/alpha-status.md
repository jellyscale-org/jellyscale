# Alpha status and expectations

This is a **pre-release alpha** intended for technically competent early adopters operating Kubernetes who can provision Postgres (CloudNativePG), a standard OIDC identity provider (tested with PocketID `2.19.3+`, Keycloak `26.8.2`, and Zitadel `v4.22.0`), HTTPS ingress, and read-only media storage, and who are comfortable reading logs and running CLI operator commands. It makes no claim of continuous availability or production readiness.

## Supported capabilities

- **Three horizontally scalable roles** (`api`, `stream`, `worker`) deployed from one multi-arch container image (`linux/amd64`, `linux/arm64`) behind a single HTTPS origin (`/api/stream/` to `stream`, the rest of `/api` to `api`), serving API contract `v1`.
- **Storage backends:** local disk mounts and S3-compatible object storage (path-style requests) for read-only film locations and a separate read-write-delete `made.location`. Originals are never written to or deleted.
- **Sign-in and access control:** OIDC authorization code flow with PKCE (S256) and refresh tokens for web, phone, and TV code-approval sign-in; operator role assignment by group or subject; account, device, and profile CLI management (`jellyscale account`, `jellyscale people`).
- **Library and metadata:** scanning, change fingerprinting, track/chapter/font/sidecar reading, peak-bitrate scanning for data caps, and optional TMDB facts, posters, backdrops, and episode stills (`JELLYSCALE_TMDB_API_KEY`).
- **Playback and transcoding** (engine output version `20`): direct file delivery, stream-copy HLS with mid-play copy fallback disclosure (`Jellyscale-Delivery-Revision`, `getPlaybackDelivery`, `jellyscale playback explain`, and stream warning logs), live transcoding and HDR tone mapping, shared two-worker slow encodes, optional prepared renditions (`1080p` proactive SDR and `4k-hdr` on-demand 10-bit HDR within `made.budget`), viewer data caps, per-account stream limits, automatic higher-fidelity re-encode selection (preserving surround/lossless/immersive audio and language hints), WebVTT text subtitles, PGS-to-text OCR (Tesseract 5.5.6 with 11 Latin `tessdata_fast` packs), bitmap cue image subtitles on direct and copied playback, and playback CLI tools (`list`, `stop`, `trace`, `explain`, `simulate`).
- **Deployment options:** published OCI Helm chart (`oci://ghcr.io/jellyscale-org/charts/jellyscale`) and raw Kustomize manifests (`deploy/kustomize/`) with optional Intel i915 VAAPI GPU decode (`linux/amd64` image only) and KEDA PostgreSQL-triggered worker autoscaling.
- **Observability:** unauthenticated Prometheus `/metrics` listener (for trusted operator networks only) and the `tools/conformance` contract verification suite.

## Tested clients and versions

- **Identity providers:** any standard OIDC provider meeting the [sign-in requirements](sign-in.md#what-your-provider-must-offer). Tested with PocketID `2.19.3+` (v2, in CI), Keycloak `26.8.2` (Playwright; refresh-token renewal not separately run), and Zitadel `v4.22.0` (Playwright; refresh-token renewal not separately run, embedded Login V1 lacks native consent and group claims). See the [tested identity providers table](sign-in.md#tested-identity-providers).
- **Browsers (sign-in, TV approval, reference player):** browsers must send `Sec-Fetch-Site` (Chrome 76+, Firefox 90+, Safari 16.4+). Tested against PocketID `2.19.3` with Chromium 156 (virtual authenticator) and Firefox (virtual passkeys), Android 16 emulator Chrome 133 (one-time login code, not passkey), and Keycloak `26.8.2` and Zitadel `v4.22.0` with Playwright.
- **Kubernetes dependencies:** CloudNativePG `1.31.0`, Postgres `18.4` (`ghcr.io/cloudnative-pg/postgresql:18.4-minimal-trixie`), and optional KEDA `2.21.1` (with pgx `5.13`).
- **Image media toolchain:** FFmpeg/FFprobe `9.1`, Tesseract `5.5.6`, Leptonica `1.87.0`.
- **Object storage measured:** single-node SeaweedFS `4.50` and Garage `2.1.0`.
- **Not tested / unproven:** passkey sign-in on real Android phones or emulators; sign-in and playback from client apps (such as Octave); Apple devices (Safari, iOS, tvOS); AWS S3; EKS/GKE GPU setup; the `linux/arm64` Tesseract binary beyond emulation; multi-node high availability or production-scale load.

## Known limitations

- **No built-in HA or web UI:** the reference install runs a single Postgres instance and implies no high availability for database, storage, or identity provider. These manifests do not bundle a web client; serve a compatible web client (such as Octave Web) separately at `/` on the same origin.
- **Unplayable media types:** disc images and disc folders (`.iso`, `BDMV`, `VIDEO_TS`) are detected but cannot be played yet. Convert them to an MKV file without re-encoding; jellyscale does not decrypt protected discs. Sidecar sound files (`.mka`, `.ac3`, `.eac3`, `.dts`, `.thd`, `.aac`, `.m4a`, `.flac`) are listed but cannot be played yet.
- **Automatic video-upgrade trade-offs:** optional automatic video upgrades skip a re-encode (`preserves-audio`, an interim limitation until independent media renditions are built) when it would drop or downgrade reproducible surround (>2ch), lossless, or immersive audio, or (`preserves-language`) when it lacks a preferred language hint.
- **Mid-play copy fallback details:** fallbacks are disclosed via `Jellyscale-Delivery-Revision`, `getPlaybackDelivery`, `jellyscale playback explain`, and a `stream` warning log. An open-GOP switch loses frames decoded after the switch keyframe (for example, 2 frames for x265 default at 24 fps), and HDR copy fallbacks lose resolution above 1080p, HDR10+ dynamic metadata, Dolby Vision RPUs, and enhancement layers.
- **Backup and restore limitations:** restoring an older backup can sign people out if sign-in renewal tokens rotated after the backup was taken. Rehearsing a restore beside a live instance with the same seal key risks signing people out of both; use a new seal key instead, which drops provider-group operator status until each person signs in again. Prepared versions restored without the `made.location` copy are not remade automatically (see [backup-restore-and-removal.md](backup-restore-and-removal.md)).
- **Version changes during playback:** playing through a file-version check on an actively playing film is not built yet; `film-changed` ends playback until the new version is ready.
- **GPU and worker process limits:** the `linux/arm64` image carries no Intel VAAPI driver (CPU only unless rebuilt with vendor drivers). The Linux `worker` process is non-dumpable (`prctl(PR_SET_DUMPABLE, 0)`), so it produces no core dumps and cannot be attached by a same-user debugger.
- **Browser and provider limits:** Safari removes script-writable storage after seven days unused (unverified, effectively shortening the 14-day idle web sign-in limit). Jellyscale cannot revoke PocketID browser sessions directly; removals at the provider take up to an hour while it answers. Rare legacy subtitle encodings (e.g., Serbian Latin in Windows-1250, Thai, Cyrillic in Big5) can be misdetected; convert them to UTF-8.

## Upgrade expectations

- During alpha, releases may change behavior and add forward-only database migrations; no backwards-compatibility or zero-downtime upgrade promise is made.
- Database migrations are forward-only. Stop **all** replicas (`api`, `worker`, `stream`) before applying a new image, and roll back only to a release that supports the database's `minimum_revision`.
- Every role and command refuses unknown configuration keys and unknown `prepare` targets: upgrade all roles before adding a new setting, and remove the setting before rolling back.
- A release that raises the prepared copies' version number, which an engine output version update does not, drops every prepared picture copy: they are re-encoded live until made again ([upgrades and rollbacks](configuration.md)).
- Pin published releases by image index digest from `release.json`, never by mutable tag.
