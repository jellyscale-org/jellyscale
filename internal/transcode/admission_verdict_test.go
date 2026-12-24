package transcode

import (
	"errors"
	"fmt"
	"testing"

	playback "jellyscale/internal/spec"
)

func TestJudgeVerdict(t *testing.T) {
	job := capJob{Cost: 3.6, Memory: 1900 << 20, Scratch: 128 << 20}
	boom := "ffmpeg exited 1"
	judgedBusy := Admission{
		Reason:  playback.NoWorkerWithFreeCores,
		Text:    "cores are short",
		Cost:    3.6,
		Memory:  job.Memory,
		Scratch: job.Scratch,
		Most:    2.0,
	}
	judgedAdmitted := Admission{
		How:        AdmittedOnOneWorker,
		Cost:       3.6,
		Memory:     job.Memory,
		Scratch:    job.Scratch,
		Capacities: []float64{4.0},
		Workers:    []string{"w1"},
		Most:       4.0,
	}
	version := playback.OutputVersion + 2

	cases := []struct {
		name           string
		judged         Admission
		workers        int
		versionWorkers int
		failure        *string
		want           Admission
	}{
		{
			name:    "remembered failure overrides missing workers and judged verdict",
			judged:  judgedAdmitted,
			failure: &boom,
			want: Admission{
				Reason:  playback.RememberedFailure,
				Text:    "the last attempt failed: " + boom,
				Cost:    job.Cost,
				Memory:  job.Memory,
				Scratch: job.Scratch,
			},
		},
		{
			name:   "no workers running preserves job price",
			judged: judgedAdmitted,
			want: Admission{
				Reason:  playback.NoWorkerRunning,
				Text:    "no transcode worker is running",
				Cost:    job.Cost,
				Memory:  job.Memory,
				Scratch: job.Scratch,
			},
		},
		{
			name:    "only other output version running names requested version",
			judged:  judgedAdmitted,
			workers: 1,
			want: Admission{
				Reason:  playback.NoWorkerOfThisOutputVersion,
				Text:    fmt.Sprintf("no transcode worker of output version %d is running", version),
				Cost:    job.Cost,
				Memory:  job.Memory,
				Scratch: job.Scratch,
			},
		},
		{
			name:           "workers of version present returns judged refusal",
			judged:         judgedBusy,
			workers:        2,
			versionWorkers: 1,
			want:           judgedBusy,
		},
		{
			name:           "workers of version present returns admitted verdict",
			judged:         judgedAdmitted,
			workers:        2,
			versionWorkers: 1,
			want:           judgedAdmitted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := judgeVerdict(job, tc.judged, tc.workers, tc.versionWorkers, version, tc.failure)
			if got.Reason != tc.want.Reason || got.Text != tc.want.Text || got.How != tc.want.How ||
				got.Cost != tc.want.Cost || got.Memory != tc.want.Memory || got.Scratch != tc.want.Scratch ||
				got.Most != tc.want.Most {
				t.Fatalf("judgeVerdict() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestWaitsForLockless(t *testing.T) {
	cases := []struct {
		reason string
		want   bool
	}{
		{"", false},
		{playback.RememberedFailure, false},
		{playback.NoWorkerOfThisOutputVersion, false},
		{playback.NoWorkerRunning, true},
		{playback.NoWorkerWithFreeCores, true},
		{playback.NoWorkerWithFreeMemory, true},
		{playback.NoWorkerWithFreeScratch, true},
		{playback.NoWorkerHoldsIt, true},
		{playback.StoreCannotKeepUp, true},
	}
	for _, tc := range cases {
		if got := waitsForLockless(tc.reason); got != tc.want {
			t.Errorf("waitsForLockless(%q) = %v, want %v", tc.reason, got, tc.want)
		}
	}
}

func TestEnsureVerdictError(t *testing.T) {
	cases := []struct {
		name     string
		verdict  Admission
		lockless int
		wantErr  error
		wantFail string
	}{
		{name: "admitted", verdict: Admission{}, lockless: 0},
		{name: "remembered failure even with lockless worker", verdict: Admission{Reason: playback.RememberedFailure, Text: "the last attempt failed: boom"}, lockless: 2, wantFail: "the last attempt failed: boom"},
		{name: "store slow even with lockless worker", verdict: Admission{Reason: playback.StoreCannotKeepUp, Text: "store slow"}, lockless: 1, wantFail: "store slow"},
		{name: "no worker without lockless", verdict: Admission{Reason: playback.NoWorkerRunning}, lockless: 0, wantErr: ErrNoWorker},
		{name: "no worker with lockless waits", verdict: Admission{Reason: playback.NoWorkerRunning}, lockless: 1},
		{name: "other version without lockless", verdict: Admission{Reason: playback.NoWorkerOfThisOutputVersion}, lockless: 0, wantErr: ErrOtherVersion},
		{name: "other version with lockless waits", verdict: Admission{Reason: playback.NoWorkerOfThisOutputVersion}, lockless: 1},
		{name: "busy without lockless", verdict: Admission{Reason: playback.NoWorkerWithFreeCores}, lockless: 0, wantErr: ErrBusy},
		{name: "too slow without lockless", verdict: Admission{Reason: playback.NoWorkerHoldsIt}, lockless: 0, wantErr: ErrBusy},
		{name: "busy with lockless waits", verdict: Admission{Reason: playback.NoWorkerWithFreeCores}, lockless: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ensureVerdictError(tc.verdict, tc.lockless)
			if tc.wantFail != "" {
				var failed FailedError
				if !errors.As(err, &failed) || failed.Reason != tc.wantFail {
					t.Fatalf("ensureVerdictError() = %v, want FailedError{%q}", err, tc.wantFail)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ensureVerdictError() = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
