package transcode

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	playback "jellyscale/internal/spec"
)

func gpuPriceTestJob(t *testing.T, start int) capJob {
	t.Helper()
	film := playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080, VideoBitrate: 2_000_000, AudioBitrate: 128_000}
	job, err := capOf(film)
	if err != nil {
		t.Fatal(err)
	}
	job.Start = start
	job.Decode = playback.DecodeH264
	job.GPUCost = film.GPUCost(playback.DecodeH264)
	job.RestartGPUCost = film.RestartGPUCost(playback.DecodeH264)
	return job
}

func gpuRestartTestJob(t *testing.T, start int) capJob {
	t.Helper()
	film := playback.Spec{SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080, ToneMap: playback.PQ,
		VideoBitrate: 8_000_000, AudioBitrate: 128_000}
	job, err := capOf(film)
	if err != nil {
		t.Fatal(err)
	}
	job.Start = start
	job.Decode = playback.DecodeHEVC10
	job.GPUCost = film.GPUCost(playback.DecodeHEVC10)
	job.RestartGPUCost = film.RestartGPUCost(playback.DecodeHEVC10)
	return job
}

func gpuPriceNode(id string, cores float64, profiles ...playback.DecodeProfile) capNode {
	names := make([]string, 0, len(profiles))
	for _, profile := range profiles {
		names = append(names, string(profile))
	}
	return capNode{ID: id, Cores: cores, Memory: 8 * playback.GiB, Scratch: 8 * playback.GiB, GPU: names}
}

func gpuPriceNear(got, want float64) bool { return got > want-1e-9 && got < want+1e-9 }

// A job running from the film's start on a GPU worker is charged its measured
// from-start price (1.246), while Play admission checks RestartGPUCost (1.4)
// so a job is never admitted solo at start=0 when it becomes unclaimable solo
// after a seek.
func TestGPUPriceIsUsedOnlyOnAWorkerThatCanDecode(t *testing.T) {
	job := gpuPriceTestJob(t, 0)
	cpu := gpuPriceNode("cpu", 1.3)
	gpu := gpuPriceNode("gpu", 1.3, playback.DecodeH264)
	if got := job.costFor(cpu); got != 1.4 {
		t.Errorf("a CPU worker priced the job at %v cores, want 1.4", got)
	}
	if got := job.costFor(gpu); !gpuPriceNear(got, 1.246) {
		t.Errorf("a GPU worker priced the job at %v cores, want 1.246", got)
	}
	if got := judge([]capNode{gpu}, nil, job); got.Reason == "" {
		t.Errorf("a 1.3-core GPU worker admitted start=0 solo when restart costs 1.4: %+v", got)
	}
	if got := judge([]capNode{cpu}, nil, job); got.Reason == "" {
		t.Errorf("a CPU worker admitted a job that fits only at the GPU price: %+v", got)
	}

	// A 1080p restart saves nothing beyond noise, so it keeps the CPU price
	// even when the worker can decode the profile.
	restart := gpuPriceTestJob(t, 5)
	if got := restart.costFor(gpu); got != 1.4 {
		t.Errorf("a restart on a GPU worker cost %v cores, want 1.4", got)
	}
	if got := judge([]capNode{gpu}, nil, restart); got.Reason == "" {
		t.Errorf("a restart was admitted below the CPU price: %+v", got)
	}

	// On 4K HDR (CPU 3.6, start 2.628, restart 3.276), a 3.3-core GPU worker
	// admits both start=0 and restart solo, while a 3.0-core GPU worker
	// refuses solo so a seek never strands it.
	gpu33 := gpuPriceNode("gpu33", 3.3, playback.DecodeHEVC10)
	gpu30 := gpuPriceNode("gpu30", 3.0, playback.DecodeHEVC10)
	hdrStart := gpuRestartTestJob(t, 0)
	if got := judge([]capNode{gpu33}, nil, hdrStart); got.Reason != "" || got.How != AdmittedOnOneWorker || !gpuPriceNear(got.Cost, 3.6*0.73) {
		t.Errorf("a 3.3-core GPU worker did not admit 4K HDR start=0 solo: %+v", got)
	}
	if got := judge([]capNode{gpu30}, nil, hdrStart); got.Reason == "" {
		t.Errorf("a 3.0-core GPU worker admitted 4K HDR start=0 solo when restart costs 3.276: %+v", got)
	}
}

// A restart on a GPU worker is decoded on the device and charged the smaller
// restart price, while a from-start job keeps the larger measured price.
func TestGPURestartIsPricedAtTheRestartFraction(t *testing.T) {
	gpu := gpuPriceNode("gpu", 3.3, playback.DecodeHEVC10)
	cpu := gpuPriceNode("cpu", 3.3)
	restart := gpuRestartTestJob(t, 5)
	start := gpuRestartTestJob(t, 0)

	if got := restart.costFor(cpu); !gpuPriceNear(got, 3.6) {
		t.Errorf("a CPU worker priced a restart at %v cores, want 3.6", got)
	}
	if got := restart.costFor(gpu); !gpuPriceNear(got, 3.276) {
		t.Errorf("a GPU worker priced a restart at %v cores, want 3.276", got)
	}
	if got := start.costFor(gpu); !gpuPriceNear(got, 3.6*0.73) {
		t.Errorf("a GPU worker priced a from-start job at %v cores, want %v", got, 3.6*0.73)
	}
	if got := judge([]capNode{gpu}, nil, restart); got.Reason != "" || !gpuPriceNear(got.Cost, 3.276) {
		t.Errorf("the GPU worker did not admit the restart at the restart price: %+v", got)
	}
	if got := judge([]capNode{cpu}, nil, restart); got.Reason == "" {
		t.Errorf("a CPU worker admitted a restart at the GPU price: %+v", got)
	}
}

