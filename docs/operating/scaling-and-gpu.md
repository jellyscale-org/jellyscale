# Optional GPU decode and worker autoscaling

Optional configuration for the Helm chart (`deploy/helm/jellyscale/`) and Kustomize components (`deploy/kustomize/`) ([installing.md](installing.md)). Leave them off to run CPU-only with two fixed worker replicas.

## GPU decode (optional)

The default install requests no GPU and requires no vendor CRDs or device plugins. Each worker probes `/dev/dri/renderD*` at start for decode profiles (`h264`, `hevc`, `hevc10`), verified hardware encode (`h264_vaapi` `EncSlice` vs `EncSliceLP`), rate-control modes (`vbr`, `cbr`, `cqp`), and VPP filters (`scale_vaapi`, `tonemap_vaapi`), advertising them in `transcode_nodes.class_cores` as numeric flags (backward-compatible with older replicas). On workers advertising verified encode and matching rate control, live H.264 conversion uses `h264_vaapi` (with GPU-resident VPP scaling and tone mapping when probed valid; see [gpu.md](../engine/gpu.md)). Placement never assigns a bitrate-capped hardware-encode job to a CQP-only node; a node without verified bitrate control (for example when Intel HuC firmware is absent) remains eligible for hardware decode and uncapped/CPU encode. Prepared 1080p renditions remain CPU `libx264 faster CRF 20` by default. With no usable device or matching driver, the worker logs one line and falls back to the CPU path automatically. A job decoded on the GPU is priced at the measured saving so admission counts what that worker really holds; a worker without a usable GPU keeps the CPU price.

The server image includes `intel-media-va-driver-non-free` on `linux/amd64` only (the AMD driver remains out of the default image; NVIDIA GPUs are not used yet, and NVIDIA nodes convert on the processor). Any Linux node with a `/dev/dri/renderD*` device accessible read-write by UID `1000` (render nodes are opened `O_RDWR`, so do not mount `/dev/dri` read-only) and a matching VAAPI driver works — either by mounting `/dev/dri` directly (no device plugin required) or through a vendor device plugin.

### Generic Kubernetes (`hostPath` `/dev/dri`, no device plugin)

Find the node's `render` group GID (commonly `107` or `109`):

```sh
getent group render
```

Because `hostPath` volumes are disallowed under the `baseline` and `restricted` Pod Security Standards profiles, use a namespace policy that allows `hostPath` (or use a vendor device plugin below).

**Helm.**

```yaml
worker:
  gpu:
    enabled: true
    hostPath:
      enabled: true
      path: /dev/dri
      type: DirectoryOrCreate # or Directory to require /dev/dri on every node
    supplementalGroups:
      - 109 # replace with the node's render group GID
```

`DirectoryOrCreate` lets worker pods start and fall back to CPU on nodes without `/dev/dri`; `supplementalGroups` is applied only to worker pods (never `api` or `stream`).

**Kustomize.** Set the `supplementalGroups` GID in `deploy/kustomize/components/gpu-hostpath/worker-gpu-hostpath.yaml` and add the component to your storage overlay's `kustomization.yaml`:

```yaml
components:
  - ../../components/gpu-hostpath
```

### Vendor device plugin (optional)

Use a device plugin when you want Kubernetes scheduling for GPU nodes or `restricted` Pod Security Standards (no `hostPath` volume). Jellyscale never reads the resource name; it probes `/dev/dri/renderD*` inside the container.

- **Intel VAAPI:** `gpu.intel.com/i915` (`intel-media-va-driver-non-free` included in the `linux/amd64` image; Intel HuC firmware is an optional host boost discovered automatically, with no kernel changes or privileged containers required).
- **AMD VAAPI:** `amd.com/gpu` (requires rebuilding the image with the AMD VAAPI driver; HDR films still convert on the processor where the driver has no GPU tone mapping, as Mesa 26.3.1 on a Radeon 610M does not).
- **NVIDIA:** not used yet. Jellyscale has no NVIDIA encode or decode path, so do not request `nvidia.com/gpu`; NVIDIA nodes convert on the processor.

