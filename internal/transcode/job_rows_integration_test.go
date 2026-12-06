//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"
)

// A finished job's row goes a day after the job ended, however long before that it was made: a long film's job
// that ended an hour ago keeps its row, which says what it stored. A row cancelled before cancelling said when goes by
// when it was made.
func TestAFinishedJobsRowGoesADayAfterItEnded(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	rows := map[string]struct {
		state       string
		made, ended time.Duration // How long ago; an ending of 0 is none recorded.
		kept        bool
	}{
		"made three days ago, ended an hour ago":           {"done", 72 * time.Hour, time.Hour, true},
		"made two days ago, ended 25 hours ago":            {"done", 48 * time.Hour, 25 * time.Hour, false},
		"failed 25 hours ago":                              {"failed", 26 * time.Hour, 25 * time.Hour, false},
		"cancelled with no ending, made two days ago":      {"cancelled", 48 * time.Hour, 0, false},
		"cancelled with no ending, made an hour ago":       {"cancelled", time.Hour, 0, true},
		"cancelled an hour ago, made two days ago":         {"cancelled", 48 * time.Hour, time.Hour, true},
		"queued two days ago, which the sweep cancels now": {"queued", 48 * time.Hour, 0, true},
	}
	ids := map[string]int64{}
	for name, row := range rows {
		id := r.addJob(t, r.costSpec(t, "sdr1080"), row.state, "", false, row.made)
		if row.ended > 0 {
			if _, err := r.pool.Exec(ctx, "UPDATE transcode_jobs SET ended_at = now() - make_interval(secs => $2) WHERE id = $1", id, row.ended.Seconds()); err != nil {
				t.Fatal(err)
			}
		}
		ids[name] = id
	}
	if err := (&Worker{Pool: r.pool}).sweep(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	for name, row := range rows {
		kept := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE id = $1", ids[name]) == 1
		if kept != row.kept {
			t.Errorf("%s: row kept %v, want %v", name, kept, row.kept)
		}
	}
}
