//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
)

// gpuPriceSpec is a re-encode of the measured shape, pointed at the
// rig's film so a worker could run it. Its CPU price is 1.4 and its GPU price
// on a worker that found h264 is 1.246.
func gpuPriceSpec(t *testing.T, r *rig) playback.Spec {
	t.Helper()
	video := media.MediaStream{Index: 0, Type: "Video", Codec: "h264", Profile: "High", Level: 40, BitDepth: 8,
		VideoRangeType: "SDR", Width: 1280, Height: 720, AverageFrameRate: 24}
	audio := media.MediaStream{Index: 1, Type: "Audio", Codec: "ac3", Channels: 2, IsDefault: true}
	source := playback.Source{ID: r.spec.Source, ETag: r.spec.ETag, Container: "mkv", Bitrate: 2_000_000,
		RunTimeTicks: 900_000_000, Streams: []media.MediaStream{video, audio},
		Keyframes: fourSecondKeyframes(), VideoEnd: 900_000_000, Size: 22_500_000}
	film, err := playback.NewSpec(r.spec.Item, playback.Params{SourceID: r.spec.Source, AudioIndex: 1,
		VideoBitrate: 2_000_000, AudioBitrate: 64_000, Copy: false,
		AudioCodecs: []string{"aac"}, MaxAudioChannels: 2}, source)
	if err != nil {
		t.Fatal(err)
	}
	film = film.Framed(1280, 720, 40, "h264")
	film.AudioBitrate = 64_000 + specSerial.Add(1) // A hash nobody else's.
	if film.GPUDecode != playback.DecodeH264 || film.Cost() != 1.4 {
		t.Fatalf("the film is %+v at %v cores, want h264 at 1.4", film, film.Cost())
	}
	return film
}