**Helm.**

```yaml
worker:
  gpu:
    enabled: true
    resourceName: gpu.intel.com/i915
    count: 1
    # supplementalGroups: [109] # only if your plugin does not grant UID 1000 group access
```

**Kustomize.** Set the resource name in `deploy/kustomize/components/gpu/worker-gpu.yaml` and add the component to your storage overlay's `kustomization.yaml`:

```yaml
components:
  - ../../components/gpu
```

Device-plugin setup, driver images, and node preparation for managed Kubernetes (EKS, GKE, AKS) are not tested by this project; confirm `/dev/dri/renderD*` is present and accessible read-write by UID `1000` inside the worker pod before relying on GPU pricing.

### Verify startup logs and metrics

Check worker logs immediately after rollout:

```sh
kubectl -n jellyscale logs -l app.kubernetes.io/component=worker --prefix | grep -i gpu
```

Each worker logs one clear outcome:

- **Usable:** `GPU decode discovered` with `device` (for example `/dev/dri/renderD128`), usable decode `profiles` (`h264`, `hevc`, `hevc10`), verified `encode` family (`h264_vaapi`), `entrypoint` (`EncSlice` or `EncSliceLP`), `rate_control` (`vbr`, `cbr`, `cqp`), `vpp` (`scale_vaapi`, `tonemap_vaapi`), and an actionable `note` when encode is absent, CQP-only (for example Intel HuC firmware missing or unloaded), or lacks VPP filters.
- **Missing device:** `no GPU render device directory found; using the CPU path` or `no GPU render device found; using the CPU path`.
- **Permission denied:** `GPU render device permission denied; check supplementalGroups, render group permissions, or device plugin; using the CPU path`.

Confirm advertised profiles via Prometheus metric `jellyscale_worker_gpu_decode_profile{profile}` (`1` for each usable profile; omitted when absent or cooling down after a fault).


## Add workers as viewing grows (optional)

