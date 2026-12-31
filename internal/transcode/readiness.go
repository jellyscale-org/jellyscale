package transcode

import (
	"context"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

// ClusterNode describes one live transcode worker as idle-cluster capacity
// evaluation sees it, decoupled from any currently running jobs.
type ClusterNode struct {
	ID        string
	Cores     float64
	Start     float64
	NoHelpers bool
	Memory    int64
	Scratch   int64
	GPU       []string
	Classes   map[string]float64
}

// UnconfirmedRehearsal reports whether this worker carries an unconfirmed
// restricting start-up tone-map rehearsal reading.
func (n ClusterNode) UnconfirmedRehearsal() bool {
	return n.Classes[rehearsalUnconfirmedKey] > 0
}

// HasHWEncode reports whether this worker advertises verified hardware encode
// capability.
func (n ClusterNode) HasHWEncode() bool {
	return gpuCapabilitiesFromClasses(n.Classes).EncodeFamily != ""
}

func (n ClusterNode) toCapNode() capNode {
	return capNode{
		ID:        n.ID,
		Cores:     n.Cores,
		Start:     n.Start,
		NoHelpers: n.NoHelpers,
		Memory:    n.Memory,
		Scratch:   n.Scratch,
		GPU:       slices.Clone(n.GPU),
		Classes:   maps.Clone(n.Classes),
	}
}

func toCapNodes(nodes []ClusterNode) []capNode {
	out := make([]capNode, len(nodes))
	for i, n := range nodes {
		out[i] = n.toCapNode()
	}
	return out
}

// ClusterSnapshot is a read-only point-in-time view of live cluster workers,
// version and store consistency, and transient background/viewer load.
type ClusterSnapshot struct {
	OutputVersion         int
	Nodes                 []ClusterNode
	OtherVersionWorkers   int
	WorkerVersions        []int
	StoreMismatch         string
	LiveWorkerCount       int
	BusyWorkers           int
	RunningViewerJobs     int
	QueuedViewerJobs      int
	RunningHelperJobs     int
	RunningPrepareJobs    int
	JoiningWorkers        int
	UnconfirmedRehearsal  int
	GPUWorkers            int
	HardwareEncodeWorkers int
	SlowCooldownSpecs     int
}

// ReadClusterSnapshot reads live transcode workers, version/store health, and
// transient job/cooldown counts from q without modifying state.
func ReadClusterSnapshot(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}, version int) (ClusterSnapshot, error) {
	if version == 0 {
		version = playback.OutputVersion
	}
	snap := ClusterSnapshot{OutputVersion: version}

	rawNodes, err := readNodes(ctx, q, capQuery{
		Filter:        "NOT locked OR " + lockHeld("id"),
		OutputVersion: version,
	})
	if err != nil {
		return snap, err
	}
	nodeIDs := make([]string, len(rawNodes))
	snap.Nodes = make([]ClusterNode, len(rawNodes))
	for i, n := range rawNodes {
		nodeIDs[i] = n.ID
		cn := ClusterNode{
			ID:        n.ID,
			Cores:     n.Cores,
			Start:     n.Start,
			NoHelpers: n.NoHelpers,
			Memory:    n.Memory,
			Scratch:   n.Scratch,
			GPU:       slices.Clone(n.GPU),
			Classes:   maps.Clone(n.Classes),
		}
		snap.Nodes[i] = cn
		if cn.UnconfirmedRehearsal() {
			snap.UnconfirmedRehearsal++
		}
		if len(cn.GPU) > 0 {
			snap.GPUWorkers++
		}
		if cn.HasHWEncode() {
			snap.HardwareEncodeWorkers++
		}
	}
	snap.LiveWorkerCount = len(snap.Nodes)

	workers, versionWorkers, workerVersions, err := (&Jobs{}).LiveWorkerVersions(ctx, q, version)
	if err != nil {
		return snap, err
	}
	snap.WorkerVersions = workerVersions
	snap.OtherVersionWorkers = max(0, workers-versionWorkers)

	mismatch, err := storeMismatch(ctx, q)
	if err != nil {
		return snap, err
	}
	snap.StoreMismatch = mismatch

	err = q.QueryRow(ctx, `SELECT
		count(DISTINCT worker) FILTER (WHERE state = 'running' AND worker = ANY($4::text[])),
		count(*) FILTER (WHERE state = 'running' AND NOT helper),
		count(*) FILTER (WHERE state = 'queued' AND NOT helper),
		count(*) FILTER (WHERE state = 'running' AND helper AND NOT prepare),
		count(*) FILTER (WHERE state = 'running' AND prepare)
		FROM transcode_jobs
		WHERE output_version = $1 AND kind = ANY($5) AND `+liveJobSQL("", "$2", "$3"),
		version, queueTimeout.Seconds(), reserveTimeout.Seconds(), nodeIDs, knownJobKinds).
		Scan(&snap.BusyWorkers, &snap.RunningViewerJobs, &snap.QueuedViewerJobs, &snap.RunningHelperJobs, &snap.RunningPrepareJobs)
	if err != nil {
		return snap, err
	}

	err = q.QueryRow(ctx, `SELECT count(*) FROM transcode_nodes
		WHERE roles = 'worker' AND output_version = $1
			AND seen_at > now() - make_interval(secs => $2)
			AND slots = 0 AND cores = 0 AND NOT locked AND NOT draining`,
		version, liveTiming("counted").Seconds()).Scan(&snap.JoiningWorkers)
	if err != nil {
		return snap, err
	}

	err = q.QueryRow(ctx, `SELECT count(*) FROM spec_generations
		WHERE slow_cause = 'machine' AND slow_at IS NOT NULL
			AND slow_at > now() - $1::bigint * interval '1 millisecond'`,
		defaultGPUCooldown.Milliseconds()).Scan(&snap.SlowCooldownSpecs)
	if err != nil {
		return snap, err
	}
	return snap, nil
}

