# Alpha status and expectations

This is a **pre-release alpha** intended for technically competent early adopters operating Kubernetes who can provision Postgres (CloudNativePG), an OIDC identity provider (PocketID), HTTPS ingress, and read-only media storage, and who are comfortable reading logs and running CLI operator commands. It makes no claim of continuous availability or production readiness.

## Supported capabilities

- **Three horizontally scalable roles** (`api`, `stream`, `worker`) deployed from one multi-arch container image (`linux/amd64`, `linux/arm64`) behind a single HTTPS origin (`/api/stream/` to `stream`, the rest of `/api` to `api`), serving API contract `v1`.
- **Storage backends:** local disk mounts and S3-compatible object storage (path-style requests) for read-only film locations and a separate read-write-delete `made.location`. Originals are never written to or deleted.
- **Sign-in and access control:** OIDC authorization code flow with PKCE (S256) and refresh tokens for web, phone, and TV code-approval sign-in; operator role assignment by group or subject; account, device, and profile CLI management (`jellyscale account`, `jellyscale people`).
- **Library and metadata:** scanning, change fingerprinting, track/chapter/font/sidecar reading, peak-bitrate scanning for data caps, and optional TMDB facts, posters, backdrops, and episode stills (`JELLYSCALE_TMDB_API_KEY`).
- **Playback and transcoding** (engine output version `19`): direct file delivery, stream-copy HLS with mid-play copy fallback disclosure (`Jellyscale-Delivery-Revision`, `getPlaybackDelivery`, `jellyscale playback explain`, and stream warning logs), live transcoding and HDR tone mapping, shared two-worker slow encodes, optional prepared renditions (`1080p` proactive SDR and `4k-hdr` on-demand 10-bit HDR within `made.budget`), viewer data caps, per-account stream limits, automatic higher-fidelity re-encode selection (preserving surround/lossless/immersive audio and language hints), WebVTT text subtitles, PGS-to-text OCR (Tesseract 5.5.6 with 11 Latin `tessdata_fast` packs), bitmap cue image subtitles on direct and copied playback, and playback CLI tools (`list`, `stop`, `trace`, `explain`, `simulate`).
- **Optional Kustomize components:** Intel i915 VAAPI GPU decode (`linux/amd64` image only) and KEDA PostgreSQL-triggered worker autoscaling.
- **Observability:** unauthenticated Prometheus `/metrics` listener (for trusted operator networks only) and the `tools/conformance` contract verification suite.

## Tested clients and versions

- **Identity provider:** PocketID `2.19.3` (version 2 only; `2.19.3` or later supported).
- **Browsers (sign-in, TV approval, reference player):** browsers must send `Sec-Fetch-Site` (Chrome 76+, Firefox 90+, Safari 16.4+). Tested against PocketID `2.19.3` with Chromium 156 (virtual authenticator) and Firefox (virtual passkeys), and Android 16 emulator Chrome 133 (one-time login code, not passkey).
- **Kubernetes dependencies:** CloudNativePG `1.31.0`, Postgres `18.4` (`ghcr.io/cloudnative-pg/postgresql:18.4-minimal-trixie`), and optional KEDA `2.21.1` (with pgx `5.13`).
- **Image media toolchain:** FFmpeg/FFprobe `9.1`, Tesseract `5.5.6`, Leptonica `1.87.0`.
- **Object storage measured:** single-node SeaweedFS `4.50` and Garage `2.1.0`.
- **Not tested / unproven:** passkey sign-in on real Android phones or emulators; sign-in and playback from Octave's apps; Apple devices (Safari, iOS, tvOS); AWS S3; EKS/GKE GPU setup; the `linux/arm64` Tesseract binary beyond emulation; multi-node high availability or production-scale load.

## Known limitations