The reference install runs two fixed worker replicas. [KEDA](https://keda.sh) can size that Deployment from demand: install its released operator and CRDs (the `postgresql` scaler is part of it, no add-on; tested with 2.21.1), then enable autoscaling in Helm (`autoscaling.enabled: true` in `values.yaml`) or add the opt-in component to your Kustomize storage overlay's `kustomization.yaml` and apply the overlay as [Deploy](installing.md#raw-manifests-kustomize) says:

```yaml
components:
  - ../../components/autoscaling
```

Nothing else in the install changes, and no jellyscale process knows about KEDA: its operator reads the same Postgres the roles use, through a `postgresql` trigger on the worker `ScaledObject`. The query returns one number and no title, viewer or device leaves the database. No extra service, metrics scraper or cloud API is needed, so the same component applies on a homelab, EKS or GKE. Leaving the component out, or a cluster without KEDA, runs exactly as before: KEDA is optional cluster tooling, not a jellyscale dependency.

**KEDA's login and TLS.** KEDA never uses the database owner's secret `jellyscale-db-app`. The component adds a CloudNativePG `DatabaseRole` that makes the login role `jellyscale_scaler`, generates its password into the secret `jellyscale-scaler-password` and caps it at three connections; no credential is written into a manifest. The role reads only the `worker_scale_demand` view, and writes nothing. The trigger uses `sslmode: verify-full`, so KEDA checks the database's certificate and its `jellyscale-db-rw.jellyscale.svc` name against the CloudNativePG CA. KEDA's `postgresql` scaler has no CA parameter of its own: it hands its connection string to pgx, which reads the CA file named by `PGSSLROOTCERT` in the KEDA operator's own environment. That is how KEDA 2.21.1 and its pgx 5.13 behave; check it again before running another KEDA release. Until both steps below are done the trigger cannot read its number, and `kubectl -n jellyscale describe scaledobject jellyscale-worker` says why.

1. Before applying the component, give the KEDA operator the CA certificate. Copy `ca.crt` alone: `jellyscale-db-ca` also holds `ca.key`, the key that signs the database's certificates, which must not leave the namespace.

   ```sh
   kubectl -n keda create secret generic jellyscale-db-ca-cert \
     --from-file=ca.crt=<(kubectl -n jellyscale get secret jellyscale-db-ca -o jsonpath='{.data.ca\.crt}' | base64 -d)
   ```

   Mount it in the `keda-operator` container and point `PGSSLROOTCERT` at it. With KEDA's Helm chart these values do that; installed from its YAML, add the same volume, mount and variable to the `keda-operator` Deployment.

   ```yaml
   operator:
     env:
       - name: PGSSLROOTCERT
         value: /etc/jellyscale-db-ca/ca.crt
   volumes:
     keda:
       extraVolumes:
         - name: jellyscale-db-ca
           secret:
             secretName: jellyscale-db-ca-cert
       extraVolumeMounts:
         - name: jellyscale-db-ca
           mountPath: /etc/jellyscale-db-ca
           readOnly: true
   ```

2. After applying the component, grant the role read access to `worker_scale_demand` once CloudNativePG has made it. `scaler-grants.sql` grants `CONNECT` on the database, `USAGE` on the `public` schema, and `SELECT` on `worker_scale_demand`, and revokes any direct table or column grants from earlier manifests. It is idempotent; the view is owned by Jellyscale's schema and updated by migrations. The database owner cannot create roles, which is why the role is CloudNativePG's and this step is yours rather than a migration's.

   ```sh
   kubectl -n jellyscale wait databaserole/jellyscale-scaler --for=jsonpath='{.status.applied}'=true
   kubectl -n jellyscale exec -i -c postgres \
     "$(kubectl -n jellyscale get pod -l cnpg.io/cluster=jellyscale-db,cnpg.io/instanceRole=primary -o name)" \
     -- psql -v ON_ERROR_STOP=1 -d jellyscale < deploy/kustomize/components/autoscaling/scaler-grants.sql
   ```

   When installing from the published Helm chart, `scaler-grants.sql` is bundled in the chart and printed in the post-install notes.

   **Upgrading an existing autoscaler.** Upgrade Jellyscale first so the `worker_scale_demand` view exists (the migration grants `SELECT` on it automatically when `jellyscale_scaler` already exists). Then apply the updated `ScaledObject` and re-run `scaler-grants.sql` above to revoke direct table and column grants from the earlier manifest. Rolling back to an earlier release's inline query requires re-applying that release's `scaler-grants.sql`.

What is left to you:

- `PGSSLROOTCERT` applies to every `postgresql` trigger in that KEDA install that names no CA of its own. On a KEDA shared with other databases, put all their CAs in the one file, or give this trigger a full `connection` string with its own `sslrootcert` in a secret you compose from the generated password.
- The copy in `keda` is yours to refresh. CloudNativePG renews its CA 7 days before the end of its 90-day validity; once the CA in the copy expires, KEDA stops trusting the database until you copy `ca.crt` again. A long-lived CA of your own in the cluster's `spec.certificates` avoids that.
- The generated password never changes: with no `password.duration`, CloudNativePG 1.31 generates it once. If it leaks, `kubectl -n jellyscale annotate databaserole jellyscale-scaler cnpg.io/rotatePassword=true` has CloudNativePG generate a new one; then `kubectl -n keda rollout restart deployment/keda-operator`, since KEDA 2.21.1 does not watch the secret and reads it again only when it builds the trigger anew.

**The signal.** The `worker_scale_demand` view (queried by `deploy/kustomize/components/autoscaling/scaledobject.yaml`) returns the number of workers wanted: the two warm replicas plus one for each worker's worth of demand, which is read in reference cores:

- the stored cost of queued jobs in `transcode_jobs` within the queue's 6-second window and of running jobs whose lease lives — the figure behind [`jellyscale_transcode_queue_cores`](metrics.md) plus the room admitted jobs occupy, so scale-down cannot take a worker that is still transcoding;
- a playback that waits: a report found its made film spent (`playbacks.spent_at`, of the span now running) and a segment ask of it was noted held in the last 15 seconds (`playbacks.held_at`). An end needs the same mark, so the signal rises before one. It does not while the made location fails to answer (`playbacks.store_failing_since`) or a store-caused job (`transcode_jobs.slow_cause = 'store'`) runs for the viewer or ended in the last 20 seconds, since more workers do not mend that;
- a machine-caused fall-behind record (`spec_generations.slow_cause = 'machine'`), never a store-caused or film-caused one;
- a refused Play (`playback_failures`) whose reason is `machines-busy` or `machines-too-slow` — cores, memory, scratch or copy-bound capacity.

A fall-behind warning asks for nothing: `playbacks.behind_warned_at` only remembers that a stall was warned about, and the view does not read it. Nor does a held ask beside film that stays ahead of the viewer: a player that buffers ahead holds asks while it plays well. Genuine shortfall — the made film spent and the conversion still behind — shows first as the waiting playback above, and after the end as the machine-caused record above, with the slow job's own running cost while it runs.

Each of the last three asks for one worker's capacity, taken from the live workers' own `transcode_nodes.cores`: the figure admission counts and [`jellyscale_transcode_cores`](metrics.md) reports, which starts from the CPUs a worker was given. A worker given more CPUs is worth more, with no `worker.cores` hand tuning and no cores withheld from a new viewer. With no live worker row the view falls back to the reference install's 4 CPUs, so it still answers while workers start. The reasons are a fixed vocabulary: a slow made location, a viewer's cap, a database outage, `cannot-convert-now` and every other viewer or network health cause adds nothing, so the signal is meant to ask for capacity where the machines, not the made location or the viewer, are the bottleneck. That is intent, not a guarantee: repeated refusals and a too-slow job that cannot be shared can still ask for more workers. Queued work is read in the queue's 6-second window, running work while its lease lives, a waiting playback while its ask was noted held in the last 15 seconds (about the HPA's sync period, and a viewer who waits is noted every few seconds), and the other terms in a 60-second window, so demand that ends decays and the HPA scales back down. This is a scaling signal, not a capacity promise: it says nothing about how many streams one worker holds.