type gpuRowExec struct {
	sql  string
	args []any
}

func (e *gpuRowExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	e.sql, e.args = sql, args
	return pgconn.CommandTag{}, nil
}

// A profile that failed a job is dropped from the row at the next refresh, so
// admission on an api replica stops paying the GPU price for it.
func TestRefreshPublishesLiveGPUProfiles(t *testing.T) {
	gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	w := &Worker{ID: "gpu", GPU: gpu}
	row := &gpuRowExec{}
	if err := w.publishGPUProfiles(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(row.sql, "gpu_decode_profiles") {
		t.Fatalf("the refresh did not write the profiles: %s", row.sql)
	}
	published, ok := row.args[1].([]string)
	if !ok || !slices.Contains(published, string(DecodeH264)) {
		t.Fatalf("the row published %v, want h264", row.args[1])
	}
	gpu.disable(DecodeH264)
	if err := w.publishGPUProfiles(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	published, ok = row.args[1].([]string)
	if !ok || len(published) != 0 {
		t.Fatalf("after a failure the row published %v, want no profiles", row.args[1])
	}
}

// Until that refresh, the worker's own claim must use the live list, not the
// profile its row still advertises, or it would claim CPU work at GPU prices.
func TestWorkerClaimUsesLiveGPUProfiles(t *testing.T) {
	gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{}}
	w := &Worker{ID: "gpu", GPU: gpu}
	nodes := []capNode{gpuPriceNode("gpu", 1.3, playback.DecodeH264)} // The row is still stale.
	w.liveGPUProfiles(nodes)
	job := gpuPriceTestJob(t, 0)
	if got := job.costFor(nodes[0]); got != 1.4 {
		t.Errorf("a stale row priced the job at %v cores, want the CPU price 1.4", got)
	}
}

// A job already running on a GPU worker reserves the smaller from-start price
// (1.246), so a second job needing 1.4 at restart fits on 2.65 cores (leaving
// 1.404 free) on GPU, whereas on CPU (1.4 running, 1.25 free) it does not.
func TestRunningGPUJobReservesTheGPUPrice(t *testing.T) {
	gpu := gpuPriceNode("gpu", 2.65, playback.DecodeH264)
	held := gpuPriceTestJob(t, 0)
	held.ID, held.Worker = 1, "gpu"
	if got := judge([]capNode{gpu}, []capJob{held}, gpuPriceTestJob(t, 0)); got.Reason != "" {
		t.Errorf("a second job did not fit beside a GPU job: %+v", got)
	}

	cpu := gpuPriceNode("cpu", 2.65)
	held.Worker = "cpu"
	if got := judge([]capNode{cpu}, []capJob{held}, gpuPriceTestJob(t, 0)); got.Reason == "" {
		t.Errorf("a second job fit beside a CPU job at the GPU price: %+v", got)
	}
}

func TestCapJobApplySpecJSONMatchesCapOf(t *testing.T) {
	hdr := playback.Spec{
		SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080,
		ToneMap: playback.PQ, VideoBitrate: 8_000_000, AudioBitrate: 128_000,
		GPUDecode: playback.DecodeHEVC10,
	}
	want, err := capOf(hdr)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(hdr)
	if err != nil {
		t.Fatal(err)
	}

	var fromJSON capJob
	fromJSON.applySpecJSON(raw)
	if fromJSON.Class != want.Class || fromJSON.Decode != want.Decode ||
		!gpuPriceNear(fromJSON.GPUCost, want.GPUCost) || !gpuPriceNear(fromJSON.RestartGPUCost, want.RestartGPUCost) {
		t.Fatalf("applySpecJSON got (%q, %q, %g, %g), want (%q, %q, %g, %g)",
			fromJSON.Class, fromJSON.Decode, fromJSON.GPUCost, fromJSON.RestartGPUCost,
			want.Class, want.Decode, want.GPUCost, want.RestartGPUCost)
	}

	// A Decode read from the row stays authoritative even when the JSON omits it.
	noDecode := hdr
	noDecode.GPUDecode = ""
	noDecodeRaw, err := json.Marshal(noDecode)
	if err != nil {
		t.Fatal(err)
	}
	preset := capJob{Decode: playback.DecodeHEVC10}
	preset.applySpecJSON(noDecodeRaw)
	if preset.Decode != playback.DecodeHEVC10 || !gpuPriceNear(preset.GPUCost, want.GPUCost) || !gpuPriceNear(preset.RestartGPUCost, want.RestartGPUCost) {
		t.Fatalf("preset Decode got (%q, %g, %g), want (%q, %g, %g)",
			preset.Decode, preset.GPUCost, preset.RestartGPUCost,
			playback.DecodeHEVC10, want.GPUCost, want.RestartGPUCost)
	}

	// A spec without GPUDecode leaves GPU prices zero while still setting Class.
	plain, err := capOf(noDecode)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Class != want.Class || plain.Decode != "" || plain.GPUCost != 0 || plain.RestartGPUCost != 0 {
		t.Fatalf("capOf without GPUDecode got (%q, %q, %g, %g), want (%q, \"\", 0, 0)",
			plain.Class, plain.Decode, plain.GPUCost, plain.RestartGPUCost, want.Class)
	}

	// An undecodable spec sets neither Class nor GPU prices.
	var bad capJob
	bad.applySpecJSON([]byte(`"not a spec"`))
	if bad.Class != "" || bad.Decode != "" || bad.GPUCost != 0 || bad.RestartGPUCost != 0 {
		t.Fatalf("applySpecJSON on bad JSON got (%q, %q, %g, %g), want all zero",
			bad.Class, bad.Decode, bad.GPUCost, bad.RestartGPUCost)
	}
}
