package transcode

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

// Capacity is counted in cores, memory and scratch space. A worker's row says
// how many cores it has (transcode_nodes.cores: what it learned) and its static
// memory and scratch budgets, a job costs what playback.Spec.Cost and Price
// say, and a job fits a worker when the jobs it already holds leave all three
// free. A helper needs only a share of its cores, but all of its memory: its
// ffmpeg holds the whole frame and filter state. A queued job that fits on one worker counts on the worker with the most
// cores free; a queued shareable job that fits only on a pair reserves its
// 0.65 share once on each of the two workers it will use. An unreserved job
// no worker could claim reserves no share; a reserved job tries cautious
// placement first (whole or pair, so rehearsals and unproven starts keep it
// off a slow worker without stranding it on a lone share), falling back to
// uncautious placement for its pair (preemptible helpers blocking it are
// cancelled at promotion) or a lone host share where a blocker it counts
// leaves no pair.
const (
	// copyBound is how many copies one worker holds, whatever they cost: a copy
	// takes almost no cores but still reads, remuxes and writes a stream.
	copyBound = 32
	// audioBound is how many independent audio-only jobs one worker holds at
	// once, bounding concurrent paced source-store reads alongside video work.
	audioBound = 8
	// coresSlack makes 5 x 0.8 fit in 4.0, which floats do not add up to.
	coresSlack = 1e-9
	// shareFraction is how much of a job's cost a worker must have free to take
	// part of a shared play. Capacity is what a worker keeps at 1.2x real time,
	// so 0.65 of the cost is 0.78x real time alone, the slowest measured pair
	// that held 1.0x together.
	shareFraction = 0.65
)

// nodeCores is SQL for the cores of a worker row: those it declares, or its
// slots if it is a row of the release before.
const nodeCores = `(CASE WHEN cores > 0 THEN cores ELSE slots END)::float8`

// capNode is the worker row as admission sees it. readCapacity scans these
// fields by position, in declaration order: changing either must change both.
type capNode struct {
	ID    string
	Cores float64
	// Start is the capacity the worker began from, before it learned what it
	// holds: an operator tells a small machine from one learned slow by both.
	Start float64
	// NoHelpers: the worker's own jobs ask for no helpers, so it cannot host a
	// shared play (it may still run helpers for another worker's job).
	NoHelpers bool
	// Memory and Scratch are the worker's budgets in bytes. Zero, what a release
	// before them writes, holds nothing.
	Memory, Scratch int64
	// GPU is the set of decode profiles the worker found at start. Empty for a
	// CPU-only worker or a row written before profiles were published.
	GPU []string
	// Classes are the per-class figures learned for the kinds of job a worker
	// runs. Empty for a row written before class ratings existed; then Cores
	// counts for every class.
	Classes map[string]float64
}

// capacity is what the worker holds for a job of class: its learned figure for
// that class, its start when the row has class figures but this class was never
// published, or Cores for a row from before class ratings. A classed job is
// never admitted above the worker's overall learned figure, so a mixed-class
// sample that lowered only the overall figure still protects every class.
func (n capNode) capacity(class string) float64 {
	if class == "" {
		return n.Cores
	}
	figure := n.Cores
	if value, ok := n.Classes[class]; ok {
		figure = value
	} else if len(n.Classes) > 0 && n.Start > 0 {
		figure = n.Start
	}
	if n.Cores > 0 {
		figure = min(figure, n.Cores)
	}
	return figure
}

// canDecode says whether this worker found the profile a job needs.
func (n capNode) canDecode(profile playback.DecodeProfile) bool {
	return profile != "" && slices.Contains(n.GPU, string(profile))
}

// GPUCapabilities returns the verified hardware encode, VPP, and rate-control
// capabilities advertised in class_cores. Old workers that publish no gpu_*
// keys return the zero value (decode-only / CPU encode).
func (n capNode) GPUCapabilities() GPUCapabilities {
	return gpuCapabilitiesFromClasses(n.Classes)
}

// gpuEncodeBudget returns this worker's calibrated GPU session unit budget
// from class_cores, clamped to maxGPUEncodeBudget before int conversion, or
// the conservative gpuEncodeBudgetDefault when a mixed-version worker or
// failed rehearsal omits gpu_enc_budget.
func (n capNode) gpuEncodeBudget() int {
	b := n.Classes[gpuEncBudgetKey]
	if !(b >= 1) || math.IsInf(b, 0) {
		return gpuEncodeBudgetDefault
	}
	if b >= maxGPUEncodeBudget {
		return maxGPUEncodeBudget
	}
	return int(math.Floor(b))
}

// canHWEncode reports whether this worker advertises verified hardware encode
// capability for encodeFamily and rate-control requirements. When capped is
// true, the worker must advertise verified bitrate-controlled rate control
// (VBR or CBR); a CQP-only worker is always rejected so a viewer's bitrate cap
// is never silently relaxed.
func (n capNode) canHWEncode(encodeFamily string, capped bool) bool {
	if encodeFamily == "" {
		return true
	}
	caps := n.GPUCapabilities()
	if caps.EncodeFamily != encodeFamily {
		return false
	}
	if capped {
		return caps.SupportsBitrateControl()
	}
	return caps.SupportsBitrateControl() || caps.HasRateControl(RateControlCQP)
}

func encodeEntrypointName(ep EncodeEntrypoint) string {
	switch ep {
	case EntrypointEncSlice:
		return playback.EncodeEntrypointFull
	case EntrypointEncSliceLP:
		return playback.EncodeEntrypointLP
	default:
		return ""
	}
}

// gpuCapsSatisfySpec reports whether caps satisfies every hardware encode,
// entrypoint, rate-control, and VPP requirement of spec.
func gpuCapsSatisfySpec(caps GPUCapabilities, spec playback.Spec) bool {
	if spec.Encoder == "" {
		return true
	}
	if caps.EncodeFamily != spec.Encoder {
		return false
	}
	wantEP := spec.EncodeEntrypoint
	if wantEP == "" {
		wantEP = playback.EncodeEntrypointFull
	}
	if encodeEntrypointName(caps.Entrypoint) != wantEP {
		return false
	}
	wantRC := spec.EncodeRC
	if wantRC == "" {
		// Fail closed: empty EncodeRC requires verified VBR bitrate control.
		wantRC = playback.EncodeRCVBR
	}
	switch wantRC {
	case playback.EncodeRCQVBR:
		if !caps.HasRateControl(RateControlQVBR) {
			return false
		}
	case playback.EncodeRCVBR:
		if !caps.HasRateControl(RateControlVBR) {
			return false
		}
	case playback.EncodeRCCBR:
		if !caps.HasRateControl(RateControlCBR) {
			return false
		}
	case playback.EncodeRCCQP:
		if !caps.HasRateControl(RateControlCQP) {
			return false
		}
	default:
		return false
	}
	if spec.GPUVPPScale && !caps.VPPScale {
		return false
	}
	if spec.GPUToneMap && !caps.VPPToneMap {
		return false
	}
	return true
}

// eligibleEncodeModes returns the "encoder:entrypoint:rc" keys that caps
// satisfies for SQL priority gating in claim.
func eligibleEncodeModes(caps GPUCapabilities) []string {
	ep := encodeEntrypointName(caps.Entrypoint)
	if caps.EncodeFamily == "" || ep == "" {
		return []string{}
	}
	out := make([]string, 0, len(caps.RateControl))
	for _, rc := range caps.RateControl {
		out = append(out, caps.EncodeFamily+":"+ep+":"+string(rc))
	}
	return out
}

// satisfiesGPU reports whether this worker meets job's verified hardware
// encode, entrypoint, rate-control, and VPP requirements. CPU and copy jobs
// leave these fields empty and always return true.
func (n capNode) satisfiesGPU(job capJob) bool {
	if job.HWEncode == "" {
		if job.RequireVPPScale || job.RequireVPPToneMap {
			caps := n.GPUCapabilities()
			if job.RequireVPPScale && !caps.VPPScale {
				return false
			}
			if job.RequireVPPToneMap && !caps.VPPToneMap {
				return false
			}
		}
		return true
	}
	caps := n.GPUCapabilities()
	// When neither entrypoint nor rate-control mode is pinned on an uncapped
	// synthetic capJob, keep the family + rate-control gate from capability
	// placement; real Specs always populate EncodeEntrypoint via applySpec and
	// enforce strict exact entrypoint and rate-control matching below.
	if job.EncodeEntrypoint == "" && job.EncodeRC == "" && !job.BitrateCapped {
		if !n.canHWEncode(job.HWEncode, false) {
			return false
		}
		if job.RequireVPPScale && !caps.VPPScale {
			return false
		}
		if job.RequireVPPToneMap && !caps.VPPToneMap {
			return false
		}
		return true
	}
	if job.BitrateCapped && !caps.SupportsBitrateControl() {
		return false
	}
	return gpuCapsSatisfySpec(caps, playback.Spec{
		Encoder:          job.HWEncode,
		EncodeEntrypoint: job.EncodeEntrypoint,
		EncodeRC:         job.EncodeRC,
		GPUVPPScale:      job.RequireVPPScale,
		GPUToneMap:       job.RequireVPPToneMap,
	})
}

// GPUEncodeRequest describes a live H.264 encode candidate so GPU selection
// can weigh source decode profile, codec, resolution, frame rate, and live
// worker load.
type GPUEncodeRequest struct {
	Version     int
	ToneMap     bool
	Capped      bool
	Decode      playback.DecodeProfile
	SourceCodec string
	Height      int
	FrameRate   float64
	// Idle ranks as if no worker ran anything, reading no jobs.
	Idle bool
}

// GPUEncodeChoice describes a verified live H.264 hardware encode pipeline
// advertised by live workers of an output version. Zero value means use CPU
// libx264.
type GPUEncodeChoice struct {
	Encoder    string
	Entrypoint string
	RCMode     string
	VPPScale   bool
	VPPToneMap bool
	Capped     bool
}

type gpuChoiceKey struct {
	encoder    string
	entrypoint string
	rcMode     string
	vppScale   bool
	vppToneMap bool
}

// selectGPUEncodeFromNodes picks the best verified live H.264 GPU encode
// pipeline supported by at least one worker in nodes (no live load context).
func selectGPUEncodeFromNodes(nodes []capNode, toneMap, capped bool) GPUEncodeChoice {
	choices := selectGPUEncodeCandidatesFromState(nodes, nil, GPUEncodeRequest{
		ToneMap: toneMap,
		Capped:  capped,
	})
	if len(choices) == 0 {
		return GPUEncodeChoice{}
	}
	return choices[0]
}

