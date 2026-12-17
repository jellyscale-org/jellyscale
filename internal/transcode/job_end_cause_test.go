package transcode

import (
	"context"
	"errors"
	"io"
	"testing"
)

// jobEndCause is a bounded vocabulary for the ended-jobs metric, and every
// branch of how a job ends names one of its causes.
func TestJobEndCauseNamesEveryOutcome(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		result  string
		fault   string
		slow    string
		starved bool
		want    string
	}{
		{"completed", nil, "done", "", "", false, "completed"},
		{"viewers left", errHelperLeft, resultHelperLeft, "", "", false, "viewers_left"},
		{"preempted prepare", context.Canceled, "interrupted", "", "", true, "preempted"},
		{"store failure", fromStore("made", io.EOF), "failed", "", "machine", false, "store"},
		{"store slow", errors.New("slow"), "failed", "", "store", false, "store"},
		{"database away", fromPool(io.EOF), "interrupted", "", "machine", false, "database"},
		{"interrupted", errInterrupted, "interrupted", "", "machine", false, "interrupted"},
		{"stopped", context.Canceled, "interrupted", "", "machine", false, "stopped"},
		{"worker fault", errors.New("worker"), "failed", faultWorker, "machine", false, "worker"},
		{"film fault", errors.New("film"), "failed", faultFilm, "machine", false, "film"},
		{"other", errors.New("other"), "failed", "", "machine", false, "other"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := jobEndCause(context.Background(), c.err, c.result, c.fault, c.slow, c.starved)
			if got != c.want {
				t.Errorf("jobEndCause = %q, want %q", got, c.want)
			}
		})
	}
}
