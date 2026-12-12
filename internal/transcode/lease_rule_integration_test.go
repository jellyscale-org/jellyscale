//go:build integration

package transcode

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// One rule holds every kind of job: a renewal that reaches Postgres while the
// lease has not lapsed on its clock keeps the job, however little of the lease
// is left, and one that reaches it after the lease lapsed keeps none, which is
// then free for any worker to take.
func TestARenewalInsideTheLeaseKeepsEveryKindOfJobAndOneAfterItLapsesKeepsNone(t *testing.T) {
	for _, c := range []struct {
		name  string
		lease string // When the lease ends, from Postgres's now.
		kept  bool
	}{
		{"inside the lease", "now() + interval '200 milliseconds'", true},
		{"after the lease lapsed", "now() - interval '1 millisecond'", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			ctx := context.Background()
			w := &Worker{ID: "renewing", Pool: r.pool, Log: r.log, Lease: 10 * time.Second}
			r.exec(t, "INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles) VALUES (1099511627776, 1099511627776, $1, 'worker')", w.ID)
			var transcodeJob int64
			if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version)
				VALUES ('h', '{}', 'o', 0, 0, 'running', $1, `+c.lease+`, `+strconv.Itoa(playback.OutputVersion)+`) RETURNING id`, w.ID).Scan(&transcodeJob); err != nil {
				t.Fatal(err)
			}
			kinds := []string{"track", "fonts", "sup", "chapters", "images"}
			var subtitleJobs []*leasedJob
			for _, kind := range kinds {
				r.exec(t, `INSERT INTO subtitle_jobs (key, item_id, source_id, idx, kind, state, worker, attempts, lease_expires_at)
					VALUES ($1, 'an-item', 'a-source', 2, $1, 'running', $2, 1, `+c.lease+`)`, kind, w.ID)
				subtitleJobs = append(subtitleJobs, &leasedJob{id: leaseID{key: kind}})
			}
			k := &leaseKeeper{w: w}
			renewed, err := k.renewTranscodes(ctx, r.pool, []*leasedJob{{id: leaseID{id: transcodeJob}}}, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, got := renewed[leaseID{id: transcodeJob}]; got != c.kept {
				t.Errorf("the transcode job was kept: %v, want %v", got, c.kept)
			}
			kept, err := k.renewSubtitles(ctx, r.pool, subtitleJobs, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range kinds {
				if got := kept[leaseID{key: kind}]; got != c.kept {
					t.Errorf("the %s job was kept: %v, want %v", kind, got, c.kept)
				}
			}
			// A kept job's lease runs a whole lease from the renewal; a lapsed one's is left lapsed.
			want := 0
			if c.kept {
				want = 1 + len(kinds)
			}
			held := r.count(t, `SELECT (SELECT count(*) FROM transcode_jobs WHERE lease_expires_at > now() + interval '9 seconds')
				+ (SELECT count(*) FROM subtitle_jobs WHERE lease_expires_at > now() + interval '9 seconds')`)
			if held != want {
				t.Errorf("%d jobs hold a renewed lease, want %d", held, want)
			}
		})
	}
}

// A worker's working folder is kept while its process lives, however long its
// jobs leave it untouched, as a job paused at its lead or waiting its turn does;
// once the process is gone another worker on the host removes it.
func TestAWorkersFolderStaysWhileItsProcessLivesAndIsReclaimedOnceItIsGone(t *testing.T) {
	segments := t.TempDir()
	r := newRig(t, store.NewPosix(segments))
	slowAt(t, "2")
	a := r.workerProcess(t, "worker-a", segments)
	if _, err := r.fetch(t, r.jobs(t), psid(0), 0); err != nil {
		t.Fatal(err)
	}
	jobs, _ := filepath.Glob(filepath.Join(r.scratch, "worker-*", "job-*"))
	if len(jobs) != 1 {
		t.Fatalf("%d job folders, want the running job's", len(jobs))
	}
	folder := filepath.Dir(jobs[0])
	// Frozen, it touches nothing; its folder is made to look an hour old.
	a.Process.Signal(syscall.SIGSTOP) //nolint:errcheck
	hourAgo := time.Now().Add(-time.Hour)
	for _, each := range []string{jobs[0], folder} {
		if err := os.Chtimes(each, hourAgo, hourAgo); err != nil {
			t.Fatal(err)
		}
	}
	other := &Worker{Scratch: r.scratch}
	other.clearScratch()
	if _, err := os.Stat(jobs[0]); err != nil {
		t.Fatalf("the job folder of a worker that lives was removed: %v", err)
	}
	a.Process.Kill() //nolint:errcheck
	waitFor(t, "the worker's process to end", 10*time.Second, func() bool {
		return syscall.Kill(a.Process.Pid, 0) != nil
	})
	other.clearScratch()
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatalf("the folder of a worker whose process ended is still there: %v", err)
	}
	own, err := other.workFolder()
	if _, statErr := os.Stat(own); err != nil || statErr != nil {
		t.Fatalf("the sweeping worker's own folder: %v, %v", err, statErr)
	}
}