- **No built-in HA or web UI:** the reference install runs a single Postgres instance and implies no high availability for database, storage, or identity provider. These manifests do not serve Octave Web; serve a compatible Octave Web release separately at `/` on the same origin.
- **No Helm chart or manifest bundle in releases:** GitHub Releases attach the release record and container image digest only; apply `deploy/kustomize/` from a checkout at the release tag.
- **Unplayable media types:** disc images and disc folders (`.iso`, `BDMV`, `VIDEO_TS`) are detected but cannot be played yet. Sidecar sound files (`.mka`, `.ac3`, `.eac3`, `.dts`, `.thd`, `.aac`, `.m4a`, `.flac`) are listed but cannot be played yet.
- **Automatic video-upgrade trade-offs:** optional automatic video upgrades skip a re-encode (`preserves-audio`, an interim limitation until independent media renditions are built) when it would drop or downgrade reproducible surround (>2ch), lossless, or immersive audio, or (`preserves-language`) when it lacks a preferred language hint.
- **Mid-play copy fallback details:** disclosure is implemented on `main` (header `Jellyscale-Delivery-Revision`, `getPlaybackDelivery`, `jellyscale playback explain`, and stream warning log). During a mixed-version upgrade, older `stream` replicas do not disclose a fallback and older `api` replicas omit the header. An open-GOP switch loses frames decoded after the switch keyframe (for example, 2 frames for x265 default at 24 fps), and HDR copy fallbacks lose resolution above 1080p, HDR10+ dynamic metadata, Dolby Vision RPUs, and enhancement layers.
- **Backup and restore limitations:** restoring an older backup can sign people out if sign-in renewal tokens rotated after the backup was taken. Rehearsing a restore beside a live instance with the same seal key risks signing people out of both; use a new seal key instead, which drops provider-group operator status until each person signs in again. Prepared versions restored without the `made.location` copy are not remade automatically (see [backup-restore-and-removal.md](backup-restore-and-removal.md)).
- **Version changes during playback:** playing through a file-version check on an actively playing film is not built yet; `film-changed` ends playback until the new version is ready.
- **GPU and worker process limits:** the `linux/arm64` image carries no Intel VAAPI driver (CPU only unless rebuilt with vendor drivers). The Linux `worker` process is non-dumpable (`prctl(PR_SET_DUMPABLE, 0)`), so it produces no core dumps and cannot be attached by a same-user debugger.
- **Browser and provider limits:** Safari removes script-writable storage after seven days unused (unverified, effectively shortening the 14-day idle web sign-in limit). Jellyscale cannot revoke PocketID browser sessions directly; removals at the provider take up to an hour while it answers. Rare legacy subtitle encodings (e.g., Serbian Latin in Windows-1250, Thai, Cyrillic in Big5) can be misdetected; convert them to UTF-8.

## Upgrade expectations

- During alpha, releases may change behavior and add forward-only database migrations; no backwards-compatibility or zero-downtime upgrade promise is made.
- Database migrations are forward-only. Latest migration is `55`; `minimum_revision` is `35` (raised by migrations 9, 10, 11, 13, 14, 18, 20, 26, 27, 29, and 35). Stop **all** replicas (`api`, `worker`, `stream`) before applying a new image, and roll back only to a release that supports the database's `minimum_revision`.
- Every role and command refuses unknown configuration keys and unknown `prepare` targets: upgrade all roles before adding a new setting, and remove the setting before rolling back.
- An engine output version bump (currently `19`) changes spec hashes: prepared renditions from the previous version become unreferenced orphans still counted against `made.budget` until their 30-day expiry, and are not served until remade.
- Some migrations trigger one-time background rereads (such as peak bitrate, VobSub languages, and MP4/MOV SDH title metadata) while existing films stay playable.
- Pin published releases by image index digest from `release.json`, never by mutable tag.


## Replacing the earlier server

Nothing is carried over: accounts and watch history start fresh. Point the new server at the same film folders, read-only. Keep the old database until you are sure, then remove it.
