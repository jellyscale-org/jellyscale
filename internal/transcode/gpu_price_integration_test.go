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

// gpuPriceSpec is a re-encode of the shape JEL-107 measured, pointed at the
// rig's film so a worker could run it. Its CPU price is 1.4 and its GPU price
// on a worker that found h264 is 1.12.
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
		AudioCodecs: playback.AudioCodecList("aac"), MaxAudioChannels: 2}, source)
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
	if got, want := jobs[0].costFor(nodes[0]), 1.12; math.Abs(got-want) > 1e-9 {
		t.Errorf("the row priced the job at %v cores, want %v", got, want)
	}

	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{}' WHERE id = 'gpu'`)
	nodes, jobs = read()
	if got, want := jobs[0].costFor(nodes[0]), 1.4; math.Abs(got-want) > 1e-9 {
		t.Errorf("a CPU worker priced the job at %v cores, want %v", got, want)
	}
}

// Admission on an api replica has no worker's memory: only the row tells it
// whether the GPU price may be spent. One worker that holds 1.2 cores takes
// the job at 1.12 only while its row advertises h264.
func TestAdmissionSpendsTheGPUPriceOnlyOnTheWorkerRow(t *testing.T) {
	r := newRig(t, nil)
	film := gpuPriceSpec(t, r)
	r.addNode(t, "gpu", 1.2, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{h264}' WHERE id = 'gpu'`)
	j := r.jobs(t)

	admission, err := j.AdmitAt(context.Background(), film, 0, r.user, "gpu-device")
	if err != nil || admission.Reason != "" || admission.How != AdmittedOnOneWorker {
		t.Fatalf("the GPU worker refused the job: %+v, %v", admission, err)
	}
	if math.Abs(admission.Cost-1.12) > 1e-9 {
		t.Errorf("admission counted %v cores, want the GPU price 1.12", admission.Cost)
	}

	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{}' WHERE id = 'gpu'`)
	admission, err = j.AdmitAt(context.Background(), film, 0, r.user, "cpu-device")
	if err != nil || admission.Reason == "" {
		t.Fatalf("a CPU worker admitted the job at the GPU price: %+v, %v", admission, err)
	}
}