`targetQueryValue: 1` makes the view's value the HPA's desired replica count (the trigger's `metricType: AverageValue` is what makes that independent of how many replicas run now), and `minReplicaCount: 2` keeps the warm spare and is what prevents scale-to-zero: KEDA's activation threshold is ignored when `minReplicaCount` is set. Scale-up has no stabilization delay and scale-down has a five-minute one, one pod per minute. A new pod cannot be scheduled and ready inside the 20-second fall-behind window; the warm spare and the slow scale-down are the headroom that protects active playbacks, and the autoscaler replaces that spare after demand grew. Scale-to-zero and node autoscaling are out of scope: a new worker stays Pending until its node has the CPUs the manifest asks for, which is the cluster's own concern.

**Limits, measured and inferred.** These limits were measured on one disposable, single-node cluster driven with synthetic 4K HDR films, not proved on every cluster; the p50/p95 times below are inferred from the HPA's sync phase rather than measured over a full phase distribution.

- A new worker is replacement capacity, not a rescue for the viewer who caused the scale-up. At the HPA's worst sync phase it was counted about 16 s after demand appeared, and a fresh viewer's first stored segment came about 20 s in, while a queued job is given up after 6 s, or about 12 s if requeued. Over a uniform phase the times infer to p50 ≈ 11 s and p95 ≈ 17.5 s to a counted worker, and ≈ 14 s and ≈ 21 s to that first segment.
- A viewer who waits raises the signal only once a report has found its film spent, and a report judges only a span of 20 s or more, so the earliest is about 20 s after the playback's first report. That is at least a report interval (10 s) before an end, and longer for a conversion nearer real time, as an end also waits for 4 s of film lost since the mark and for production 12 s behind real time over the span: at 0.8x a span of more than 60 s, so about 40 s after the signal can rise. A held ask alone does not raise it, as a player that buffers ahead holds asks while it plays well. A viewer whose film recovered keeps the spent mark until a report finds 20 s ahead or its span begins afresh, and a film made to its last segment is not judged again, so its mark stays; an ask of such a viewer held meanwhile, as by a slow read of the made location that does not fail, asks for a worker. Each waiting playback asks for one worker's capacity, so two viewers of one film ask for two. The replica count follows only up to `maxReplicaCount`, and a running job's own cost already asks for a worker: beside one, a waiting playback adds a replica only where the maximum leaves room for it, and with none running or queued within the window it is the whole ask. The five-minute scale-down takes back what it adds. The rig tests show the rise in the signal, not the time to a counted worker on a cluster.
- A worker started beside busy siblings on the same CPU package can count fewer cores than its CPU allotment — 2.6 to 3.5 of its 4 cores on that host — and may not hold a 4K HDR job on its own. Check the new pod's `transcode capacity` line before assuming it can.
- Lowering `maxReplicaCount`, draining, or rolling a worker sends `SIGTERM` after the replacement finishes its CPU probe and joins `transcode_nodes` (with the default `RollingUpdate` strategy `maxUnavailable: 0, maxSurge: 1` and `terminationGracePeriodSeconds: 60`). On `SIGTERM`, the draining worker stops claiming new jobs/scans/enrichment, yields watch leadership, marks `transcode_nodes.draining = true` (excluded from admission and `worker_scale_demand` while its liveness heartbeat stays alive), cancels background `prepare` jobs immediately, lets active live viewer conversions finish and upload their current in-progress segment(s) within 30 s, then cancels cleanly and exits `0` so a peer or replacement picks up seamlessly from the made store. On single-node or tight-capacity clusters that cannot fit a surge worker, switch `worker.strategy.rollingUpdate` to `maxSurge: 0, maxUnavailable: 1`.

`maxReplicaCount: 3` is the connection budget of a stock Postgres (`max_connections=100`), and the sum is an estimate: each worker pod opens up to its pool's 16 connections plus three direct ones (its liveness lock, its lease keeper, and its liveness looks), and takes further direct connections intermittently for sweep locks and outage probes. The `api` and `stream` pools take 16 each, and each of those roles may open a failure writer's connection of its own — `stream` builds a `playback.Service` too — beside KEDA's query connection. To go higher, raise `spec.postgresql.parameters.max_connections` on the CNPG cluster first and leave headroom for the intermittent connections when recomputing; a worker that cannot take its lock or lease-keeper connection says so in its log and claims nothing.

**Check it.** Read the scaler and the HPA it owns, then the workers themselves:

```sh
kubectl -n jellyscale get scaledobject jellyscale-worker
kubectl -n jellyscale describe hpa keda-hpa-jellyscale-worker   # the external metric and desired replicas
kubectl -n jellyscale get pods -l app.kubernetes.io/component=worker
```

A new worker says `Ready: jellyscale worker.` and logs one `transcode capacity` line with its `cores`, `source`, `bound`, `quota` and `speed` — the capacity it found from its CPU allotment, also served as `jellyscale_transcode_cores`. That it takes load shows in its own `transcode started` lines naming jobs, `jellyscale_transcode_jobs_started_total`, `jellyscale_transcode_jobs_running{kind}` and `jellyscale_transcode_cores_busy` rising, while the cluster-wide `jellyscale_transcode_queue_cores` and `jellyscale_transcode_queue_depth` fall (take one worker's queue figures, never a sum). `a Play was refused` with `reason=machines-busy` or `machines-too-slow` should stop recurring, and `jellyscale_playback_fall_behind_total{cause="machine"}` should not rise. Where a playback does fall behind, the warning `a conversion is falling behind real time; its playback ends if it stays behind` and the end line's `cause`, plus `a Play was refused`'s `cause` and `fix`, say whether the machines, the made location or the film's storage are at fault: only `machine` is an add-worker instruction. A store-caused `cause` on `jellyscale_playback_fall_behind_total` or in those logs is a reason to investigate the made location, and a `film` one the storage the films are read from, not to grow the worker count.
