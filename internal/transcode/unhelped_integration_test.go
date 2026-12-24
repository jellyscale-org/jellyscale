//go:build integration

package transcode

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A running re-encode under 1.2 times real time that gets no helper says why once per job and reason,
// never once per heartbeat (141 to 304 refusals per play were seen), logs it and counts it on /metrics once, with the
// reason and the capacity's source as its only labels (capacity="assumed", "learned" or "ceiling", and a
// worker that counts its processors says in the line that its capacity is assumed and names worker.cores). A job at 1.2 times real time or more logs and counts nothing. Names the build adds: the log
// message "slow job gets no helper" with the attribute reason, and jellyscale_transcode_unhelped_jobs_total{reason}
// with the reasons lone_worker, helpers_off and no_room (a job that is not cut into chunks, an HEVC or AV1 fallback,
// is the fourth, not_chunked: the process-level check of docs/transcoding.md's measurements covers it).
//
// The rig's heartbeat is 200 ms, which gives a job many more beats than production's 3 seconds in the same time: a
// count of one over so many beats shows a rule that is once per job and not once per beat, and a production heartbeat
// could only give fewer.

type jobLogs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *jobLogs) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *jobLogs) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestASlowJobThatGetsNoHelperSaysWhyOncePerJobAndReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string // "" says nothing is logged or counted.
		source string // "ceiling" (worker.cores holds it below its processors) unless the worker declares nothing.
		setup  func(r *rig, w *Worker)
	}{
		{"a lone worker", "lone_worker", "ceiling", func(r *rig, w *Worker) {}},
		{"transcodeHelpers off", "helpers_off", "ceiling", func(r *rig, w *Worker) { w.NoHelpers = true }},
		{"no worker with the helper's cost free", "no_room", "ceiling", func(r *rig, w *Worker) {
			r.addNode(t, "other", 0.1, playback.OutputVersion) // A live worker that has not the 0.8 a helper costs.
		}},
		// Nothing declared, neither cores nor slots (the rig gives every worker Slots: 2, which is a declaration): the processors
		// at the reference speed are its capacity, and the line says it is assumed.
		{"a lone worker that declared nothing", "lone_worker", "assumed", func(r *rig, w *Worker) { w.Cores, w.Slots = 0, 0 }},
		{"transcodeHelpers off on a worker that declared nothing", "helpers_off", "assumed", func(r *rig, w *Worker) { w.Cores, w.Slots, w.NoHelpers = 0, 0, true }},
		{"a job at 1.2 times real time or more", "", "ceiling", func(r *rig, w *Worker) { w.HelpBelow = 0.05 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slow(t) // Real time: the job is under 1.2x.
			r := newRig(t, nil)
			var logs jobLogs
			var w *Worker
			r.worker(t, func(worker *Worker) {
				w, worker.Cores, worker.Idle = worker, 1, 30*time.Second
				worker.Log = slog.New(slog.NewTextHandler(&logs, nil))
				tc.setup(r, worker)
			})
			j := r.jobs(t)
			if _, err := r.fetch(t, j, psid(0), 0); err != nil {
				t.Fatal(err)
			}
			stop := r.keepWatching(t, j, psid(0))
			defer stop()
			waitFor(t, "the job's speed to show", 40*time.Second, func() bool {
				return value(scrape(t, w), `jellyscale_transcode_job_speed_ratio{job="`+r.jobID(t)+`",kind="reencode"}`) > 0
			})
			time.Sleep(8 * time.Second) // Dozens of heartbeats.
			var lines []string
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "slow job gets no helper") {
					lines = append(lines, line)
				}
			}
			text := scrape(t, w)
			counted := 0.0
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, "jellyscale_transcode_unhelped_jobs_total{") {
					counted += value(line+"\n", strings.Fields(line)[0])
					if tc.reason != "" && !hasLabels(line, "reason", tc.reason, "capacity", tc.source) {
						t.Errorf("a series other than reason=%q capacity=%q (the only labels): %s", tc.reason, tc.source, line)
					}
				}
			}
			if tc.reason == "" {
				if len(lines) != 0 || counted != 0 {
					t.Errorf("a job that needs no help logged %d lines and counted %v: %v", len(lines), counted, lines)
				}
				return
			}
			if len(lines) != 1 || !strings.Contains(lines[0], tc.reason) {
				t.Errorf("%d log lines, want one naming %s: %v", len(lines), tc.reason, lines)
			}
			if got := value(text, `jellyscale_transcode_unhelped_jobs_total{capacity="`+tc.source+`",reason="`+tc.reason+`"}`); got != 1 {
				t.Errorf("the counter for %s, %s, is %v, want 1", tc.reason, tc.source, got)
			}
			// What an operator reads: a worker that counts its processors says its capacity is assumed and which setting to use;
			// one held by a ceiling does not say it is assumed.
			assumed := strings.Contains(lines[0], "assumed") && strings.Contains(lines[0], "worker.cores")
			if tc.source == "assumed" && !assumed {
				t.Errorf("the line of a worker that declared nothing does not say its capacity is assumed and name worker.cores: %s", lines[0])
			}
			if tc.source == "ceiling" && strings.Contains(lines[0], "assumed") {
				t.Errorf("the line of a worker held by its ceiling says it is assumed: %s", lines[0])
			}
		})
	}
}