// selectGPUEncodeCandidatesFromState returns ranked distinct verified live
// H.264 GPU encode pipelines supported by nodes given current load in jobs.
//
// When req.ToneMap is true, nodes without both tonemap_vaapi and scale_vaapi
// are skipped so hybrid software tone-map + h264_vaapi never beats pure CPU
// libx264 (which measured faster: 1.09x vs 0.91x).
//
// Ranking prioritizes:
//  1. Workers with free GPU session budget and CPU headroom right now (so an
//     idle LP or less-busy worker outranks a saturated full worker).
//  2. Workers that can hardware-decode req.Decode (avoiding heavy hybrid
//     CPU-decode + hwupload when a full-GPU worker is available).
//  3. Pipeline quality (VPP > non-VPP, QVBR > VBR > CBR > CQP, full > lp).
//  4. Free GPU session units and CPU cores as load-balancing tie-breakers.
func selectGPUEncodeCandidatesFromState(nodes []capNode, jobs []capJob, req GPUEncodeRequest) []GPUEncodeChoice {
	l := newLedger(nodes, jobs, viewerJobs)
	l.placeQueued(jobs, viewerJobs)
	l.cautious = true
	l.rehearseRestart = true

	type ranked struct {
		choice GPUEncodeChoice
		score  int
		tie    float64
	}
	bestByKey := map[gpuChoiceKey]ranked{}
	height := req.Height
	if height <= 0 {
		height = 1080
	}
	sourceCodec := req.SourceCodec
	if sourceCodec == "" {
		sourceCodec = "hevc"
	}
	toneMap := ""
	if req.ToneMap {
		toneMap = playback.PQ
	}
	for _, n := range nodes {
		caps := n.GPUCapabilities()
		if caps.EncodeFamily != playback.EncoderH264VAAPI {
			continue
		}
		ep := encodeEntrypointName(caps.Entrypoint)
		if ep == "" {
			continue
		}
		var rc string
		rcScore := 0
		switch {
		case caps.HasRateControl(RateControlQVBR):
			rc = playback.EncodeRCQVBR
			rcScore = 8
		case caps.HasRateControl(RateControlVBR):
			rc = playback.EncodeRCVBR
			rcScore = 6
		case caps.HasRateControl(RateControlCBR):
			rc = playback.EncodeRCCBR
			rcScore = 4
		case !req.Capped && caps.HasRateControl(RateControlCQP):
			rc = playback.EncodeRCCQP
			rcScore = 2
		default:
			continue
		}
		vppScale := caps.VPPScale
		vppToneMap := false
		pipeScore := 0
		if req.ToneMap {
			if !caps.VPPToneMap || !caps.VPPScale {
				// Never choose software tone-map + h264_vaapi over CPU libx264.
				continue
			}
			vppToneMap = true
			vppScale = true
			pipeScore = 30
		} else if vppScale {
			pipeScore = 20
		} else {
			pipeScore = 10
		}
		epScore := 0
		if ep == playback.EncodeEntrypointFull {
			epScore = 1
		}
		canHWDecode := req.Decode != "" && n.canDecode(req.Decode)
		decodeScore := 0
		if canHWDecode {
			decodeScore = 100
		}
		probeSpec := playback.Spec{
			SourceCodec:      sourceCodec,
			SourceHeight:     height,
			SourceFrameRate:  req.FrameRate,
			Width:            min(1920, max(height, 1080)),
			Height:           min(1080, height),
			ToneMap:          toneMap,
			GPUDecode:        req.Decode,
			Encoder:          playback.EncoderH264VAAPI,
			EncodeEntrypoint: ep,
			EncodeRC:         rc,
			GPUVPPScale:      vppScale,
			GPUToneMap:       vppToneMap,
		}
		probeJob, _ := capOf(probeSpec)
		probeJob.Memory, probeJob.Scratch = 0, 0
		fit := l.checkRoom(n.ID, l.roomOf(n.ID), probeJob)
		roomScore := 0
		if !fit.tooSlow && fit.gpuCaps && fit.gpuEnc && fit.cores {
			roomScore = 1000
		}
		freeGPU := n.gpuEncodeBudget() - (l.gpuEnc[n.ID] + l.gpuDec[n.ID])
		freeCores := max(0, l.freeFor(n.ID, probeJob))
		score := roomScore + decodeScore + pipeScore + rcScore + epScore
		tie := float64(freeGPU)*100 + freeCores
		key := gpuChoiceKey{
			encoder:    playback.EncoderH264VAAPI,
			entrypoint: ep,
			rcMode:     rc,
			vppScale:   vppScale,
			vppToneMap: vppToneMap,
		}
		cand := ranked{
			choice: GPUEncodeChoice{
				Encoder:    playback.EncoderH264VAAPI,
				Entrypoint: ep,
				RCMode:     rc,
				VPPScale:   vppScale,
				VPPToneMap: vppToneMap,
				Capped:     req.Capped,
			},
			score: score,
			tie:   tie,
		}
		if prev, exists := bestByKey[key]; !exists || cand.score > prev.score || (cand.score == prev.score && cand.tie > prev.tie) {
			bestByKey[key] = cand
		}
	}
	rankedOut := make([]ranked, 0, len(bestByKey))
	for _, r := range bestByKey {
		rankedOut = append(rankedOut, r)
	}
	slices.SortFunc(rankedOut, func(a, b ranked) int {
		return cmp.Or(
			cmp.Compare(b.score, a.score),
			cmp.Compare(b.tie, a.tie),
			cmp.Compare(b.choice.Entrypoint, a.choice.Entrypoint),
			cmp.Compare(b.choice.RCMode, a.choice.RCMode),
		)
	})
	out := make([]GPUEncodeChoice, len(rankedOut))
	for i, r := range rankedOut {
		out[i] = r.choice
	}
	return out
}

// qualified selects the workers a choice made without locking counts.
func qualified(version int) capQuery {
	return capQuery{Filter: "NOT locked OR " + lockHeld("id"), OutputVersion: version}
}

// LookIdle judges a new job of spec as if no worker ran anything: what the
// server can do, never how busy it is.
func (j *Jobs) LookIdle(ctx context.Context, spec playback.Spec) (Admission, error) {
	job, admission := priceCapJob(spec, 0)
	if admission.Reason != "" {
		return admission, nil
	}
	nodes, err := readNodes(ctx, j.Pool, qualified(playback.OutputVersion))
	if err != nil {
		return Admission{}, err
	}
	return judge(nodes, nil, job), nil
}

// SelectGPUEncodeCandidates inspects live workers and load for req.Version and
// returns ranked distinct verified live H.264 GPU encode pipelines so reserve
// can try a less-busy or LP GPU worker before falling back to CPU libx264.
func (j *Jobs) SelectGPUEncodeCandidates(ctx context.Context, req GPUEncodeRequest) ([]GPUEncodeChoice, error) {
	if j == nil || j.Pool == nil {
		return nil, nil
	}
	query := qualified(req.Version)
	if req.Idle {
		nodes, err := readNodes(ctx, j.Pool, query)
		if err != nil {
			return nil, err
		}
		return selectGPUEncodeCandidatesFromState(nodes, nil, req), nil
	}
	query.Queue, query.Reserve = orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	nodes, jobs, err := readCapacity(ctx, j.Pool, query)
	if err != nil {
		return nil, err
	}
	return selectGPUEncodeCandidatesFromState(nodes, jobs, req), nil
}

// SelectGPUEncode inspects live workers of version and returns the best
// verified live H.264 GPU encode pipeline for a stream, or the zero value to
// use CPU libx264.
func (j *Jobs) SelectGPUEncode(ctx context.Context, version int, toneMap, capped bool) (GPUEncodeChoice, error) {
	choices, err := j.SelectGPUEncodeCandidates(ctx, GPUEncodeRequest{
		Version: version,
		ToneMap: toneMap,
		Capped:  capped,
	})
	if err != nil || len(choices) == 0 {
		return GPUEncodeChoice{}, err
	}
	return choices[0], nil
}

// admits is the figure a job of class is held against. A figure that moved off the worker's start is known only to
// deadBand, so a shortfall inside it refuses nothing, and it never counts past the start it fell from. A figure at its
// start is what the worker was given.
func (n capNode) admits(class string) float64 {
	figure := n.capacity(class)
	switch {
	case n.Start <= 0 || figure == n.Start:
		return figure
	case figure < n.Start:
		return min(figure*(1+deadBand), n.Start)
	}
	return figure * (1 + deadBand)
}

// Beside its classes a worker's class_cores carries figures written only while they restrict admission
// (capacity_sampler.go): rehearsalKey, how many times real time its start-up rehearsal says it makes a 4K HDR tone map,
// rehearsalUnconfirmedKey while that reading has not yet been confirmed by an undisturbed post-startup rehearsal, and
// unconfirmedKey, the cores its start is held to until its jobs' CPU supports more.
const (
	rehearsalKey            = "rehearsal"
	rehearsalUnconfirmedKey = "rehearsal_unconfirmed"
	unconfirmedKey          = "unconfirmed"
	// rehearsedClass is the one kind of job the rehearsal stands for.
	rehearsedClass = "live-tonemap-4k"
)

// rehearsedSpec is that job, a 4K HDR film tone mapped to 1080p, and rehearsedCost its price, by which a worker that
// decodes a job on its GPU is quicker at it than it rehearsed.
var (
	rehearsedSpec = playback.Spec{SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080, ToneMap: playback.PQ}
	rehearsedCost = rehearsedSpec.Cost()
)

// rehearsal is how many times real time the worker's rehearsal says it makes job by itself. ok is false for a job it
// says nothing of: another kind, a prepared rendition, or a switch on the worker that admitted it.
func (n capNode) rehearsal(job capJob) (speed float64, ok bool) {
	return n.rehearsalAt(job, false)
}

// rehearsalAt is rehearsal, pricing a GPU-decoded job at its restart price when
// restart is true. Play admission, looks, expired-reservation re-admission,
// sharedSpec, preemption, and viewer-job claiming use restart=true because any
// play can seek; helper placement, helper claiming, and early starts keep the
// from-start price so admission is never looser than placement and doubts never
// strand or delay admitted work.
func (n capNode) rehearsalAt(job capJob, restart bool) (speed float64, ok bool) {
	speed, ok = n.Classes[rehearsalKey]
	if _, admitted := job.Admitted.worker(n); !ok || admitted || job.Prepare {
		return 0, false
	}
	// A CPU zscale/x264 tone-map rehearsal says nothing about a job that runs
	// decode, tone-mapping, and encoding on the GPU. When CPU decode or
	// software tone-mapping runs, keep the CPU rehearsal guard active.
	if job.HWEncode != "" && job.RequireVPPToneMap && n.canDecode(job.Decode) {
		return 0, false
	}
	if job.Class != rehearsedClass && !job.ToneMap4K {
		return 0, false
	}
	price := job.Cost
	if n.canDecode(job.Decode) {
		price = job.GPUCost
		if restart && job.RestartGPUCost > 0 {
			price = job.RestartGPUCost
		}
	}
	// A row's figure or a price that is no positive number, NaN included, says nothing.
	if !(speed > 0 && price > 0) {
		return 0, false
	}
	return speed * rehearsedCost / price, true
}

// unconfirmedRehearsal reports whether n's restricting rehearsal reading has
// not yet been confirmed by a settled post-startup re-rehearsal.
func (n capNode) unconfirmedRehearsal() bool {
	return n.Classes[rehearsalUnconfirmedKey] > 0
}

// tooSlow says the worker's rehearsal shows it would not keep job at real time, or its share of it at shareFraction.
func (n capNode) tooSlow(job capJob) bool {
	return n.tooSlowAt(job, false)
}

func (n capNode) tooSlowAt(job capJob, restart bool) bool {
	speed, ok := n.rehearsalAt(job, restart)
	if job.Share || job.Helper {
		return ok && speed < shareFraction
	}
	return ok && speed < 1
}