// The worker's row and the job's spec reach the ledger through Postgres, not
// through memory: changing the row alone must change what the job costs there.
func TestGPUPriceIsReadFromTheWorkerRow(t *testing.T) {
	r := newRig(t, nil)
	film := gpuPriceSpec(t, r)
	raw, err := json.Marshal(film)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, state)
		VALUES ($1, $2, $3, 0, 0, $4, $5, 'queued')`, film.Hash(), raw, "gpu-owner", playback.OutputVersion, film.Cost())
	r.addNode(t, "gpu", 1.2, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{h264}' WHERE id = 'gpu'`)

	read := func() ([]capNode, []capJob) {
		t.Helper()
		nodes, jobs, err := readCapacity(context.Background(), r.pool, capQuery{Filter: "true", Queue: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if len(nodes) != 1 || len(jobs) != 1 {
			t.Fatalf("read %d nodes and %d jobs, want one of each", len(nodes), len(jobs))
		}
		return nodes, jobs
	}
	nodes, jobs := read()
	if len(nodes[0].GPU) != 1 || nodes[0].GPU[0] != string(playback.DecodeH264) {
		t.Fatalf("the node's profiles are %v, want h264", nodes[0].GPU)
	}
	if jobs[0].Decode != playback.DecodeH264 || jobs[0].Start != 0 {
		t.Fatalf("the job read %q from segment %d, want h264 from the start", jobs[0].Decode, jobs[0].Start)
	}
	if got, want := jobs[0].costFor(nodes[0]), 1.246; math.Abs(got-want) > 1e-9 {
		t.Errorf("the row priced the job at %v cores, want %v", got, want)
	}

	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{}' WHERE id = 'gpu'`)
	nodes, jobs = read()
	if got, want := jobs[0].costFor(nodes[0]), 1.4; math.Abs(got-want) > 1e-9 {
		t.Errorf("a CPU worker priced the job at %v cores, want %v", got, want)
	}
}

// A restart reads its restart price from the row too: the same worker row and
// spec price a from-start job at 2.628 and a restart at 3.276.
func TestRestartGPUPriceIsReadFromTheWorkerRow(t *testing.T) {
	r := newRig(t, nil)
	film := playback.Spec{SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080,
		ToneMap: playback.PQ, VideoBitrate: 8_000_000, AudioBitrate: 128_000, GPUDecode: playback.DecodeHEVC10}
	raw, err := json.Marshal(film)
	if err != nil {
		t.Fatal(err)
	}
	r.addNode(t, "gpu", 3.3, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{hevc10}' WHERE id = 'gpu'`)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, state)
		VALUES ($1, $2, $3, 5, 5, $4, $5, 'queued')`, "restart-price-"+film.Hash(), raw, "restart-owner", playback.OutputVersion, film.Cost())

	nodes, jobs, err := readCapacity(context.Background(), r.pool, capQuery{Filter: "true", Queue: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || len(jobs) != 1 {
		t.Fatalf("read %d nodes and %d jobs, want one of each", len(nodes), len(jobs))
	}
	if jobs[0].Decode != playback.DecodeHEVC10 || jobs[0].Start != 5 {
		t.Fatalf("the job read %q from segment %d, want hevc10 from segment 5", jobs[0].Decode, jobs[0].Start)
	}
	if got, want := jobs[0].costFor(nodes[0]), 3.276; math.Abs(got-want) > 1e-9 {
		t.Errorf("the row priced the restart at %v cores, want %v", got, want)
	}
}

// Admission on an api replica has no worker's memory: only the row tells it
// TestAdmissionSpendsTheGPUPriceOnlyOnTheWorkerRow verifies that admission
// spends the GPU decode price only when the worker row advertises the profile,
// and respects start=0 vs restart symmetry so solo admission survives a seek.
func TestAdmissionSpendsTheGPUPriceOnlyOnTheWorkerRow(t *testing.T) {
	r := newRig(t, nil)
	film := playback.Spec{SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080,
		ToneMap: playback.PQ, VideoBitrate: 8_000_000, AudioBitrate: 128_000, GPUDecode: playback.DecodeHEVC10}
	r.addNode(t, "gpu", 3.3, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{hevc10}' WHERE id = 'gpu'`)
	j := r.jobs(t)

	admission, err := j.LookAt(context.Background(), film, 0, r.user, "gpu-device")
	if err != nil || admission.Reason != "" || admission.How != AdmittedOnOneWorker {
		t.Fatalf("the GPU worker refused the job: %+v, %v", admission, err)
	}
	if math.Abs(admission.Cost-3.6*0.73) > 1e-9 {
		t.Errorf("admission counted %v cores, want the GPU price %v", admission.Cost, 3.6*0.73)
	}

	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{}' WHERE id = 'gpu'`)
	admission, err = j.LookAt(context.Background(), film, 0, r.user, "cpu-device")
	if err != nil || admission.Reason == "" {
		t.Fatalf("a CPU worker admitted the job at the GPU price: %+v, %v", admission, err)
	}

	// A 3.0-core GPU worker refuses solo start=0 because restart costs 3.276.
	r.exec(t, `UPDATE transcode_nodes SET cores = 3.0, slots = 3, gpu_decode_profiles = '{hevc10}' WHERE id = 'gpu'`)
	admission, err = j.LookAt(context.Background(), film, 0, r.user, "gpu-device")
	if err != nil || admission.Reason == "" {
		t.Fatalf("a 3.0-core GPU worker admitted start=0 solo when restart costs 3.276: %+v, %v", admission, err)
	}
}

// claimIn must price a queued job at the CPU price when this worker has
// disabled the profile its row still advertises. The row says h264 and the
// worker holds 1.3 cores: the GPU price 1.246 fits, the CPU price 1.4 does not.
// Removing w.liveGPUProfiles(nodes) from claimIn makes this claim the job.
func TestClaimInUsesTheLiveProfileNotTheStaleRow(t *testing.T) {
	r := newRig(t, nil)
	film := gpuPriceSpec(t, r)
	raw, err := json.Marshal(film)
	if err != nil {
		t.Fatal(err)
	}
	const id = "gpu-claim"
	r.addNode(t, id, 1.3, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{h264}' WHERE id = $1`, id)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, state)
		VALUES ($1, $2, $3, 0, 0, $4, $5, 'queued')`, film.Hash(), raw, "gpu-claim-owner", playback.OutputVersion, film.Cost())

	w := &Worker{ID: id, Pool: r.pool, GPU: &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{}}}
	_, claimed, err := w.claimIn(context.Background(), "claim-session")
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("a worker with the profile disabled claimed a CPU-priced job at the GPU price")
	}
	var state string
	if err := r.pool.QueryRow(context.Background(), "SELECT state FROM transcode_jobs WHERE spec_hash = $1", film.Hash()).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "queued" {
		t.Fatalf("the job is %s, want it left queued", state)
	}
}

// refreshRow must republish the profiles that are usable now. A profile that
// failed a job is disabled in memory, and admission on an api replica reads
// only the row. Reverting refreshRow to a seen_at-only UPDATE leaves h264
// advertised and fails this test.
func TestRefreshRowPublishesDisabledProfiles(t *testing.T) {
	r := newRig(t, nil)
	const id = "gpu-refresh"
	r.addNode(t, id, 2, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{h264}' WHERE id = $1`, id)
	gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	w := &Worker{ID: id, Pool: r.pool, GPU: gpu}
	look := &lookConn{w: w}
	defer look.close()

	profiles := func() []string {
		t.Helper()
		var got []string
		if err := r.pool.QueryRow(context.Background(), "SELECT gpu_decode_profiles FROM transcode_nodes WHERE id = $1", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := profiles(); len(got) != 1 || got[0] != string(playback.DecodeH264) {
		t.Fatalf("the row starts with %v, want h264", got)
	}
	gpu.disable(DecodeH264)
	seen := time.Time{}
	w.refreshRow(context.Background(), look, &seen)
	if got := profiles(); len(got) != 0 {
		t.Fatalf("after the failure the row advertises %v, want no profiles", got)
	}
}
