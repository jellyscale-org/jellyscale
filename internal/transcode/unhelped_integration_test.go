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

// askForHelp suppresses no_room when another worker is running a live
// non-prepare job of the same spec inside the viewer's lead (parent,
// predecessor chunk, or chunk ahead). It still reports no_room when the other
// worker runs another spec, runs outside the lead, is behind the viewer, holds
// only an unclaimed reservation, or has an expired lease.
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
	r.exec(t, "UPDATE transcode_jobs SET start_segment = 4, next_segment = 6 WHERE id = $1", helper)
	if reason, err := w.askForHelp(t.Context(), host, true, 0, layout); err != nil || reason != "" {
		t.Fatalf("with partner helping inside lead: reason=%q err=%v, want empty", reason, err)
	}

	// Host on a later chunk (next=8) seeing partner finish predecessor chunk (start=4, next=6) inside the lead: not unhelped.
	if reason, err := w.askForHelp(t.Context(), host, true, 8, layout); err != nil || reason != "" {
		t.Fatalf("with partner on predecessor chunk inside lead: reason=%q err=%v, want empty", reason, err)
	}

	// From the slow helper's own side (with active parent on host inside the lead): not unhelped.
	hw := &Worker{ID: "partner", Pool: r.pool, Segments: r.segments, Cores: 4}
	helperClaimed := claimed{ID: helper, Hash: spec.Hash(), Spec: spec, Helper: true, Start: 4}
	if reason, err := hw.askForHelp(t.Context(), helperClaimed, true, 4, layout); err != nil || reason != "" {
		t.Fatalf("slow helper seeing active parent in lead: reason=%q err=%v, want empty", reason, err)
	}

	// Viewer sought ahead to segment 12 while partner is still behind at next=6: still no_room.
	r.exec(t, "UPDATE transcode_viewers SET segment = 12 WHERE spec_hash = $1", spec.Hash())
	r.exec(t, "UPDATE transcode_jobs SET start_segment = 12, next_segment = 12 WHERE id = $1", parent)
	if reason, err := w.askForHelp(t.Context(), claimed{ID: parent, Hash: spec.Hash(), Spec: spec, Start: 12}, true, 12, layout); err != nil || reason != "no_room" {
		t.Fatalf("with partner behind viewer at seg 12: reason=%q err=%v, want no_room", reason, err)
	}

	// Partner lease expired while another non-helper job occupies partner: still no_room.
	r.exec(t, "UPDATE transcode_viewers SET segment = 0 WHERE spec_hash = $1", spec.Hash())
	r.exec(t, "UPDATE transcode_jobs SET start_segment = 0, next_segment = 0 WHERE id = $1", parent)
	r.exec(t, "UPDATE transcode_jobs SET lease_expires_at = now() - interval '1 second' WHERE id = $1", helper)
	blocker = r.addJob(t, r.costSpec(t, "hdr4k"), "running", "partner", false, 0)
	if reason, err := w.askForHelp(t.Context(), host, true, 0, layout); err != nil || reason != "no_room" {
		t.Fatalf("with expired partner lease: reason=%q err=%v, want no_room", reason, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1", blocker)
}

// A shared pair claims its viewer job with sharedPair=true, eagerly queues the
// first helper on the partner before chunk 0 finishes (even with HelpBelow set
// far below real time so speed-based askForHelp never triggers), and
// immediately queues the next chunk upon finishing a chunk.
func TestSharedPairEagerHelperAndImmediateHandoff(t *testing.T) {
	slow(t)
	r := newRig(t, nil)
	spec := r.costSpec(t, "hdr4k")
	// HelpBelow=0.01 disables speed-based askForHelp, so both the first helper
	// and the post-chunk helper can only come from eager start and handoff.
	const pairCores = 3.06
	var wa, wb *Worker
	opts := func(into **Worker) func(*Worker) {
		return func(w *Worker) {
			*into = w
			w.Cores = pairCores
			w.ChunkSegments = 4
			w.Lead = 60 * time.Second
			w.Heartbeat = 30 * time.Second
			w.Lease = 90 * time.Second
			w.HelpBelow = 0.01
		}
	}
	r.worker(t, opts(&wa))
	r.worker(t, opts(&wb))
	j := r.jobs(t)
	psid := psid(0)
	if err := j.Watch(t.Context(), r.viewer(psid), spec.Hash(), 0); err != nil {
		t.Fatal(err)
	}
	jobID, _, err := j.ensure(t.Context(), spec, spec.Hash(), psid, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	var firstHelper int64
	within(t, time.Now().Add(30*time.Second), "eager first helper running on partner", func() bool {
		for _, h := range r.helpersOf(t, spec.Hash()) {
			if h.State == "running" && h.Start == 4 {
				firstHelper = h.ID
				return true
			}
		}
		return false
	})

	// Once chunk 0 finishes (done), the next free chunk ahead (start >= 8, since
	// the partner may already have continued into chunk 2) must be queued and
	// running via chunk-finish handoff.
	within(t, time.Now().Add(60*time.Second), "next chunk running after chunk 0 handoff", func() bool {
		primaryDone := r.state(t, jobID) == "done"
		for _, h := range r.helpersOf(t, spec.Hash()) {
			if primaryDone && h.ID != firstHelper && h.Start >= 8 && (h.State == "running" || h.State == "done") {
				return true
			}
		}
		return false
	})

	// Verify no false no_room warnings were counted on either worker.
	for _, w := range []*Worker{wa, wb} {
		for key, count := range w.unhelpedCounts() {
			if key.reason == "no_room" && count > 0 {
				t.Errorf("worker %s reported %d false no_room warnings", w.ID, count)
			}
		}
	}
}

// On a real HLS startup (Reserve + WatchFirst(-1) + place(-1, 0)),
// transcode_viewers.segment remains -1 when chunk 0 starts. The primary worker
// must still honor free=true in startHelper and eagerly queue chunk 1 on its
// partner without waiting for a media segment request or heartbeat.
func TestSharedPairEagerHelperOnReserveAndInitStartup(t *testing.T) {
	slow(t)
	r := newRig(t, nil)
	spec := r.costSpec(t, "hdr4k")
	const pairCores = 3.06
	var wa, wb *Worker
	opts := func(into **Worker) func(*Worker) {
		return func(w *Worker) {
			*into = w
			w.Cores = pairCores
			w.ChunkSegments = 4
			w.Lead = 60 * time.Second
			w.Heartbeat = 30 * time.Second
			w.Lease = 90 * time.Second
			w.HelpBelow = 0.01 // Speed-based askForHelp never triggers.
		}
	}
	r.worker(t, opts(&wa))
	r.worker(t, opts(&wb))
	j := r.jobs(t)
	viewer := Viewer{PlaySessionID: psid(0), UserID: r.user, DeviceID: "dev", Item: spec.Item}
	adm, err := j.Reserve(t.Context(), Reservation{
		Spec:     spec,
		Start:    0,
		Segments: 225,
		Viewer:   viewer,
		UserID:   r.user,
		DeviceID: "dev",
	}, nil)
	if err != nil || adm.Reason != "" || adm.How != AdmittedShared {
		t.Fatalf("Reserve: adm=%+v err=%v, want admitted shared", adm, err)
	}
	if _, _, err := j.WatchFirst(t.Context(), viewer, spec.Hash(), -1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := j.place(t.Context(), spec, spec.Hash(), playback.OutputVersion, viewer.PlaySessionID, -1, 0, false, false); err != nil {
		t.Fatal(err)
	}
	var seg int
	if err := r.pool.QueryRow(t.Context(), "SELECT segment FROM transcode_viewers WHERE spec_hash = $1 AND play_session_id = $2", spec.Hash(), viewer.PlaySessionID).Scan(&seg); err != nil {
		t.Fatal(err)
	}
	if seg != -1 {
		t.Fatalf("transcode_viewers.segment = %d, want -1 after Reserve + init.mp4 flow", seg)
	}

	within(t, time.Now().Add(30*time.Second), "eager first helper running with viewer segment = -1", func() bool {
		for _, h := range r.helpersOf(t, spec.Hash()) {
			if h.State == "running" && h.Start == 4 {
				return true
			}
		}
		return false
	})

	for _, w := range []*Worker{wa, wb} {
		for key, count := range w.unhelpedCounts() {
			if key.reason == "no_room" && count > 0 {
				t.Errorf("worker %s reported %d false no_room warnings", w.ID, count)
			}
		}
	}
}

// Post-chunk handoff scans from next/size so an unowned partial chunk left by a
// drained or cancelled partner is filled immediately, while an active chunk is
// still skipped via takenChunks.
func TestStartHelperFromFillsUnownedPartialChunk(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", 3.06, playback.OutputVersion)
	r.addNode(t, "b", 3.06, playback.OutputVersion)
	spec, parent := r.running(t, "hdr4k", "a")
	r.watchedBy(t, spec, "dev")
	r.exec(t, "UPDATE transcode_viewers SET segment = 0 WHERE spec_hash = $1", spec.Hash())
	r.exec(t, "UPDATE transcode_jobs SET state = 'done', next_segment = 4, ended_at = now() WHERE id = $1", parent)
	// Partner cancelled mid-chunk after storing segment 4.
	cancelled := r.addJob(t, spec, "cancelled", "b", true, 0)
	r.exec(t, "UPDATE transcode_jobs SET start_segment = 4, next_segment = 5, ended_at = now() WHERE id = $1", cancelled)
	if err := r.segments.Put(t.Context(), pieceKey(spec.Hash(), 0, 4), bytes.NewReader([]byte("seg4"))); err != nil {
		t.Fatal(err)
	}
	w := &Worker{ID: "a", Pool: r.pool, Segments: r.segments, Cores: 3.06, ChunkSegments: 4, Lead: 60 * time.Second}
	layout := playback.EncodedLayout(900_000_000)
	job := claimed{ID: parent, Hash: spec.Hash(), Spec: spec}
	if _, _, _, err := w.startHelperFrom(t.Context(), job, 4, 4/4, layout); err != nil {
		t.Fatal(err)
	}
	var start int
	if err := r.pool.QueryRow(t.Context(), "SELECT start_segment FROM transcode_jobs WHERE spec_hash = $1 AND helper AND state = 'queued'", spec.Hash()).Scan(&start); err != nil {
		t.Fatalf("expected queued helper to fill partial chunk 1: %v", err)
	}
	if start != 5 {
		t.Fatalf("partial-chunk helper start_segment = %d, want 5", start)
	}

	// Now mark chunk 1 active on b: scanning from next/size skips chunk 1 and queues chunk 2 (start=8).
	r.exec(t, "DELETE FROM transcode_jobs WHERE spec_hash = $1 AND helper AND state = 'queued'", spec.Hash())
	active := r.addJob(t, spec, "running", "b", true, 0)
	r.exec(t, "UPDATE transcode_jobs SET start_segment = 4, next_segment = 5 WHERE id = $1", active)
	if _, _, _, err := w.startHelperFrom(t.Context(), job, 4, 4/4, layout); err != nil {
		t.Fatal(err)
	}
	if err := r.pool.QueryRow(t.Context(), "SELECT start_segment FROM transcode_jobs WHERE spec_hash = $1 AND helper AND state = 'queued'", spec.Hash()).Scan(&start); err != nil {
		t.Fatalf("expected queued helper for chunk 2: %v", err)
	}
	if start != 8 {
		t.Fatalf("next-chunk helper start_segment = %d, want 8", start)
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
// price (not Play's restart GPU price), so an already-admitted playback is not
// denied an early start when its partner is busy or when a lone rehearsed
// worker can take the start price.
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

// Promoting a start=0 shared GPU 4K play whose partner runs a preemptible
// helper must judge preemption at the restart GPU rehearsal price: otherwise
// preemptHelpers thinks host a fits solo at the from-start price, skips
// cancelling b's helper, and leaves cautiousClaim without a partner.
func TestPreemptHelpersUsesRestartRehearsalPriceOnSharedGPUPair(t *testing.T) {
	r := newRig(t, nil)
	spec := gpuHDRSpec(t, r)
	other := r.costSpec(t, "hdr1080")
	r.addNode(t, "a", 2.569, playback.OutputVersion)
	r.addNode(t, "b", 3.411, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 2.635, gpu_decode_profiles = '{hevc10}',
		class_cores = '{"rehearsal": 0.735}'::jsonb WHERE id = 'a'`)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.476, gpu_decode_profiles = '{hevc10}',
		class_cores = '{"rehearsal": 0.730}'::jsonb WHERE id = 'b'`)

	// Partner b runs a preemptible 2.0-core helper leaving 3.476 - 2.0 = 1.476
	// free (< 0.65 * 2.628 = 1.7082 host share and < 0.65 * 3.276 = 2.1294
	// partner share).
	helperID := r.addJob(t, other, "running", "b", true, 4)
	r.watchedBy(t, spec, "dev")
	tx, err := r.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context()) //nolint:errcheck
	nodes, jobs, err := readCapacity(t.Context(), tx, capQuery{Filter: "true", Queue: queueTimeout, Reserve: reserveTimeout, OutputVersion: playback.OutputVersion})
	if err != nil {
		t.Fatal(err)
	}
	job, err := capOf(spec)
	if err != nil {
		t.Fatal(err)
	}
	preempted, err := preemptHelpers(t.Context(), tx, nodes, jobs, job, false)
	if err != nil {
		t.Fatalf("preemptHelpers: %v", err)
	}
	if !preempted {
		t.Fatal("preemptHelpers = false, want true to free partner b for shared GPU 4K play")
	}
	var state string
	if err := tx.QueryRow(t.Context(), "SELECT state FROM transcode_jobs WHERE id = $1", helperID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" {
		t.Fatalf("partner helper state = %q, want cancelled", state)
	}
}
