package transcode

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/store"
)

// jobEndCause is a bounded vocabulary for the ended-jobs metric, and every
// branch of how a job ends names one of its causes.
func TestJobEndCauseNamesEveryOutcome(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name    string
		ctx     context.Context
		err     error
		result  string
		fault   string
		slow    string
		starved bool
		want    string
	}{
		{name: "completed", ctx: context.Background(), result: "done", want: "completed"},
		{name: "viewers left", ctx: context.Background(), err: errHelperLeft, result: resultHelperLeft, want: "viewers_left"},
		{name: "preempted prepare", ctx: context.Background(), err: context.Canceled, result: "interrupted", starved: true, want: "preempted"},
		{name: "store failure", ctx: context.Background(), err: fromStore("made", io.EOF), result: "failed", slow: "machine", want: "store"},
		{name: "store slow", ctx: context.Background(), err: errors.New("slow"), result: "failed", slow: "store", want: "store"},
		{name: "missing source is film", ctx: context.Background(), err: fromStore("films", store.ErrNotFound), result: "failed", fault: faultFilm, slow: "machine", want: "film"},
		{name: "missing source is not store", ctx: context.Background(), err: fromStore("made", store.ErrNotFound), result: "failed", slow: "store", want: "other"},
		{name: "database away", ctx: context.Background(), err: fromPool(io.EOF), result: "interrupted", slow: "machine", want: "database"},
		{name: "database deadlock", ctx: context.Background(), err: fromPool(&pgconn.PgError{Code: "40P01"}), result: "interrupted", slow: "machine", want: "database"},
		{name: "database serialization", ctx: context.Background(), err: fromPool(&pgconn.PgError{Code: "40001"}), result: "interrupted", slow: "machine", want: "database"},
		{name: "interrupted", ctx: context.Background(), err: errInterrupted, result: "interrupted", slow: "machine", want: "interrupted"},
		{name: "interrupted through store", ctx: context.Background(), err: fromStore("made", errInterrupted), result: "interrupted", slow: "store", want: "interrupted"},
		{name: "stopped", ctx: context.Background(), err: context.Canceled, result: "interrupted", slow: "machine", want: "stopped"},
		{name: "stopped deadline", ctx: context.Background(), err: context.DeadlineExceeded, result: "interrupted", slow: "machine", want: "stopped"},
		{name: "shutdown while store in flight", ctx: cancelled, err: fromStore("made", context.Canceled), result: "interrupted", slow: "store", want: "stopped"},
		{name: "shutdown while store slow", ctx: cancelled, err: errors.New("slow"), result: "interrupted", slow: "store", want: "stopped"},
		{name: "worker fault", ctx: context.Background(), err: errors.New("worker"), result: "failed", fault: faultWorker, slow: "machine", want: "worker"},
		{name: "film fault", ctx: context.Background(), err: errors.New("film"), result: "failed", fault: faultFilm, slow: "machine", want: "film"},
		{name: "other", ctx: context.Background(), err: errors.New("other"), result: "failed", slow: "machine", want: "other"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := jobEndCause(c.ctx, c.err, c.result, c.fault, c.slow, c.starved)
			if got != c.want {
				t.Errorf("jobEndCause = %q, want %q", got, c.want)
			}
		})
	}
}
