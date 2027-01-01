# How Jellyscale Works

A visual overview of how jellyscale turns a private collection of films and shows into scalable streaming across Kubernetes. For exact rules and measured invariants, see [ARCHITECTURE.md](../ARCHITECTURE.md), [DOMAINS.md](../DOMAINS.md), and [docs/engine/README.md](engine/README.md).

## Cluster & Role Topology

Every replica runs the same container image, started in one of three roles. Roles never call each other directly — they coordinate through **Postgres** and share bytes through object storage or shared disks.

```mermaid
flowchart LR
    Client["Clients (e.g. Octave)"] --> Ingress["HTTPS Ingress"]
    Ingress -- "/api" --> API["api role (requests)"]
    Ingress -- "/api/stream/" --> Stream["stream role (bandwidth)"]

    API --> Postgres[("PostgreSQL (state, plans, job queue)")]
    Stream --> Postgres
    Workers["worker pool (scaled on queue/cores)"] --> Postgres

    Stream -- "read-only" --> Films[("films storage (Disk or S3)")]
    Workers -- "read-only" --> Films

    Stream -- "read" --> Made[("made cache (Disk or S3)")]
    Workers -- "read / write / delete" --> Made
```

### The three roles

- **`api`** answers client requests: sign-in, browsing, search, starting a Play, and tracking playback position. It holds no media files and needs no FFmpeg.
- **`stream`** delivers bytes: direct original files, HLS playlists, converted segments, subtitles, and artwork. It scales horizontally on network bandwidth.
- **`worker`** runs media tools (FFmpeg, FFprobe, Tesseract): library scanning, fingerprinting, segment conversion, subtitle extraction/OCR, and artwork generation. Workers are stateless and replaceable; jobs are leased and pulled only when a worker has room.

### Why originals are strictly read-only

Your `films` storage is separated from `made` storage at every layer:

- Workers mount `films` **read-only** (or use a read-only S3 key with only `ListBucket` and `GetObject`).
- Everything jellyscale generates — HLS segments, extracted subtitles, fonts, posters, stills, and prepared renditions — lives in `made`, under a configurable retention clock and storage budget (`made.budget`).
- Losing or wiping `made` never harms your library. Deleting an instance never touches `films`.

## Playback Decision Flow

Jellyscale is **fidelity-first**. On every Play request, `api` checks what the viewer's device supports, any viewer data cap, and the film's exact tracks, then picks the least destructive delivery path that works.

```mermaid
flowchart TD
    Play["Play request"] --> DirectCheck{"Device plays file as-is within cap?"}
    DirectCheck -- "Yes" --> DirectPlay["Direct Play (zero transcode)"]
    DirectCheck -- "No" --> CopyCheck{"Keyframes and codec allow stream copy?"}
    CopyCheck -- "Yes" --> StreamCopy["HLS Stream Copy (copy video, convert audio/subs)"]
    CopyCheck -- "No" --> PreparedCheck{"Prepared rendition ready?"}
    PreparedCheck -- "Yes" --> Prepared["Serve Prepared Rendition (no live wait)"]
    PreparedCheck -- "No" --> Admit{"Admission check (CPU, memory, scratch)"}
    Admit -- "Fits" --> Live["Live Transcode (re-encode to HLS)"]
    Admit -- "No room" --> Refuse["Refuse cleanly (machines-busy / machines-too-slow)"]
```

- **Direct Play** sends the original file straight from `films` via `stream`. Zero CPU transcoding.
- **HLS Stream Copy** keeps the original encoded video frames untouched while repackaging into HLS and converting only incompatible audio or subtitle tracks.
- **Prepared Rendition** serves a pre-built rendition (a `1080p` SDR copy of a 4K film made ahead and kept while the film is, or `4k-hdr` on demand) from `made` when `location.<name>.prepare` and `made.budget` are configured. A 4K film the device cannot play as it is takes a ready rendition before any live conversion.
- **Live Transcode** runs only when necessary, and only after admission confirms enough CPU, memory, and scratch capacity across workers. If capacity is missing, playback is refused with an explicit reason instead of stalling everyone watching.

## Distributed Admission & Worker Loop

Because roles never call each other, playback coordination stays durable and horizontally scalable across replicas:

```mermaid
sequenceDiagram
    participant C as Client
    participant A as api
    participant P as Postgres
    participant S as stream
    participant W as worker
    participant F as films (read-only)
    participant M as made (cache)

    C->>A: Play request
    A->>P: Read worker capacity, check budgets, admit & reserve slot
    A-->>C: Playback plan & media link
    C->>S: Request HLS playlist / segment (/api/stream/...)
    S->>M: Check if segment is already stored
    alt Segment missing
        S->>P: Queue conversion job (or promote reservation)
        W->>P: Claim leased job within CPU/mem/scratch budgets
        W->>F: Read source media
        W->>M: Write finished segment
    end
    S->>M: Read segment bytes
    S-->>C: Serve playlist & segment
```

- **Admission is shared:** `api` reserves room in Postgres under a placement lock before returning a plan, so concurrent Plays on different `api` replicas cannot oversubscribe the same worker.
- **Output is worker-independent:** any worker can claim or resume a spec's job, and segment bytes depend only on the stored plan's spec, never on which worker ran FFmpeg.
- **Backpressure is visible:** overload turns into a measurable queue in Postgres rather than dropped connections, giving [optional KEDA autoscaling](operating/scaling-and-gpu.md#add-workers-as-viewing-grows-optional) a clean signal to add workers.

## Deep Dive

- [ARCHITECTURE.md](../ARCHITECTURE.md) — role boundaries and the nine architectural rules.
- [DOMAINS.md](../DOMAINS.md) — the seven domains, ownership, and data flow.
- [docs/engine/README.md](engine/README.md) — segments, stream copy, workers, capacity learning, subtitles, stores, and Postgres scale measurements.
- [docs/client-contract.md](client-contract.md) — generated `v1` HTTP contract served to clients.