// EvaluateEmptyCluster judges whether spec would be admitted on an idle cluster
// holding nodes, ignoring all live transcode_jobs load. When spec is an
// eligible live H.264 re-encode without an explicit Encoder, qualified GPU
// encode pipelines advertised by nodes are evaluated before CPU libx264.
func EvaluateEmptyCluster(nodes []ClusterNode, spec playback.Spec) Admission {
	adm, _ := EvaluateEmptyClusterExplain(nodes, spec, true)
	return adm
}

// EvaluateEmptyClusterExplain is EvaluateEmptyCluster with explicit control
// over hardware-encode candidate selection (false for sources such as
// interlaced video that always run on CPU). It returns the Admission and the
// winning GPUEncodeChoice (zero value when evaluated on CPU or copy).
func EvaluateEmptyClusterExplain(nodes []ClusterNode, spec playback.Spec, allowGPU bool) (Admission, GPUEncodeChoice) {
	if len(nodes) == 0 {
		return Admission{
			Reason: playback.NoWorkerRunning,
			Text:   "no transcode worker of this output version is running",
		}, GPUEncodeChoice{}
	}
	capNodes := toCapNodes(nodes)
	if allowGPU && spec.Encoder == "" && !spec.Prepared && !spec.HDRReencode() &&
		spec.Subtitle == nil && !spec.AudioOnly && !spec.Copy && spec.ToneMap != playback.HLG {
		candidates := selectGPUEncodeCandidatesFromState(capNodes, nil, GPUEncodeRequest{
			Version:     playback.OutputVersion,
			ToneMap:     spec.ToneMap != "",
			Capped:      false,
			Decode:      spec.GPUDecode,
			SourceCodec: spec.SourceCodec,
			Height:      max(spec.SourceHeight, spec.Height),
			FrameRate:   spec.SourceFrameRate,
		})
		for _, choice := range candidates {
			gpuSpec := spec
			gpuSpec.Encoder = choice.Encoder
			gpuSpec.EncodeEntrypoint = choice.Entrypoint
			gpuSpec.EncodeRC = choice.RCMode
			gpuSpec.GPUVPPScale = choice.VPPScale
			gpuSpec.GPUToneMap = choice.VPPToneMap
			job, err := capOf(gpuSpec)
			if err != nil {
				continue
			}
			adm := judgeAt(capNodes, nil, job, true)
			if adm.Reason == "" {
				return adm, choice
			}
		}
	}
	job, err := capOf(spec)
	if err != nil {
		return Admission{
			Reason: playback.NoWorkerHoldsIt,
			Text:   err.Error(),
		}, GPUEncodeChoice{}
	}
	return judgeAt(capNodes, nil, job, true), GPUEncodeChoice{}
}
