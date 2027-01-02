//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// records is a JSON log the test reads back record by record.
type records struct{ logBuffer }

func (l *records) jsonLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(&l.logBuffer, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// with is every record of the message.
func (l *records) with(t *testing.T, message string) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(l.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("a log line is not JSON: %q: %v", line, err)
		}
		if record["msg"] == message {
			found = append(found, record)
		}
	}
	return found
}

// jobOf is a record's job id.
func jobOf(record map[string]any) int64 {
	id, _ := record["job"].(float64)
	return int64(id)
}

// A queued job names the stream replica that made it and no worker; the same job
// then logs active, naming the worker that holds it. Two jobs on that worker are
// told apart by their job.
func TestAJobLogsQueuedByItsReplicaThenActiveOnItsWorker(t *testing.T) {
	slow(t) // Each job runs as long as the film, so the two run together on the one worker.
	r := newRig(t, nil)
	logs := &records{}
	r.log = logs.jsonLogger()
	var worker string
	r.worker(t, func(w *Worker) { worker = w.ID })
	j := r.jobs(t)
	j.Log, j.Replica = r.log, "stream-one"

	for _, each := range []struct {
		psid    string
		segment int
	}{{psid(0), 0}, {psid(1), 15}} {
		if _, err := r.fetchAt(t, j, each.psid, each.segment, each.segment); err != nil {
			t.Fatalf("segment %d: %v", each.segment, err)
		}
	}
	queued := logs.with(t, "a conversion job was queued")
	if len(queued) != 2 {
		t.Fatalf("%d queued records, want one per job:\n%s", len(queued), logs.String())
	}
	started := map[int64]map[string]any{}
	for _, record := range logs.with(t, "transcode started") {
		started[jobOf(record)] = record
	}
	seen := map[int64]bool{}
	for _, record := range queued {
		job := jobOf(record)
		if job == 0 || seen[job] {
			t.Fatalf("queued record without a job of its own: %v", record)
		}
		seen[job] = true
		if record["replica"] != "stream-one" || record["state"] != "queued" || record["item"] != r.spec.Item || record["spec"] != r.hash {
			t.Errorf("queued record %v, want replica stream-one, state queued, item %s and spec %s", record, r.spec.Item, r.hash)
		}
		if _, named := record["worker"]; named {
			t.Errorf("queued record names a worker before any claimed the job: %v", record)
		}
		active, ok := started[job]
		if !ok {
			t.Fatalf("job %d logged queued and never active:\n%s", job, logs.String())
		}
		if active["worker"] != worker || active["state"] != "active" || active["item"] != r.spec.Item {
			t.Errorf("active record %v, want worker %s, state active and item %s", active, worker, r.spec.Item)
		}
	}

}

// A playback whose segment a job already being made covers joins that job: it
// logs the job it reuses, and no job is queued for it.
func TestAPlaybackThatJoinsAJobLogsTheJobItReuses(t *testing.T) {
	r := newRig(t, nil) // No worker: the job stays queued while the second playback asks.
	logs := &records{}
	j := r.jobs(t)
	j.Log, j.Replica = logs.jsonLogger(), "stream-two"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var jobs []int64
	for i := range 2 {
		if err := j.Watch(ctx, r.viewer(psid(i)), r.hash, 0); err != nil {
			t.Fatal(err)
		}
		id, _, err := j.ensure(ctx, r.spec, r.hash, psid(i), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, id)
	}
	if jobs[0] != jobs[1] {
		t.Fatalf("the second playback was given job %d, want the first's, %d", jobs[1], jobs[0])
	}
	if queued := logs.with(t, "a conversion job was queued"); len(queued) != 1 || queued[0]["playback"] != psid(0) {
		t.Errorf("queued records %v, want one, of the first playback", queued)
	}
	joined := logs.with(t, "a playback joined a conversion job")
	// The kind tells a picture's job from its sound's, which nothing else in the record does.
	sound := r.spec
	sound.AudioOnly, sound.AudioIndex, sound.AudioEncode = true, 1, "aac"
	if _, _, err := j.ensure(ctx, sound, sound.Hash(), psid(2), 0, 0); err != nil {
		t.Fatal(err)
	}
	queued := logs.with(t, "a conversion job was queued")
	if len(queued) != 2 || queued[0]["kind"] != "muxed" || queued[1]["kind"] != "audio" || joined[0]["kind"] != "muxed" {
		t.Errorf("queued records %v and joined %v, want the picture's muxed and the sound's audio", queued, joined)
	}
	if len(joined) != 1 || jobOf(joined[0]) != jobs[0] || joined[0]["playback"] != psid(1) || joined[0]["state"] != "queued" || joined[0]["replica"] != "stream-two" {
		t.Errorf("joined records %v, want one naming job %d, playback %s, state queued and replica stream-two", joined, jobs[0], psid(1))
	}
}

// A helper's queued record names its parent job and the worker that queued it,
// and its own job apart from the parent's.
func TestAHelperLogsItsParentJob(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", costFree, playback.OutputVersion)
	r.addNode(t, "b", costFree, playback.OutputVersion)
	spec, parent := r.viewedOn(t, "a")
	logs := &records{}
	w := &Worker{Pool: r.pool, ID: "a", Cores: costFree, Log: logs.jsonLogger()}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := w.insertHelper(ctx, claimed{ID: parent, Hash: spec.Hash(), Spec: spec}, 3, 12); err != nil {
		t.Fatal(err)
	}
	var helper int64
	if err := r.pool.QueryRow(ctx, "SELECT id FROM transcode_jobs WHERE helper").Scan(&helper); err != nil {
		t.Fatalf("no helper was queued: %v", err)
	}
	got := logs.with(t, "a helper conversion job was queued")
	if len(got) != 1 {
		t.Fatalf("%d helper records, want 1:\n%s", len(got), logs.String())
	}
	record := got[0]
	parentID, _ := record["parent"].(float64)
	if jobOf(record) != helper || int64(parentID) != parent || record["replica"] != "a" || record["state"] != "queued" || record["item"] != spec.Item {
		t.Errorf("helper record %v, want job %d, parent %d, replica a, state queued and item %s", record, helper, parent, spec.Item)
	}
	if _, named := record["worker"]; named {
		t.Errorf("a queued helper's record names a worker: %v", record)
	}
}