// AdmittedWorker is one worker's capacity basis when a conversion was admitted:
// its ID, its starting cores, the figure the job was held against (admits), and
// the GPU decode profiles it advertised then.
type AdmittedWorker struct {
	ID         string   `json:"id"`
	StartCores float64  `json:"startCores,omitempty"`
	Capacity   float64  `json:"capacity"`
	GPU        []string `json:"gpu,omitempty"`
}

// unchanged reports whether node n is the same worker with at least the
// starting cores it had when aw was recorded. A worker that restarted with
// lower configured capacity is not unchanged.
func (aw AdmittedWorker) unchanged(n capNode) bool {
	if n.ID != aw.ID {
		return false
	}
	if aw.StartCores > 0 && n.Start < aw.StartCores-coresSlack {
		return false
	}
	return true
}

// AdmittedBasis is the worker and pricing snapshot under which a conversion was
// admitted. A replacement of a live playback on the same viewer's device uses
// it on unchanged workers so learned-capacity drops, mid-film GPU restart
// pricing, or a disabled GPU profile do not refuse or strand the switch.
type AdmittedBasis struct {
	Workers []AdmittedWorker       `json:"workers,omitempty"`
	Decode  playback.DecodeProfile `json:"decode,omitempty"`
	Start   int                    `json:"start,omitempty"`
}

// worker returns the recorded baseline for node n when n is unchanged.
func (b *AdmittedBasis) worker(n capNode) (AdmittedWorker, bool) {
	if b == nil {
		return AdmittedWorker{}, false
	}
	for _, aw := range b.Workers {
		if aw.unchanged(n) {
			return aw, true
		}
	}
	return AdmittedWorker{}, false
}

// captureAdmittedBasis records the current workers' capacity basis for job.
func captureAdmittedBasis(nodes []capNode, job capJob) *AdmittedBasis {
	if len(nodes) == 0 {
		return nil
	}
	workers := make([]AdmittedWorker, 0, len(nodes))
	for _, n := range nodes {
		workers = append(workers, AdmittedWorker{
			ID:         n.ID,
			StartCores: n.Start,
			Capacity:   n.admits(job.Class),
			GPU:        slices.Clone(n.GPU),
		})
	}
	return &AdmittedBasis{Workers: workers, Decode: job.Decode, Start: job.Start}
}

// effectiveAdmittedBasis combines the live nodes with job.Admitted so a
// replacement playback carries forward the unchanged-worker baseline (and drops
// workers that are no longer present) for claiming, helpers, and later switches.
func effectiveAdmittedBasis(nodes []capNode, job capJob) *AdmittedBasis {
	if job.Admitted == nil {
		return captureAdmittedBasis(nodes, job)
	}
	if len(nodes) == 0 {
		return nil
	}
	workers := make([]AdmittedWorker, 0, len(nodes))
	for _, n := range nodes {
		if aw, ok := job.Admitted.worker(n); ok {
			startCores := aw.StartCores
			if startCores <= 0 {
				startCores = n.Start
			}
			gpu := slices.Clone(n.GPU)
			for _, profile := range aw.GPU {
				if !slices.Contains(gpu, profile) {
					gpu = append(gpu, profile)
				}
			}
			slices.Sort(gpu)
			workers = append(workers, AdmittedWorker{
				ID:         n.ID,
				StartCores: startCores,
				Capacity:   max(n.admits(job.Class), aw.Capacity),
				GPU:        gpu,
			})
			continue
		}
		workers = append(workers, AdmittedWorker{
			ID:         n.ID,
			StartCores: n.Start,
			Capacity:   n.admits(job.Class),
			GPU:        slices.Clone(n.GPU),
		})
	}
	start := job.Start
	if job.Admitted.Decode != "" && job.Admitted.Decode == job.Decode && job.Admitted.Start == 0 {
		start = 0
	}
	return &AdmittedBasis{Workers: workers, Decode: job.Decode, Start: start}
}

func marshalAdmittedBasis(b *AdmittedBasis) (*string, error) {
	if b == nil {
		return nil, nil
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	return &text, nil
}

func unmarshalAdmittedBasis(raw []byte) *AdmittedBasis {
	if len(raw) == 0 {
		return nil
	}
	var b AdmittedBasis
	if err := json.Unmarshal(raw, &b); err != nil {
		slog.Warn("decoding stored admitted capacity baseline failed; ignoring baseline", "error", err)
		return nil
	}
	if len(b.Workers) == 0 {
		return nil
	}
	return &b
}

// capJob is a job that holds or waits for cores.
type capJob struct {
	ID     int64
	Worker string // "" while it is queued.
	Cost   float64
	Copy   bool
	Audio  bool
	Helper bool
	Own    bool // The asking viewer's.
	Spec   string
	Start  int
	// Next is the segment the job makes next.
	Next int
	// Whole: the job is not cut into chunks (an HEVC or AV1 fallback), so no
	// helper can take a part of it.
	Whole bool
	// Share: the job fits where shareFraction of its cost is free: a helper of
	// a shared play, or the viewer's job of one.
	Share bool
	// Watched: a viewer other than the asker is watching the job's spec.
	Watched bool
	// Watchers lists every live, non-stopped play_session_id watching the
	// job's spec so claim-time replacement waivers can tell whether only the
	// replaced or replacing playback watches it.
	Watchers []string
	// Memory and Scratch are what the job holds in bytes (Spec.Price).
	Memory, Scratch int64
	// Decode is the source profile the worker may decode on the GPU. GPUCost
	// is its price from the film's start, RestartGPUCost at a later segment:
	// costFor picks one by Start once the worker is known.
	Decode         playback.DecodeProfile
	GPUCost        float64
	RestartGPUCost float64
	// HWEncode names a required hardware encode family (for example
	// "h264_vaapi"); empty leaves the job on the CPU/copy path. When
	// BitrateCapped is true, CQP-only workers are ineligible so a viewer's
	// bitrate cap is never silently relaxed.
	HWEncode          string
	EncodeEntrypoint  string
	EncodeRC          string
	BitrateCapped     bool
	RequireVPPScale   bool
	RequireVPPToneMap bool
	GPUEncUnits       int
	GPUDecodeUnits    int
	ToneMap4K         bool
	// Kept: a helper a live viewer's next fall-behind window depends on, which no
	// new viewer takes the room of.
	Kept bool
	// Ahead: for a helper, the film its viewers have made ahead, in segments (aheadOf); zero, the
	// neediest, where the job was not ranked.
	Ahead int
	// Reserved: placed by admission at Play and waiting for the playback's first
	// media request to promote it; workers do not claim it yet, and must not
	// spend the room it holds.
	Reserved bool
	// Prepare: a helper that makes a prepared rendition, which no viewer waits on. It never needs more than a whole
	// worker, so a worker too small to keep it at real time still makes it, slower, when it has nothing else to do.
	Prepare bool
	// BesidePicture: the sound of a playback whose picture job is what the cores are judged on. It needs no cores
	// free, only its memory, its scratch and a place under audioBound; its cores are recorded as any job's.
	BesidePicture bool
	// noCores: placed, it holds its memory and scratch and no cores, as a reserved picture does against its own sound.
	noCores bool
	// Class is the kind of re-encode (playback.Spec.CapacityClass) whose rating
	// the worker's capacity for it is read from.
	Class string
	// Shared: the helper is charged only its share of its cost, kept on the row
	// so every read counts a slow job's helper as a shared play's partner.
	Shared bool
	// Kind is the rendition kind recorded in transcode_jobs.kind.
	Kind string
	// Owner is the job row's play session, Replaces the session it replaced,
	// and ViewerKey identifies its user and device when a viewer row exists.
	Owner     string
	Replaces  string
	ViewerKey string
	// OutputVersion is the output version stored on the transcode_jobs row.
	OutputVersion int
	// HashMismatch is true when spec decoded cleanly into playback.Spec but its
	// recomputed Spec.Hash() differs from the stored spec_hash, so this worker
	// must leave the row untouched for a build that understands it.
	HashMismatch bool
	// Admitted is the unchanged-worker capacity baseline carried by a job
	// admitted as a replacement of a live playback on the same viewer's device.
	// Nil for normal jobs.
	Admitted *AdmittedBasis
	// SlowWorkers lists workers cooled down for a single-worker GPU spec after
	// falling behind real time (slow_cause = 'machine' within gpuSlowCooldown).
	SlowWorkers []string
}

// cooledDown reports whether workerID is in job's active single-GPU cooldown.
func (j capJob) cooledDown(workerID string) bool {
	return j.HWEncode != "" && len(j.SlowWorkers) > 0 && slices.Contains(j.SlowWorkers, workerID)
}

// costFor is what the job costs on this worker. A job whose profile this worker
// found is decoded on the GPU and costs the price measured for its position:
// the from-start price from segment 0, the restart price at a later segment.
// Everywhere else it keeps its CPU price. A worker that found no profile, or
// whose GPU failed that profile, cannot take the cheaper price.
func (j capJob) costFor(n capNode) float64 {
	if !n.canDecode(j.Decode) {
		return j.Cost
	}
	if j.Start != 0 {
		return j.RestartGPUCost
	}
	return j.GPUCost
}

// admittedCostFor is what the job needs on worker n when judging whether it
// fits: normally costFor(n), or the cheaper GPU price under which the replaced
// playback was admitted when n is an unchanged worker that had the profile then.
func (j capJob) admittedCostFor(n capNode) float64 {
	real := j.costFor(n)
	aw, ok := j.Admitted.worker(n)
	if !ok || j.Decode == "" || j.Admitted.Decode != j.Decode {
		return real
	}
	if !slices.Contains(aw.GPU, string(j.Decode)) {
		return real
	}
	admitted := j.RestartGPUCost
	if j.Admitted.Start == 0 {
		admitted = j.GPUCost
	}
	return min(real, admitted)
}

// shareable says a play of the job may be held by two workers together: it is a
// re-encode cut into chunks. Copies and copy fallbacks are never shared.
func (j capJob) shareable() bool { return !j.Copy && !j.Whole }

// capQuery says what readCapacity counts.
type capQuery struct {
	// Filter is SQL over transcode_nodes that a worker must pass to count.
	Filter string
	// Queue is how long an unreserved queued job counts for. Reserve is how
	// long a reserved job counts for; zero means reserveTimeout.
	Queue, Reserve time.Duration
	// Self is a worker that counts whenever it is registered, however long ago
	// it was seen: the one that asks.
	Self string
	// OutputVersion is the version whose workers and jobs are counted; zero
	// means this build's playback.OutputVersion.
	OutputVersion int
	// UserID and DeviceID name the viewer whose own jobs are marked, and
	// Session the play session whose viewing of a spec is not another viewer's.
	UserID, DeviceID, Session string
	// ReplaceSession and ReplaceSpec name a live playback on the same viewer's
	// device that this Play replaces: its own jobs (when watched by no other
	// viewer) count as Own, and its helpers (when watched by no other viewer)
	// are not Kept.
	ReplaceSession, ReplaceSpec string
}

// readNodes reads the workers of the output version that were seen lately and
// pass the filter.
func readNodes(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, c capQuery) ([]capNode, error) {
	version := c.OutputVersion
	if version == 0 {
		version = playback.OutputVersion
	}
	rows, err := q.Query(ctx, `SELECT id, `+nodeCores+`, start_cores::float8, no_helpers, memory_budget, scratch_budget, gpu_decode_profiles, class_cores FROM transcode_nodes WHERE output_version = $1
		AND (seen_at > now() - make_interval(secs => $2) OR id = $3) AND (slots > 0 OR cores > 0) AND (NOT draining OR id = $3) AND (`+c.Filter+`) ORDER BY id`,
		version, liveTiming("counted").Seconds(), c.Self)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[capNode])
}