// hasLabels says whether the exposition line has exactly the labels given as name, value pairs, in any order.
func hasLabels(line string, pairs ...string) bool {
	open, end := strings.Index(line, "{"), strings.Index(line, "}")
	if open < 0 || end < open {
		return false
	}
	have := strings.Split(line[open+1:end], ",")
	if len(have) != len(pairs)/2 {
		return false
	}
	for i := 0; i < len(pairs); i += 2 {
		found := false
		for _, h := range have {
			found = found || h == pairs[i]+`="`+pairs[i+1]+`"`
		}
		if !found {
			return false
		}
	}
	return true
}

// askForHelp suppresses no_room only when another worker is running a helper
// of the same spec inside this job's lead. It still reports no_room when the
// other worker runs another spec, runs outside the lead, or holds only an
// unclaimed reservation or a helper's own parent.
func TestASlowJobWithALivePartnerIsNotReportedAsUnhelped(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "host", 4, playback.OutputVersion)
	r.addNode(t, "partner", 4, playback.OutputVersion)
	spec, parent := r.running(t, "hdr4k", "host")
	r.watchedBy(t, spec, "device")
	r.exec(t, "UPDATE transcode_viewers SET segment = 0 WHERE spec_hash = $1", spec.Hash())
	w := &Worker{ID: "host", Pool: r.pool, Segments: r.segments, Cores: 4}
	host := claimed{ID: parent, Hash: spec.Hash(), Spec: spec}
	layout := playback.EncodedLayout(900_000_000)

	// Partner busy on another spec: no_room is real.
	_, busy := r.running(t, "hdr4k", "partner")
	if reason, err := w.askForHelp(t.Context(), host, true, 0, layout); err != nil || reason != "no_room" {
		t.Fatalf("with partner busy on another spec: reason=%q err=%v, want no_room", reason, err)
	}

	// Partner running a helper far outside this job's lead (200 segs away),
	// with another non-helper job blocking displacement: still no_room.
	r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1", busy)
	far := r.addJob(t, spec, "running", "partner", true, 0)
	r.exec(t, "UPDATE transcode_jobs SET start_segment = 200, next_segment = 200 WHERE id = $1", far)
	blocker := r.addJob(t, r.costSpec(t, "hdr4k"), "running", "partner", false, 0)
	if reason, err := w.askForHelp(t.Context(), host, true, 0, layout); err != nil || reason != "no_room" {
		t.Fatalf("with helper outside lead: reason=%q err=%v, want no_room", reason, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = ANY($1)", []int64{far, blocker})

	// Partner holding an unclaimed queued reservation on this spec: still no_room.
	busy = r.addJob(t, r.costSpec(t, "hdr4k"), "running", "partner", false, 0)
	reserved := r.addJob(t, spec, "queued", "", false, 0)
	if reason, err := w.askForHelp(t.Context(), host, true, 0, layout); err != nil || reason != "no_room" {
		t.Fatalf("with unclaimed reservation on this spec: reason=%q err=%v, want no_room", reason, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = ANY($1)", []int64{busy, reserved})

	// Partner running a live helper inside this job's lead: not unhelped.
	helper := r.addJob(t, spec, "running", "partner", true, 0)
	r.exec(t, "UPDATE transcode_jobs SET start_segment = 4, next_segment = 4 WHERE id = $1", helper)
	if reason, err := w.askForHelp(t.Context(), host, true, 0, layout); err != nil || reason != "" {
		t.Fatalf("with partner helping inside lead: reason=%q err=%v, want empty", reason, err)
	}

	// From the slow helper's own side (with only the parent on host): still no_room.
	hw := &Worker{ID: "partner", Pool: r.pool, Segments: r.segments, Cores: 4}
	helperClaimed := claimed{ID: helper, Hash: spec.Hash(), Spec: spec, Helper: true, Start: 4}
	if reason, err := hw.askForHelp(t.Context(), helperClaimed, true, 4, layout); err != nil || reason != "no_room" {
		t.Fatalf("slow helper seeing only its parent: reason=%q err=%v, want no_room", reason, err)
	}
}

// A from-start Play admitted shared on two GPU workers rehearsed above the
// restart share threshold (0.62 -> 0.68x at restart price) gets its helper
// queued; workers below it (0.59 -> 0.648x) are refused at Play up front.
func TestAnAdmittedSharedGPUPairGetsItsHelperQueued(t *testing.T) {
	r := newRig(t, nil)
	spec := gpuHDRSpec(t, r)
	r.addNode(t, "a", 4, playback.OutputVersion)
	r.addNode(t, "b", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, gpu_decode_profiles = '{hevc10}',
		class_cores = '{"rehearsal": 0.59}'::jsonb`)

	j := r.jobs(t)
	refused, err := j.Reserve(t.Context(), Reservation{
		Spec:     spec,
		Start:    0,
		Segments: 225,
		Viewer:   Viewer{PlaySessionID: "ps-refused", UserID: r.user, DeviceID: "dev", Item: spec.Item},
		UserID:   r.user,
		DeviceID: "dev",
	}, nil)
	if err != nil || refused.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("expected Play from start on 0.59 GPU pair to be refused %s, got %+v err=%v", playback.NoWorkerHoldsIt, refused, err)
	}

	r.exec(t, `UPDATE transcode_nodes SET class_cores = '{"rehearsal": 0.62}'::jsonb`)
	admission, err := j.Reserve(t.Context(), Reservation{
		Spec:     spec,
		Start:    0,
		Segments: 225,
		Viewer:   Viewer{PlaySessionID: "ps-ok", UserID: r.user, DeviceID: "dev", Item: spec.Item},
		UserID:   r.user,
		DeviceID: "dev",
	}, nil)
	if err != nil || admission.Reason != "" || admission.How != AdmittedShared {
		t.Fatalf("expected shared admission on 0.62 GPU pair (GPUCost=%v RestartGPUCost=%v), got %+v err=%v",
			spec.GPUCost(spec.GPUDecode), spec.RestartGPUCost(spec.GPUDecode), admission, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'running', worker = 'a', reserved = false, lease_expires_at = now() + interval '30 seconds' WHERE id = $1", admission.JobID)
	r.exec(t, "UPDATE transcode_viewers SET segment = 0 WHERE spec_hash = $1", spec.Hash())
	w := &Worker{ID: "a", Pool: r.pool, Segments: r.segments, Cores: 4}
	reason, err := w.askForHelp(t.Context(), claimed{ID: admission.JobID, Hash: spec.Hash(), Spec: spec}, true, 0, playback.EncodedLayout(900_000_000))
	if err != nil || reason != "" {
		t.Fatalf("askForHelp on admitted shared pair: reason=%q err=%v, want helper queued", reason, err)
	}
	var helpers int
	if err := r.pool.QueryRow(t.Context(), "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND helper AND state = 'queued'", spec.Hash()).Scan(&helpers); err != nil {
		t.Fatal(err)
	}
	if helpers != 1 {
		t.Fatalf("queued helpers = %d, want 1", helpers)
	}
}

// KeepAhead's early start checks tone-map rehearsals at the from-start GPU
// price (matching preemption and claim), not Play's restart GPU price, so an
// already-admitted playback is not denied an early start when its partner is
// busy or when a lone rehearsed worker can take the start price.
func TestEarlyStartUsesFromStartRehearsalPrice(t *testing.T) {
	t.Run("two workers with partner busy", func(t *testing.T) {
		r := newRig(t, nil)
		spec := gpuHDRSpec(t, r)
		r.addNode(t, "a", 3.344, playback.OutputVersion)
		r.addNode(t, "b", 3.031, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.344, gpu_decode_profiles = '{hevc10}',
			class_cores = '{"rehearsal": 0.739}'::jsonb WHERE id = 'a'`)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.031, gpu_decode_profiles = '{hevc10}',
			class_cores = '{"rehearsal": 0.805}'::jsonb WHERE id = 'b'`)

		psid := r.watchedBy(t, spec, "dev")
		r.addJob(t, r.costSpec(t, "hdr4k"), "running", "b", false, 0)
		j := r.jobs(t)
		id, created, _, err := j.ensureVersion(t.Context(), spec, spec.Hash(), playback.OutputVersion, psid, 200, 200, true)
		if err != nil || !created || id == 0 {
			t.Fatalf("early start with busy partner: id=%d created=%v err=%v, want queued", id, created, err)
		}
	})

	t.Run("one idle rehearsed worker", func(t *testing.T) {
		r := newRig(t, nil)
		spec := gpuHDRSpec(t, r)
		r.addNode(t, "a", 3.344, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.344, gpu_decode_profiles = '{hevc10}',
			class_cores = '{"rehearsal": 0.739}'::jsonb WHERE id = 'a'`)

		psid := r.watchedBy(t, spec, "dev")
		j := r.jobs(t)
		// Play itself still refuses the lone worker at the restart price.
		if refused, err := j.LookAt(t.Context(), spec, 200, r.user, "dev"); err != nil || refused.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("LookAt on lone 0.739 worker: %+v err=%v, want %s", refused, err, playback.NoWorkerHoldsIt)
		}
		id, created, _, err := j.ensureVersion(t.Context(), spec, spec.Hash(), playback.OutputVersion, psid, 200, 200, true)
		if err != nil || !created || id == 0 {
			t.Fatalf("early start on lone 0.739 worker: id=%d created=%v err=%v, want queued", id, created, err)
		}
	})
}
