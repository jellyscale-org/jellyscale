package transcode

import (
	"testing"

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

// A job that runs from the film's start on a worker that found the decode
// profile is charged the measured GPU price; the same job elsewhere keeps its
// CPU price. Admission may only spend the saving where the GPU will be used.
func TestGPUPriceIsUsedOnlyOnAWorkerThatCanDecode(t *testing.T) {
	job := gpuPriceTestJob(t, 0)
	cpu := gpuPriceNode("cpu", 1.2)
	gpu := gpuPriceNode("gpu", 1.2, playback.DecodeH264)
	if got := job.costFor(cpu); got != 1.4 {
		t.Errorf("a CPU worker priced the job at %v cores, want 1.4", got)
	}
	if got := job.costFor(gpu); !gpuPriceNear(got, 1.12) {
		t.Errorf("a GPU worker priced the job at %v cores, want 1.12", got)
	}
	if got := judge([]capNode{gpu}, nil, job); got.Reason != "" || got.How != AdmittedOnOneWorker || !gpuPriceNear(got.Cost, 1.12) {
		t.Errorf("the GPU worker did not admit at the GPU price: %+v", got)
	}
	if got := judge([]capNode{cpu}, nil, job); got.Reason == "" {
		t.Errorf("a CPU worker admitted a job that fits only at the GPU price: %+v", got)
	}

	// A restart stays on the CPU even when the worker can decode the profile.
	restart := gpuPriceTestJob(t, 5)
	if got := restart.costFor(gpu); got != 1.4 {
		t.Errorf("a restart on a GPU worker cost %v cores, want 1.4", got)
	}
	if got := judge([]capNode{gpu}, nil, restart); got.Reason == "" {
		t.Errorf("a restart was admitted at the GPU price: %+v", got)
	}
}

// A job already running on a GPU worker reserves the smaller price, so the
// next viewer is counted against what that worker really holds.
func TestRunningGPUJobReservesTheGPUPrice(t *testing.T) {
	gpu := gpuPriceNode("gpu", 2.3, playback.DecodeH264)
	held := gpuPriceTestJob(t, 0)
	held.ID, held.Worker = 1, "gpu"
	if got := judge([]capNode{gpu}, []capJob{held}, gpuPriceTestJob(t, 0)); got.Reason != "" {
		t.Errorf("a second job did not fit beside a GPU job: %+v", got)
	}

	cpu := gpuPriceNode("cpu", 2.3)
	held.Worker = "cpu"
	if got := judge([]capNode{cpu}, []capJob{held}, gpuPriceTestJob(t, 0)); got.Reason == "" {
		t.Errorf("a second job fit beside a CPU job at the GPU price: %+v", got)
	}
}