// readCapacity reads the workers of the output version that were seen lately
// and pass the filter, and the jobs of the version that are queued and not
// expired, or running on one of them.
func readCapacity(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, c capQuery) ([]capNode, []capJob, error) {
	version := c.OutputVersion
	if version == 0 {
		version = playback.OutputVersion
	}
	nodes, err := readNodes(ctx, q, c)
	if err != nil {
		return nil, nil, err
	}
	reserve := orDefault(c.Reserve, reserveTimeout)
	rows, err := q.Query(ctx, `SELECT id, COALESCE(worker, ''), helper, start_segment, next_segment, transcode_jobs.spec_hash,
			(owner IN (SELECT play_session_id FROM transcode_viewers WHERE user_id::text = $3 AND device_id = $4)
				OR ($8 <> '' AND (owner = $8 OR ($9 <> '' AND transcode_jobs.spec_hash = $9)
						OR EXISTS (SELECT 1 FROM transcode_viewers v WHERE v.spec_hash = transcode_jobs.spec_hash AND NOT v.stopped
							AND v.last_seen_at > now() - make_interval(secs => $5) AND v.play_session_id = $8))
					AND NOT EXISTS (SELECT 1 FROM transcode_viewers w WHERE w.spec_hash = transcode_jobs.spec_hash AND NOT w.stopped
						AND w.last_seen_at > now() - make_interval(secs => $5) AND w.play_session_id <> $8))),
			COALESCE((spec->>'Copy')::boolean, false), cost::float8, spec,
			COALESCE(spec->>'Recode', '') <> '',
			EXISTS (SELECT 1 FROM transcode_viewers w WHERE w.spec_hash = transcode_jobs.spec_hash AND NOT w.stopped
				AND w.last_seen_at > now() - make_interval(secs => $5) AND NOT (w.user_id::text = $3 AND w.device_id = $4) AND w.play_session_id <> $6 AND ($8 = '' OR w.play_session_id <> $8)),
			memory, scratch, COALESCE(spec->>'GPUDecode', ''), (state = 'queued' AND reserved), prepare, shared, admitted, kind,
			owner, COALESCE(replaces, ''),
			COALESCE((SELECT v.user_id::text || ':' || v.device_id FROM transcode_viewers v WHERE v.play_session_id = transcode_jobs.owner ORDER BY v.last_seen_at DESC LIMIT 1), ''),
			COALESCE((SELECT array_agg(DISTINCT w.play_session_id) FROM transcode_viewers w WHERE w.spec_hash = transcode_jobs.spec_hash AND NOT w.stopped
				AND w.last_seen_at > now() - make_interval(secs => $5)), '{}'),
			output_version,
			COALESCE(CASE WHEN state = 'queued' AND COALESCE(spec->>'Encoder', '') <> ''
				AND sg.slow_cause = 'machine' AND sg.slow_at IS NOT NULL
				AND sg.slow_at > now() - $11::bigint * interval '1 millisecond'
				THEN sg.slow_workers END, '{}')
		FROM transcode_jobs
		LEFT JOIN spec_generations sg ON sg.spec_hash = transcode_jobs.spec_hash
		WHERE output_version = $1
			AND kind = ANY($10)
			AND `+liveJobSQL("", "$2", "$7")+`
		ORDER BY id`, version, c.Queue.Seconds(), c.UserID, c.DeviceID, defaultIdle.Seconds(), c.Session, reserve.Seconds(), c.ReplaceSession, c.ReplaceSpec, knownJobKinds, defaultGPUCooldown.Milliseconds())
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var jobs []capJob
	for rows.Next() {
		var job capJob
		var cost *float64
		var spec, admitted []byte
		var gpuProfile string
		if err := rows.Scan(&job.ID, &job.Worker, &job.Helper, &job.Start, &job.Next, &job.Spec, &job.Own, &job.Copy, &cost, &spec, &job.Whole, &job.Watched, &job.Memory, &job.Scratch, &gpuProfile, &job.Reserved, &job.Prepare, &job.Shared, &admitted, &job.Kind, &job.Owner, &job.Replaces, &job.ViewerKey, &job.Watchers, &job.OutputVersion, &job.SlowWorkers); err != nil {
			return nil, nil, err
		}
		if job.Cost, err = costOf(cost, spec); err != nil {
			return nil, nil, err
		}
		job.Admitted = unmarshalAdmittedBasis(admitted)
		job.Decode = playback.DecodeProfile(gpuProfile)
		// A spec that does not decode is claimed and failed by the worker that
		// takes it; it holds no GPU price or class here. A spec that decodes
		// with a different hash is left queued for a build that understands it.
		var decoded playback.Spec
		if json.Unmarshal(spec, &decoded) == nil {
			job.applySpec(decoded)
			job.HashMismatch = decoded.Hash() != job.Spec
		}
		if job.Kind == jobKindAudio {
			job.Audio = true
			job.Whole = true
		}
		// A running job of a worker that is not counted holds nothing here.
		if job.Worker != "" && !slices.ContainsFunc(nodes, func(n capNode) bool { return n.ID == job.Worker }) {
			continue
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// A helper of a play that runs on more than one worker needs only its share free. A prepare job is no share of
	// a play: it holds its whole worker (need).
	for i, j := range jobs {
		jobs[i].Share = j.Helper && !j.Prepare && (j.Shared || sharedSpec(nodes, jobs, j))
	}
	return nodes, jobs, keepHelpers(ctx, q, jobs, c.ReplaceSession)
}

// keptSegments is the fall-behind window (internal/playback's fallBehindWindow,
// 20 s) in segments: a viewer with less than it made ahead is near its end.
const keptSegments = 20 / playback.SegmentSeconds

// keepHelpers marks the running helpers no new viewer takes the room of: one
// whose next segment is within the next keptSegments from the segment a live
// viewer of its spec asked for last, and at or past the end of the film made
// from there, when that is less than keptSegments ahead. A helper behind the
// viewer or the made film (a seek's leftover) or past the window (beyond what a
// paused viewer needs on resume) is not kept. A viewer is live while it asks
// within defaultIdle, so a paused one stops keeping anything after that.
// Helpers give way only while the playback they help stays healthy. It also
// says how much film every helper's viewers have made ahead (Ahead), queued ones too.
func keepHelpers(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, jobs []capJob, excludeSession string) error {
	needs := map[string][]viewerNeed{}
	for i, j := range jobs {
		if !j.Helper {
			continue
		}
		jobs[i].Ahead = aheadUnknown // No viewer waits on a prepared rendition.
		if j.Prepare {
			continue
		}
		viewers, read := needs[j.Spec]
		if !read {
			var err error
			if viewers, err = viewerNeedsExcluding(ctx, q, j.Spec, excludeSession); err != nil {
				return err
			}
			needs[j.Spec] = viewers
		}
		jobs[i].Ahead = aheadOf(viewers)
		if j.Worker == "" {
			continue // A queued helper keeps nothing.
		}
		for _, v := range viewers {
			jobs[i].Kept = jobs[i].Kept || v.end-v.at < keptSegments && v.end <= j.Next && j.Next < v.at+keptSegments
		}
	}
	return nil
}

// applySpec fills the job's capacity class, hardware encode, and GPU decode
// fields from spec. When j.Decode is already set from the stored row, it is kept.
func (j *capJob) applySpec(spec playback.Spec) {
	j.Class = spec.CapacityClass()
	j.HWEncode = spec.Encoder
	j.EncodeEntrypoint = spec.EncodeEntrypoint
	j.EncodeRC = spec.EncodeRC
	if spec.Encoder != "" {
		// Fail closed: empty EncodeRC defaults to bitrate-capped (VBR required).
		if j.EncodeEntrypoint == "" {
			j.EncodeEntrypoint = playback.EncodeEntrypointFull
		}
		j.BitrateCapped = spec.EncodeRC != playback.EncodeRCCQP
		j.RequireVPPScale = spec.GPUVPPScale
		j.RequireVPPToneMap = spec.GPUToneMap
		j.GPUEncUnits = spec.GPUEncodeUnits()
		j.GPUDecodeUnits = 0
		j.ToneMap4K = spec.ToneMap != "" && max(spec.SourceHeight, spec.Height) > 1088
	} else {
		j.EncodeEntrypoint = ""
		j.BitrateCapped = false
		j.RequireVPPScale = false
		j.RequireVPPToneMap = false
		j.GPUEncUnits = 0
		j.GPUDecodeUnits = spec.GPUDecodeUnits()
		j.ToneMap4K = false
	}
	if j.Decode == "" {
		j.Decode = spec.GPUDecode
	}
	if j.Decode != "" {
		j.GPUCost = spec.GPUCost(j.Decode)
		j.RestartGPUCost = spec.RestartGPUCost(j.Decode)
	}
}

// applySpecJSON decodes a stored spec JSON into j's capacity class and GPU
// decode fields. A spec that does not decode holds no class or GPU price.
func (j *capJob) applySpecJSON(raw []byte) {
	var spec playback.Spec
	if json.Unmarshal(raw, &spec) != nil {
		return
	}
	j.applySpec(spec)
}

// costOf is a job's cost: the one written beside the row, or, for a row queued
// by the release before, the spec's.
func costOf(cost *float64, raw []byte) (float64, error) {
	if cost != nil {
		return *cost, nil
	}
	var spec playback.Spec
	err := json.Unmarshal(raw, &spec)
	return spec.Cost(), err
}

// ledger is what each worker has free.
type ledger struct {
	nodes  []capNode
	byID   map[string]capNode
	cores  map[string]float64
	used   map[string]float64
	free   map[string]float64
	copies map[string]int
	audio  map[string]int
	gpuEnc map[string]int
	gpuDec map[string]int
	busy   map[string]int
	// memory and scratch are what each worker has free of its budgets.
	memory, scratch map[string]int64
	// keepRunning says which running jobs this ledger counts, as newLedger
	// took them: placeQueued's claim check follows the caller's counting.
	keepRunning func(capJob) bool
	// cautious counts what rehearsals and unproven starts say against a job too (judge). Without it a job goes where the
	// figures alone say, so that a doubt never strands work already admitted.
	cautious bool
	// rehearseRestart prices GPU-decoded rehearsal checks at RestartGPUCost for
	// Play admission, sharedSpec, preemption, and viewer-job claiming because
	// any play can seek from the start and helpers run at later segments.
	rehearseRestart bool
}

// workerRoom is a worker's held usage and remaining budgets as a fit check sees them.
type workerRoom struct {
	used            float64
	busy, copies    int
	audio           int
	gpuEnc, gpuDec  int
	memory, scratch int64
}

// emptyRoom is the room of a worker holding nothing.
func (n capNode) emptyRoom() workerRoom {
	return workerRoom{memory: n.Memory, scratch: n.Scratch}
}

// fitCheck is the outcome of checking whether a job fits a worker's room.
type fitCheck struct {
	tooSlow bool
	gpuCaps bool
	gpuEnc  bool
	cores   bool
	copies  bool
	audio   bool
	memory  bool
	scratch bool
}

func (f fitCheck) ok() bool {
	return !f.tooSlow && f.gpuCaps && f.gpuEnc && f.cores && f.copies && f.audio && f.memory && f.scratch
}

// sharedPair returns the host and partner variants of a shareable job. A
// partner helper always starts at a later chunk (start >= chunk size > 0), so
// it pays the restart GPU price even when the play starts at 0.
func sharedPair(job capJob) (host, partner capJob) {
	host = job
	host.Share, host.Helper = true, false
	partner = host
	partner.Helper = true
	partner.Start = max(partner.Start, 1)
	return host, partner
}

// hasPair reports whether two distinct workers satisfy canHost and canPartner.
func hasPair(nodes []capNode, canHost, canPartner func(capNode) bool) bool {
	hosts, partners := 0, 0
	hostID, partnerID := "", ""
	for _, n := range nodes {
		if canHost(n) {
			hosts++
			hostID = n.ID
		}
		if canPartner(n) {
			partners++
			partnerID = n.ID
		}
	}
	if hosts == 0 || partners == 0 {
		return false
	}
	return hosts > 1 || partners > 1 || hostID != partnerID
}

// newLedger takes the running jobs among jobs as held. keep says which count.
func newLedger(nodes []capNode, jobs []capJob, keep func(capJob) bool) *ledger {
	l := &ledger{nodes: nodes, byID: map[string]capNode{}, cores: map[string]float64{}, used: map[string]float64{}, free: map[string]float64{}, copies: map[string]int{}, audio: map[string]int{}, gpuEnc: map[string]int{}, gpuDec: map[string]int{}, busy: map[string]int{},
		memory: map[string]int64{}, scratch: map[string]int64{}, keepRunning: keep}
	for _, n := range nodes {
		l.byID[n.ID] = n
		l.cores[n.ID], l.free[n.ID] = n.Cores, n.Cores
		l.memory[n.ID], l.scratch[n.ID] = n.Memory, n.Scratch
	}
	for _, job := range jobs {
		if job.Worker != "" && keep(job) {
			l.take(job.Worker, job)
		}
	}
	return l
}

// waiverAppliesFor reports whether job's replacement baseline may apply when
// a worker holds used cores: only when job carries a baseline for an unchanged
// worker and that worker holds no other counted work, so a replacement or its
// helper can never use the waiver to over-commit a worker running another
// viewer's job.
func (l *ledger) waiverAppliesFor(used float64, job capJob) bool {
	return !job.Prepare && job.Admitted != nil && used <= coresSlack
}

// waiverApplies is waiverAppliesFor against this ledger's held cores for worker.
func (l *ledger) waiverApplies(worker string, job capJob) bool {
	return l.waiverAppliesFor(l.used[worker], job)
}

// realNeed is the real cores a running or reserved job consumes on worker,
// charged to l.used so other viewers never over-commit the machine.
func (l *ledger) realNeed(worker string, job capJob) float64 {
	if job.Prepare {
		return l.cores[worker]
	}
	cost := job.costFor(l.byID[worker])
	if job.Share {
		return cost * shareFraction
	}
	return cost
}

// emptyNeed is the cores an empty worker must hold for job, using the admitted
// replacement price on an unchanged worker when job carries one.
func (l *ledger) emptyNeed(worker string, job capJob) float64 {
	if job.Prepare {
		return l.cores[worker]
	}
	cost := job.admittedCostFor(l.byID[worker])
	if job.Share {
		return cost * shareFraction
	}
	return cost
}

// need is the cores worker must have free right now to take job: emptyNeed
// when the replacement waiver applies on an otherwise-empty worker, else realNeed.
func (l *ledger) need(worker string, job capJob) float64 {
	if l.waiverApplies(worker, job) {
		return l.emptyNeed(worker, job)
	}
	return l.realNeed(worker, job)
}

// capacity is the worker's rating for the job's class.
func (l *ledger) capacity(worker, class string) float64 {
	return l.byID[worker].capacity(class)
}

// emptyCapacityFor is the worker capacity job is counted against when empty:
// the whole worker's cores for a prepare job, else its class rating (or its
// admitted baseline on an unchanged worker).
func (l *ledger) emptyCapacityFor(worker string, job capJob) float64 {
	if job.Prepare {
		return l.cores[worker]
	}
	n := l.byID[worker]
	cap := n.capacity(job.Class)
	if aw, ok := job.Admitted.worker(n); ok {
		cap = max(cap, aw.Capacity)
	}
	return cap
}

// capacityFor is the worker capacity job is counted against right now:
// emptyCapacityFor when the replacement waiver applies on an otherwise-empty
// worker, else the worker's real class rating.
func (l *ledger) capacityFor(worker string, job capJob) float64 {
	if l.waiverApplies(worker, job) {
		return l.emptyCapacityFor(worker, job)
	}
	if job.Prepare {
		return l.cores[worker]
	}
	return l.capacity(worker, job.Class)
}

// freeFor is the room a job sees on a worker: its capacity for the job less
// what is held, or the whole-worker room a prepare job sees.
func (l *ledger) freeFor(worker string, job capJob) float64 {
	if job.Prepare {
		return l.free[worker]
	}
	return l.capacityFor(worker, job) - l.used[worker]
}

func (l *ledger) take(worker string, job capJob) {
	n := l.byID[worker]
	hwDecode := canHWDecodeIn(n, l.roomOf(worker), job)
	need := l.realNeed(worker, job)
	if !hwDecode && n.canDecode(job.Decode) && job.GPUEncUnits == 0 {
		// VDBOX is saturated by GPU encode: charge this CPU-encoded job its
		// full CPU-decode cost and add 0 to l.gpuDec.
		need = job.Cost
		if job.Share {
			need *= shareFraction
		}
	}
	if job.noCores {
		need = 0
	}
	l.used[worker] += need
	l.free[worker] = l.cores[worker] - l.used[worker]
	l.memory[worker] -= job.Memory
	l.scratch[worker] -= job.Scratch
	l.busy[worker]++
	if job.Copy {
		l.copies[worker]++
	}
	if job.Audio {
		l.audio[worker]++
	}
	l.gpuEnc[worker] += job.GPUEncUnits
	if job.GPUEncUnits == 0 && hwDecode {
		l.gpuDec[worker] += job.GPUDecodeUnits
	}
}

func (l *ledger) roomOf(worker string) workerRoom {
	return workerRoom{
		used:    l.used[worker],
		busy:    l.busy[worker],
		copies:  l.copies[worker],
		audio:   l.audio[worker],
		gpuEnc:  l.gpuEnc[worker],
		gpuDec:  l.gpuDec[worker],
		memory:  l.memory[worker],
		scratch: l.scratch[worker],
	}
}

// gpuRoomFor reports whether worker has VDBOX headroom for job, accounting for
// both GPU-encoded jobs and VAAPI decode-only CPU jobs co-scheduled with them.
// For CPU-encoded jobs, VDBOX saturation never refuses admission; instead,
// canHWDecodeIn reports false so the job is priced and run on CPU decode.
func (l *ledger) gpuRoomFor(worker string, job capJob) bool {
	return gpuRoomFits(l.byID[worker], l.roomOf(worker), job)
}

func gpuRoomFits(n capNode, r workerRoom, job capJob) bool {
	if job.GPUEncUnits == 0 {
		return true
	}
	return r.gpuEnc+r.gpuDec+job.GPUEncUnits <= n.gpuEncodeBudget()
}

// canHWDecodeIn reports whether job can use VAAPI hardware decode on worker n
// given current room r (true when n advertises the profile and either no GPU
// encode shares the device or VDBOX has headroom for job's decode units).
func canHWDecodeIn(n capNode, r workerRoom, job capJob) bool {
	if !n.canDecode(job.Decode) {
		return false
	}
	if job.GPUEncUnits > 0 || job.GPUDecodeUnits == 0 || r.gpuEnc == 0 {
		return true
	}
	return r.gpuEnc+r.gpuDec+job.GPUDecodeUnits <= n.gpuEncodeBudget()
}

func (l *ledger) fits(worker string, job capJob) bool {
	return l.checkRoom(worker, l.roomOf(worker), job).ok()
}

// checkRoom is the single fit rule across the ledger, refusal reasons, preemption,
// and claiming.
func (l *ledger) checkRoom(worker string, r workerRoom, job capJob) fitCheck {
	return l.checkRoomWith(worker, r, job, true)
}

// besidePicture reports whether picture is a viewer's picture job and one of its viewers hears sound. The two are
// then halves of one playback, and neither holds cores against the other. Claim and preemption ask this. Admission
// sees the same pair as one Play's batch, before the sound has a row; in both, a helper is never such a picture.
func besidePicture(picture, sound capJob) bool {
	hears := func(who string) bool {
		return who != "" && (who == picture.Owner || slices.Contains(picture.Watchers, who))
	}
	return !picture.Audio && !picture.Helper && sound.Audio && (hears(sound.Owner) || slices.ContainsFunc(sound.Watchers, hears))
}

// sameViewerAudio reports whether running is an independent audio job watched
// only by the same viewer or replaced playback as queued, so a replacement
// waiver at claim ignores it just as admission's viewerJobs filter does.
// Non-replacement audio jobs (such as brief concurrent two-audio overlap during
// an in-session switch) never waive or cancel the playback's other audio track.
func sameViewerAudio(running, queued capJob) bool {
	if !running.Audio || (queued.Audio && queued.Replaces == "") {
		return false
	}
	owned := running.Owner != "" && (running.Owner == queued.Owner || (queued.Replaces != "" && running.Owner == queued.Replaces))
	sameKey := running.ViewerKey != "" && running.ViewerKey == queued.ViewerKey
	if !owned && !sameKey {
		return false
	}
	if len(running.Watchers) > 0 {
		for _, watcher := range running.Watchers {
			if watcher != queued.Owner && (queued.Replaces == "" || watcher != queued.Replaces) {
				return false
			}
		}
		return true
	}
	return !running.Watched
}

func (l *ledger) checkRoomWith(worker string, r workerRoom, job capJob, waiver bool) fitCheck {
	n := l.byID[worker]
	empty := r.used <= coresSlack
	loaded := r.busy > r.copies+r.audio
	useWaiver := waiver && l.waiverAppliesFor(r.used, job)
	hwDecode := canHWDecodeIn(n, r, job)
	need := l.realNeed(worker, job)
	if !hwDecode && n.canDecode(job.Decode) && job.GPUEncUnits == 0 {
		// VDBOX is saturated by GPU encode: price this CPU-encoded job on CPU decode.
		need = job.Cost
		if job.Share {
			need *= shareFraction
		}
	}
	if useWaiver {
		need = l.emptyNeed(worker, job)
	} else if l.rehearseRestart && !job.Helper && !job.Prepare && hwDecode && job.RestartGPUCost > 0 {
		// Enforce start=0 vs restart GPU-decode symmetry so Play never admits
		// a job that becomes unclaimable on the same worker after a seek.
		cost := max(job.costFor(n), job.RestartGPUCost)
		if job.Share {
			cost *= shareFraction
		}
		need = max(need, cost)
	}
	prepareOK := !job.Prepare || (r.busy == 0 && l.cores[worker] > 0)
	// The viewer's job of a shared play asks for the helpers, so it runs where they are asked for.
	hostOK := !job.Share || job.Helper || !n.NoHelpers
	tooSlowJob := job
	if !hwDecode && job.GPUEncUnits == 0 {
		tooSlowJob.Decode = ""
	}
	return fitCheck{
		tooSlow: l.cautious && n.tooSlowAt(tooSlowJob, l.rehearseRestart),
		gpuCaps: n.satisfiesGPU(job),
		gpuEnc:  gpuRoomFits(n, r, job),
		cores:   job.BesidePicture || prepareOK && hostOK && l.limitWith(worker, job, empty, loaded, useWaiver)-r.used >= need-coresSlack,
		copies:  !job.Copy || r.copies < copyBound,
		audio:   !job.Audio || r.audio < audioBound,
		memory:  r.memory >= job.Memory,
		scratch: r.scratch >= job.Scratch,
	}
}

// headroom is the cores left under what the worker is held to for job.
func (l *ledger) headroom(worker string, job capJob) float64 {
	return l.limit(worker, job, l.used[worker] <= coresSlack, l.busy[worker] > l.copies[worker]+l.audio[worker]) - l.used[worker]
}

// limit is how far the worker's cores may be filled for job: the figure it is held against (admits), and, in a cautious
// ledger, no further than an unproven start is held to once a job that is no copy runs beside it. empty says the worker
// runs nothing, loaded that it runs such a job.
func (l *ledger) limit(worker string, job capJob, empty, loaded bool) float64 {
	return l.limitWith(worker, job, empty, loaded, l.waiverAppliesFor(l.used[worker], job))
}

func (l *ledger) limitWith(worker string, job capJob, empty, loaded, useWaiver bool) float64 {
	switch {
	case job.Prepare:
		return l.cores[worker]
	case useWaiver:
		return l.emptyLimit(worker, job)
	}
	n := l.byID[worker]
	figure := n.admits(job.Class)
	if hold := n.Classes[unconfirmedKey]; hold > 0 && l.cautious && loaded && !job.Copy && !job.Audio {
		figure = min(figure, hold)
	}
	return figure
}

// emptyLimit is limit of a worker that runs nothing.
func (l *ledger) emptyLimit(worker string, job capJob) float64 {
	if job.Prepare {
		return l.cores[worker]
	}
	return max(l.emptyCapacityFor(worker, job), l.byID[worker].admits(job.Class))
}

// bestFit returns the worker with the most cores free that fits job, excluding
// barred and workers cooled down for a single-worker GPU spec.
func (l *ledger) bestFit(job capJob, barred map[string]bool) string {
	best := ""
	for _, n := range l.nodes {
		if !barred[n.ID] && !job.cooledDown(n.ID) && l.fits(n.ID, job) && (best == "" || l.freeFor(n.ID, job) > l.freeFor(best, job)) {
			best = n.ID
		}
	}
	return best
}

// place takes the job on the worker with the most cores free that holds it.
func (l *ledger) place(job capJob) (string, bool) { return l.placeOff(job, nil) }

// placeOff is place without the workers in barred.
func (l *ledger) placeOff(job capJob, barred map[string]bool) (string, bool) {
	best := l.bestFit(job, barred)
	if best == "" {
		return "", false
	}
	l.take(best, job)
	return best, true
}

// placeQueued counts the queued jobs that keep says count, oldest first. A
// queued shareable job that needs a pair reserves its share once on each of the
// two workers it will use, so a newcomer sees both shares taken. An
// unreserved job no worker could claim now (its pair blocked by the jobs
// running) reserves no helper share, so it cannot refuse a play that fits
// the free room; a reserved job tries cautious placement first (whole or pair,
// never a lone share under doubt) and falls back to uncautious placement (pair
// or lone host share) so no admitted reservation is dropped or stranded.
func (l *ledger) placeQueued(jobs []capJob, keep func(capJob) bool) {
	for _, job := range jobs {
		if job.Worker != "" || !keep(job) {
			continue
		}
		if job.Reserved {
			l.placeReserved(jobs, job)
			continue
		}
		l.placeQueuedJob(jobs, job)
	}
}

// placeReserved places a queued reservation cautious-first (accepting only a
// whole placement or a pair under doubt so a lone share never strands it) and
// falls back to uncautious placement when no cautious placement fits. Returns
// the workers that took the reservation.
func (l *ledger) placeReserved(jobs []capJob, job capJob) []string {
	if !l.cautious {
		prevRestart := l.rehearseRestart
		l.cautious = true
		l.rehearseRestart = !job.Helper
		placed := l.placeQueuedJob(jobs, job)
		l.cautious = false
		l.rehearseRestart = prevRestart
		if len(placed) > 0 {
			return placed
		}
	}
	return l.placeQueuedJob(jobs, job)
}

func (l *ledger) placeQueuedJob(jobs []capJob, job capJob) []string {
	if worker, ok := l.place(job); ok {
		return []string{worker}
	}
	if !job.shareable() || job.Helper {
		return nil
	}
	// A reserved job is already a Play's promise: it reserves its pair, or a
	// lone host share where a blocker this ledger counts leaves no pair,
	// regardless of the preemptible helpers beside it. Under a cautious pass
	// only a whole placement or pair counts, so a lone share never suppresses
	// the uncautious fallback and strands the play. An unreserved job only
	// reserves when a worker could claim it now.
	if !job.Reserved && !l.claimable(jobs, job) {
		return nil
	}
	share, helper := sharedPair(job)
	if host, partner, ok := l.pair(job); ok {
		l.take(host, share)
		l.take(partner, helper)
		return []string{host, partner}
	}
	// No pair on this ledger. Count a lone share (only outside a cautious pass)
	// for a reserved job, whose host room promotion depends on, and for a play
	// already running shared: a distinct worker holds a same-spec helper this
	// ledger counts, which the claim rule excludes beside the host, so the host
	// can still claim its share. An unreserved job with neither only blocks free room.
	if host := l.bestFit(share, nil); host != "" && !l.cautious && (job.Reserved || l.countsSameSpecHelper(jobs, share, host)) {
		l.take(host, share)
		return []string{host}
	}
	return nil
}

// claimable says whether some worker could claim the unreserved queued job,
// counted as the claim rule counts the running jobs (mayClaim's others
// ledger): this ledger's counting for viewer jobs, and helpers of the job's
// own spec excluded. One ledger and one scan of the workers: no recursion
// through the claim rule.
func (l *ledger) claimable(jobs []capJob, queued capJob) bool {
	claim := newLedger(l.nodes, jobs, func(j capJob) bool { return l.countsForClaim(j, queued) })
	if slices.ContainsFunc(l.nodes, func(n capNode) bool { return claim.fits(n.ID, queued) }) {
		return true // A worker holds it alone.
	}
	if !queued.shareable() {
		return false
	}
	share, helper := sharedPair(queued)
	return hasPair(l.nodes, func(n capNode) bool { return claim.fits(n.ID, share) }, func(n capNode) bool { return claim.fits(n.ID, helper) })
}

// countsForClaim says whether a running job counts against the unreserved
// queued job being claimed: helpers of the job's own spec never count
// (mayClaim's others excludes them), every other helper counts (Prepare jobs
// included), and a viewer's job counts as this ledger counts it, so the
// asker's own jobs stay out beside it.
func (l *ledger) countsForClaim(j capJob, queued capJob) bool {
	if j.Worker == "" {
		return false
	}
	if j.Helper {
		return j.Spec != queued.Spec
	}
	return l.keepRunning(j)
}

// countsSameSpecHelper says whether a worker other than host runs a helper
// of the queued job's spec that this ledger counts.
func (l *ledger) countsSameSpecHelper(jobs []capJob, queued capJob, host string) bool {
	for _, j := range jobs {
		if j.Worker != "" && j.Worker != host && j.Helper && j.Spec == queued.Spec && l.keepRunning(j) {
			return true
		}
	}
	return false
}

// viewerJobs are the jobs a viewer's new one waits behind: other viewers' jobs,
// and the helpers they depend on. The asker's own are replaced by it, and other
// helpers give way to a waiting viewer.
func viewerJobs(job capJob) bool { return job.Kept || !job.Helper && !job.Own }

// pairCouldHold says whether two distinct workers in the cluster have total
// capacity to share the job (each at least 0.65 of its cost, with one allowed
// to ask for helpers), ignoring what is currently running on them.
func (l *ledger) pairCouldHold(job capJob) bool {
	return l.pairMeets(job, true, true)
}

func (l *ledger) pairMeets(job capJob, needMemory, needScratch bool) bool {
	if !job.shareable() {
		return false
	}
	share, helper := sharedPair(job)
	meets := func(n capNode, target capJob) bool {
		f := l.checkRoom(n.ID, n.emptyRoom(), target)
		return !f.tooSlow && f.gpuCaps && f.gpuEnc && f.cores && (!needMemory || f.memory) && (!needScratch || f.scratch)
	}
	return hasPair(l.nodes, func(n capNode) bool { return meets(n, share) }, func(n capNode) bool { return meets(n, helper) })
}

// heldWithoutUnconfirmedRehearsal reports whether some worker or shareable pair
// has the cores, memory, and scratch to hold job if unconfirmed startup
// rehearsals are ignored.
func (l *ledger) heldWithoutUnconfirmedRehearsal(job capJob) bool {
	if !l.cautious {
		return false
	}
	if !slices.ContainsFunc(l.nodes, func(n capNode) bool { return n.unconfirmedRehearsal() && n.tooSlowAt(job, l.rehearseRestart) }) {
		return false
	}
	fitsUnconfirmed := func(n capNode, target capJob) bool {
		f := l.checkRoom(n.ID, n.emptyRoom(), target)
		if f.tooSlow && n.unconfirmedRehearsal() {
			f.tooSlow = false
		}
		return f.ok()
	}
	if slices.ContainsFunc(l.nodes, func(n capNode) bool { return fitsUnconfirmed(n, job) }) {
		return true
	}
	if !job.shareable() {
		return false
	}
	share, helper := sharedPair(job)
	return hasPair(l.nodes,
		func(n capNode) bool { return fitsUnconfirmed(n, share) },
		func(n capNode) bool { return fitsUnconfirmed(n, helper) },
	)
}

// why is room's answer with the reason of the refusal beside its words:
// playback.NoWorkerWithFreeCores, NoWorkerWithFreeMemory, NoWorkerWithFreeScratch, NoWorkerHoldsIt,
// NoWorkerHasTheMemory, NoWorkerHasTheScratch or WorkersAtCopyBound.
// unconfirmed is true when NoWorkerHoldsIt is caused solely by an unconfirmed
// start-up rehearsal on workers that otherwise hold the job's cores, memory,
// and scratch. Both reason and text are empty where the job fits on one worker.
func (l *ledger) why(job capJob) (reason, text string, unconfirmed bool) {
	for _, n := range l.nodes {
		if !job.cooledDown(n.ID) && l.fits(n.ID, job) {
			return "", "", false
		}
	}
	mostCores, mostFree, atBound, atAudioBound, atGPUBound := 0.0, 0.0, true, true, true
	var mostMemory, mostScratch, mostMemoryWithCores, mostScratchWithCores, freeMemory, freeScratch int64
	var anyNodeCouldHold, anyNodeWithCores, anyNodeWithCoresAndMemory, anyNodeWithGPUCaps, anyNodeWithGPUBudget bool
	anyNonCooledGPU := false
	coresFit, memoryFit := false, false
	caps := make([]string, 0, len(l.nodes))
	for _, n := range l.nodes {
		empty := l.checkRoom(n.ID, n.emptyRoom(), job)
		if empty.gpuCaps {
			anyNodeWithGPUCaps = true
		}
		// Exclude GPU-ineligible workers from capacity refusal maxes so a
		// CQP-only or decode-only node never inflates the reported ceiling
		// for a bitrate-capped hardware-encode job.
		if !empty.gpuCaps {
			continue
		}
		if empty.gpuEnc {
			anyNodeWithGPUBudget = true
		}
		capacity := l.emptyCapacityFor(n.ID, job)
		mostCores = max(mostCores, capacity)
		mostFree = max(mostFree, min(l.freeFor(n.ID, job), l.headroom(n.ID, job))) // A hold leaves less than the figure.
		atBound = atBound && l.copies[n.ID] >= copyBound
		atAudioBound = atAudioBound && l.audio[n.ID] >= audioBound
		label := fmt.Sprintf("%g", capacity)
		if empty.tooSlow {
			speed, _ := n.rehearsalAt(job, l.rehearseRestart)
			label = fmt.Sprintf("%g rehearsed at %.2fx", capacity, speed)
			if n.unconfirmedRehearsal() {
				label += ", unconfirmed"
			}
		}
		caps = append(caps, label)
		mostMemory, mostScratch = max(mostMemory, n.Memory), max(mostScratch, n.Scratch)

		if !empty.tooSlow && empty.gpuEnc && empty.cores {
			anyNodeWithCores = true
			mostMemoryWithCores = max(mostMemoryWithCores, n.Memory)
			if empty.memory {
				anyNodeWithCoresAndMemory = true
				mostScratchWithCores = max(mostScratchWithCores, n.Scratch)
				if empty.scratch {
					anyNodeCouldHold = true
					if !job.cooledDown(n.ID) {
						anyNonCooledGPU = true
					}
				}
			}
		}
		// Only workers that could hold the job empty count toward temporary
		// busy-memory/scratch checks so a mixed cluster's small-RAM worker
		// cannot misclassify a busy large worker or a permanent shortage.
		if !empty.memory || !empty.scratch || !empty.gpuEnc {
			continue
		}
		if job.cooledDown(n.ID) {
			continue
		}
		atGPUBound = atGPUBound && !gpuRoomFits(n, l.roomOf(n.ID), job)
		now := l.checkRoom(n.ID, l.roomOf(n.ID), job)
		cores := !now.tooSlow && now.cores && now.copies && now.audio && now.gpuEnc
		coresFit = coresFit || cores
		if cores {
			freeMemory = max(freeMemory, l.memory[n.ID])
			memoryFit = memoryFit || now.memory
		}
		if cores && now.memory {
			freeScratch = max(freeScratch, l.scratch[n.ID])
		}
	}
	if !anyNodeCouldHold && !l.pairCouldHold(job) {
		if !anyNodeWithGPUCaps && (job.HWEncode != "" || job.RequireVPPScale || job.RequireVPPToneMap) {
			return playback.NoWorkerHoldsIt, fmt.Sprintf("no worker advertises the verified GPU capabilities for this job (encode=%s bitrate_capped=%t scale_vaapi=%t tonemap_vaapi=%t; output version %d)",
				job.HWEncode, job.BitrateCapped, job.RequireVPPScale, job.RequireVPPToneMap, playback.OutputVersion), false
		}
		if job.GPUEncUnits > 0 && !anyNodeWithGPUBudget {
			return playback.NoWorkerHoldsIt, fmt.Sprintf("GPU session budget is too small: the job needs %d units and no worker's budget holds it (output version %d)",
				job.GPUEncUnits, playback.OutputVersion), false
		}
		if l.heldWithoutUnconfirmedRehearsal(job) {
			if job.shareable() {
				return playback.NoWorkerHoldsIt, fmt.Sprintf("cores are short: the job costs %.1f cores (%.2f per worker shared) and an unconfirmed start-up rehearsal holds it back (workers: %s; most: %g; output version %d)",
					job.Cost, job.Cost*shareFraction, strings.Join(caps, ", "), mostCores, playback.OutputVersion), true
			}
			return playback.NoWorkerHoldsIt, fmt.Sprintf("cores are short: the job costs %.1f cores and an unconfirmed start-up rehearsal holds it back (workers: %s; most: %g; output version %d)",
				job.Cost, strings.Join(caps, ", "), mostCores, playback.OutputVersion), true
		}
		switch {
		case job.Memory > mostMemory:
			return playback.NoWorkerHasTheMemory, fmt.Sprintf("memory is short: the job needs %d MiB and the most any worker has is %d MiB (output version %d)",
				job.Memory/playback.MiB, mostMemory/playback.MiB, playback.OutputVersion), false
		case job.Scratch > mostScratch:
			return playback.NoWorkerHasTheScratch, fmt.Sprintf("scratch space is short: the job needs %d MiB and the most any worker has is %d MiB (output version %d)",
				job.Scratch/playback.MiB, mostScratch/playback.MiB, playback.OutputVersion), false
		case anyNodeWithCores && !anyNodeWithCoresAndMemory:
			return playback.NoWorkerHasTheMemory, fmt.Sprintf("memory is short: the job needs %d MiB and the most any worker with the cores has is %d MiB (output version %d)",
				job.Memory/playback.MiB, mostMemoryWithCores/playback.MiB, playback.OutputVersion), false
		case anyNodeWithCores:
			return playback.NoWorkerHasTheScratch, fmt.Sprintf("scratch space is short: the job needs %d MiB and the most any worker with the cores and memory has is %d MiB (output version %d)",
				job.Scratch/playback.MiB, mostScratchWithCores/playback.MiB, playback.OutputVersion), false
		case job.shareable() && l.pairMeets(job, false, false) && !l.pairMeets(job, true, false):
			return playback.NoWorkerHasTheMemory, fmt.Sprintf("memory is short: the job needs %d MiB on each worker of a shared pair (output version %d)",
				job.Memory/playback.MiB, playback.OutputVersion), false
		case job.shareable() && l.pairMeets(job, false, false):
			return playback.NoWorkerHasTheScratch, fmt.Sprintf("scratch space is short: the job needs %d MiB on each worker of a shared pair (output version %d)",
				job.Scratch/playback.MiB, playback.OutputVersion), false
		case job.shareable():
			return playback.NoWorkerHoldsIt, fmt.Sprintf("cores are short: the job costs %.1f cores (%.2f per worker shared) and no worker or pair can hold it (workers: %s; most: %g; output version %d)",
				job.Cost, job.Cost*shareFraction, strings.Join(caps, ", "), mostCores, playback.OutputVersion), false
		default:
			return playback.NoWorkerHoldsIt, fmt.Sprintf("cores are short: the job costs %.1f cores and the most any worker has is %g (output version %d)",
				job.Cost, mostCores, playback.OutputVersion), false
		}
	}
	if job.HWEncode != "" && len(job.SlowWorkers) > 0 && anyNodeWithGPUBudget && !anyNonCooledGPU {
		return playback.NoWorkerHoldsIt, fmt.Sprintf("the GPU worker that held this film's last playback could not keep up, so it is cooled down briefly while another worker or CPU can take it (output version %d)", playback.OutputVersion), false
	}
	switch {
	case coresFit && !memoryFit:
		return playback.NoWorkerWithFreeMemory, fmt.Sprintf("memory is short: the job needs %d MiB and the most free on a worker with the cores is %d MiB (output version %d)",
			job.Memory/playback.MiB, max(freeMemory, 0)/playback.MiB, playback.OutputVersion), false
	case coresFit:
		return playback.NoWorkerWithFreeScratch, fmt.Sprintf("scratch space is short: the job needs %d MiB and the most free on a worker with the cores and memory is %d MiB (output version %d)",
			job.Scratch/playback.MiB, max(freeScratch, 0)/playback.MiB, playback.OutputVersion), false
	case job.Copy && atBound:
		return playback.WorkersAtCopyBound, fmt.Sprintf("every worker holds %d copies, the most it takes (output version %d)", copyBound, playback.OutputVersion), false
	case job.Audio && atAudioBound:
		return playback.NoWorkerWithFreeCores, fmt.Sprintf("every worker holds %d audio jobs, the most its network pacing allows (output version %d)", audioBound, playback.OutputVersion), false
	case job.GPUEncUnits > 0 && atGPUBound:
		return playback.NoWorkerWithFreeCores, fmt.Sprintf("every qualified GPU worker is at its hardware encode session budget (output version %d)", playback.OutputVersion), false
	}
	return playback.NoWorkerWithFreeCores, fmt.Sprintf("cores are short: the job costs %.1f cores and the most any worker has free is %.1f (output version %d)", job.Cost, max(mostFree, 0), playback.OutputVersion), false
}

// Admission is how a viewer's new job was judged: admitted on one worker or
// shared between two, or refused with a reason and its words. Cost is the
// job's, Capacities those of the worker(s) it was admitted on (reference
// cores), Workers the IDs of the workers the play would use (for a shared play,
// the host and every other worker with a helper's share free), and Most the
// most capacity any worker had.
type Admission struct {
	Reason, Text string
	// Memory and Scratch are what the job holds of a worker's budgets, in bytes.
	Memory, Scratch int64
	How             string // "one_worker" or "shared", of an admitted job; "" of a refused one.
	Cost            float64
	Capacities      []float64
	Workers         []string
	Most            float64
	// Machines are the workers' capacities, each with what it started from, for
	// a refusal's line: the operator sees whether the machines are small or
	// have been learned slow.
	Machines []Machine
	// Delivery says how an admitted reservation gets its pieces: DeliveryMade,
	// DeliveryInProgress (joined a live job), or DeliveryNew (reserved a new job).
	Delivery string
	// JobID is the live or newly reserved job's ID when Delivery is
	// DeliveryInProgress or DeliveryNew.
	JobID int64
	// Joining says this refusal has no placement now but capacity is known to
	// be joining, so a bounded wait may change the answer.
	Joining bool
	// UnconfirmedRehearsal says this refusal is only because a worker's slow
	// start-up tone-map rehearsal has not yet been confirmed while idle; the
	// worker or pair has the cores, memory, and scratch to hold the job.
	UnconfirmedRehearsal bool
	// SlowPair says the refusal is the spec's record of a pair of workers that fell
	// behind real time, not what the machines counted could hold: Machines may
	// hold the job.
	SlowPair bool
	// SlowStore says the spec's record still gives the made location time to
	// recover, even where another reason, as a remembered failure, is the refusal.
	SlowStore bool
	// Admitted is the worker and pricing snapshot under which this conversion
	// was admitted, stored on the playback's plan for compatible replacements.
	Admitted *AdmittedBasis
}

// Machine is one worker's capacity now and what it started from, in reference cores.
type Machine struct {
	Start, Held float64
}

// Where the job was admitted: on one worker that holds it alone, or shared.
const (
	AdmittedOnOneWorker = "one_worker"
	AdmittedShared      = "shared"
)

// admit is the rule, the same for every price: a job is admitted where a worker
// has its cost free, or, when it is cut into chunks, where two workers each
// have their share of it free and the one that runs it asks for helpers.
func (l *ledger) admit(job capJob) Admission {
	a := Admission{Cost: job.Cost, Memory: job.Memory, Scratch: job.Scratch}
	for _, n := range l.nodes {
		capacity := n.capacity(job.Class)
		a.Most = max(a.Most, capacity)
		a.Machines = append(a.Machines, Machine{Start: n.Start, Held: capacity})
	}
	if best := l.bestFit(job, nil); best != "" {
		a.How = AdmittedOnOneWorker
		a.Cost = job.costFor(l.byID[best])
		a.Capacities = []float64{l.capacityFor(best, job)}
		a.Workers = []string{best}
		return a
	}
	if host, partner, ok := l.pair(job); ok {
		a.How = AdmittedShared
		a.Cost = job.costFor(l.byID[host])
		a.Capacities = []float64{l.capacityFor(host, job), l.capacityFor(partner, job)}
		_, helper := sharedPair(job)
		a.Workers = []string{host}
		for _, n := range l.nodes {
			if n.ID != host && l.fits(n.ID, helper) {
				a.Workers = append(a.Workers, n.ID)
			}
		}
		return a
	}
	a.Reason, a.Text, a.UnconfirmedRehearsal = l.why(job)
	if a.Reason == playback.NoWorkerHoldsIt && job.HWEncode != "" && len(job.SlowWorkers) > 0 && strings.Contains(a.Text, "cooled down briefly") {
		a.SlowPair = true
	}
	return a
}

// pair finds the two workers of a shared play: a host that runs the viewer's
// job, and a partner for its helpers, each with its share free. The ones with
// the most free are taken.
func (l *ledger) pair(job capJob) (host, partner string, ok bool) {
	if !job.shareable() {
		return "", "", false
	}
	share, helper := sharedPair(job)
	best := 0.0
	for _, h := range l.nodes {
		if !l.fits(h.ID, share) {
			continue
		}
		for _, p := range l.nodes {
			if p.ID != h.ID && l.fits(p.ID, helper) && (!ok || l.freeFor(h.ID, share)+l.freeFor(p.ID, helper) > best) {
				host, partner, ok, best = h.ID, p.ID, true, l.freeFor(h.ID, share)+l.freeFor(p.ID, helper)
			}
		}
	}
	return host, partner, ok
}

// sharedSpec says whether a spec's play runs on helpers of other workers: its viewer's job runs on a worker too small to
// hold it alone, or none runs and no worker could. As judge does, each worker prices and rehearses the viewer's job by
// what it can decode, from the job's own row; job, a helper of the spec, stands in where the viewer has none.
func sharedSpec(nodes []capNode, jobs []capJob, job capJob) bool {
	viewer := job
	viewer.Worker, viewer.Helper, viewer.Share = "", false, false
	for _, j := range jobs {
		if j.Spec == job.Spec && !j.Helper && viewer.Worker == "" {
			viewer = j
		}
	}
	l := newLedger(nodes, nil, nil)
	l.cautious = true
	l.rehearseRestart = true
	// sharedSpec checks cores and rehearsal against current ratings, not
	// memory/scratch budgets (callers may omit them) or the replacement waiver.
	alone := func(n capNode) bool {
		f := l.checkRoomWith(n.ID, n.emptyRoom(), viewer, false)
		return !f.tooSlow && f.gpuCaps && f.cores
	}
	if viewer.Worker != "" {
		return !slices.ContainsFunc(nodes, func(n capNode) bool { return n.ID == viewer.Worker && alone(n) })
	}
	return !slices.ContainsFunc(nodes, alone)
}

// judge says whether a viewer's new job is admitted. The asker's own jobs and
// all helpers give way to a waiting viewer; other viewers' own jobs stay.
func judge(nodes []capNode, jobs []capJob, job capJob) Admission {
	return judgeAt(nodes, jobs, job, true)
}

// judgeAt is judge with explicit control over whether GPU-decoded rehearsal
// checks use RestartGPUCost (true for Play, looks, and expired-reservation
// re-admission; false for KeepAhead's early start).
func judgeAt(nodes []capNode, jobs []capJob, job capJob, rehearseRestart bool) Admission {
	free := newLedger(nodes, jobs, viewerJobs)
	free.placeQueued(jobs, viewerJobs)
	// The queued jobs were admitted: only the new one is held to what rehearsals and unproven starts say.
	free.cautious = true
	free.rehearseRestart = rehearseRestart
	return free.admit(job)
}

// judgeReplacement judges a conversion that replaces a compatible live
// playback on the same viewer's device. Normal admission runs first; only when
// it refuses on cores and basis is non-nil is the job re-judged against the
// unchanged workers' admitted baseline. usedBasis is true when the baseline was
// needed to admit the job.
func judgeReplacement(nodes []capNode, jobs []capJob, job capJob, basis *AdmittedBasis) (judged Admission, usedBasis bool) {
	return judgeReplacementAt(nodes, jobs, job, basis, true)
}

func judgeReplacementAt(nodes []capNode, jobs []capJob, job capJob, basis *AdmittedBasis, rehearseRestart bool) (judged Admission, usedBasis bool) {
	normal := judgeAt(nodes, jobs, job, rehearseRestart)
	if normal.Reason == "" || basis == nil ||
		(normal.Reason != playback.NoWorkerHoldsIt && normal.Reason != playback.NoWorkerWithFreeCores) {
		return normal, false
	}
	replaced := job
	replaced.Admitted = basis
	admitted := judgeAt(nodes, jobs, replaced, rehearseRestart)
	if admitted.Reason == "" {
		return admitted, true
	}
	if normal.Reason == playback.NoWorkerHoldsIt && admitted.Reason == playback.NoWorkerWithFreeCores {
		return admitted, false
	}
	return normal, false
}

// givesWay says whether preemptHelpers may stop the running job held to make room for job.
func givesWay(held, job capJob, stuck bool) bool {
	return held.Helper && !held.Kept && (held.Spec != job.Spec || held.Prepare || stuck)
}

// preemptHelpers cancels the fewest helpers that make a waiting viewer's job
// fit, the ones whose viewers have the most film ahead first, on the one worker
// or pair where fewest do; where as few do on more than one, it leaves running
// the helper of the viewer with the least film ahead. A viewer's own job is
// never cancelled, nor is a helper a live viewer's next fall-behind window
// depends on (Kept), nor a helper of the job's own spec unless the job is stuck
// waiting in the queue. Called under the helpers lock.
func preemptHelpers(ctx context.Context, tx pgx.Tx, nodes []capNode, jobs []capJob, job capJob, stuck bool) (bool, error) {
	// The row says who else hears a job that has one: a joiner's promotion names only the joiner.
	if i := slices.IndexFunc(jobs, func(j capJob) bool { return j.ID == job.ID }); job.ID != 0 && i >= 0 {
		job.Watchers = append(slices.Clone(jobs[i].Watchers), jobs[i].Owner)
		job.Owner = cmp.Or(job.Owner, jobs[i].Owner)
	}
	// A picture never waits for its own sound: where job is one, its sounds keep their memory and hold no cores.
	jobs = slices.Clone(jobs)
	for i := range jobs {
		if besidePicture(job, jobs[i]) {
			jobs[i].Cost = 0
		}
	}
	l := newLedger(nodes, jobs, func(capJob) bool { return true })
	l.placeQueued(jobs, func(j capJob) bool { return !j.Helper && (job.ID == 0 || j.ID != job.ID) })
	// A job stuck in the queue was admitted already, and is not held to a doubt again (judge).
	l.cautious = !stuck
	l.rehearseRestart = !stuck && !job.Helper
	// A sound beside its playback's picture is taken by that picture's worker: no helper gives way for its cores. One
	// that has waited unclaimed (stuck) is held to them again, so that a helper can still rescue it.
	job.BesidePicture = !stuck && job.Audio && slices.ContainsFunc(jobs, func(j capJob) bool { return besidePicture(j, job) })
	if !stuck && l.admit(job).Reason == "" {
		return false, nil
	}
	helpersByWorker := map[string][]capJob{}
	for _, held := range jobs {
		if held.Worker != "" && givesWay(held, job, stuck) {
			helpersByWorker[held.Worker] = append(helpersByWorker[held.Worker], held)
		}
	}
	for id, helpers := range helpersByWorker {
		slices.SortFunc(helpers, func(a, b capJob) int {
			if a.Prepare != b.Prepare {
				if a.Prepare {
					return -1
				}
				return 1
			}
			return cmp.Or(cmp.Compare(b.Ahead, a.Ahead), cmp.Compare(b.Start, a.Start), cmp.Compare(b.ID, a.ID))
		})
		helpersByWorker[id] = helpers
	}
	plan := func(n capNode, target capJob) (stop []int64, ok bool) {
		r := l.roomOf(n.ID)
		for _, helper := range helpersByWorker[n.ID] {
			if l.checkRoom(n.ID, r, target).ok() {
				break
			}
			r.used, r.busy = max(0, r.used-l.realNeed(n.ID, helper)), r.busy-1
			r.gpuEnc = max(0, r.gpuEnc-helper.GPUEncUnits)
			if helper.GPUEncUnits == 0 && n.canDecode(helper.Decode) {
				r.gpuDec = max(0, r.gpuDec-helper.GPUDecodeUnits)
			}
			r.memory, r.scratch, stop = r.memory+helper.Memory, r.scratch+helper.Scratch, append(stop, helper.ID)
		}
		return stop, l.checkRoom(n.ID, r, target).ok()
	}
	// The plan that stops fewest helpers wins, and of equal ones the one that stops the viewers with the most film ahead.
	ahead := map[int64]int{}
	for _, held := range jobs {
		ahead[held.ID] = held.Ahead
	}
	neediest := func(ids []int64) int {
		least := aheadUnknown
		for _, id := range ids {
			least = min(least, ahead[id])
		}
		return least
	}
	cheaper := func(a, b []int64) bool { return len(a) < len(b) || len(a) == len(b) && neediest(a) > neediest(b) }
	var cancel []int64
	better := func(stop []int64) bool { return len(stop) > 0 && (cancel == nil || cheaper(stop, cancel)) }
	for _, n := range nodes {
		if stop, ok := plan(n, job); ok && better(stop) {
			cancel = stop
		}
	}
	if cancel == nil && job.shareable() {
		share, helper := sharedPair(job)
		type partnerPlan struct {
			id   string
			stop []int64
		}
		// One linear pass finds the two partners that are cheapest to make room on (fewest stops, then the
		// viewers with the most film ahead), so every valid host pairs with the best distinct partner in O(N).
		var best1, best2 *partnerPlan
		for _, p := range nodes {
			stop, ok := plan(p, helper)
			if !ok {
				continue
			}
			cand := &partnerPlan{id: p.ID, stop: stop}
			switch {
			case best1 == nil || cheaper(cand.stop, best1.stop):
				best2, best1 = best1, cand
			case best2 == nil || cheaper(cand.stop, best2.stop):
				best2 = cand
			}
		}
		for _, h := range nodes {
			hostStop, hostOK := plan(h, share)
			if !hostOK {
				continue
			}
			partner := best1
			if partner != nil && partner.id == h.ID {
				partner = best2
			}
			if partner == nil {
				continue
			}
			stop := append(slices.Clone(hostStop), partner.stop...)
			if better(stop) {
				cancel = stop
			}
		}
	}
	if len(cancel) == 0 {
		return false, nil
	}
	tag, err := tx.Exec(ctx, `UPDATE transcode_jobs SET state = 'cancelled', error = $2, ended_at = now()
		WHERE id = ANY($1) AND state IN ('queued', 'running')`, cancel, stoppedForNewViewer)
	return tag.RowsAffected() > 0, err
}
