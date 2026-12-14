//go:build integration

package playback_test

import (
	"net/http"
	"testing"

	"jellyscale/internal/spec"
)

// A Play whose conversion has no placement waits for capacity known to be
// joining, then answers machines-busy with Retry-After rather than starting a
// playback a later report would end. With no join the truth is
// cannot-convert-now; when the worker publishes its capacity the same Play
// starts. The refused Play leaves nothing behind.
func TestAPlayAnswersRetryAfterWhileCapacityIsJoining(t *testing.T) {
	deploy := started(t, map[string][]byte{"Joining Tide (2004).mkv": surround(t, ".mkv", "maroon", 6)})
	request := map[string]any{"titleId": deploy.filmID("Joining Tide"), "device": mp4Browser()}
	deploy.worker.Terminate()
	deploy.waitForNoWorker()

	wantRefused(t, "no worker and no capacity joining", deploy.play(deploy.credential, request),
		http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	// A worker that has registered but has not published its capacity is a real
	// join in progress, and the only capacity of this output version in sight.
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)
	joining := deploy.play(deploy.credential, request)
	wantRefused(t, "capacity joining", joining, http.StatusServiceUnavailable, "machines-busy", "retry")
	if got := joining.header.Get("Retry-After"); got == "" {
		t.Errorf("a Play refused while capacity joins has no Retry-After")
	}
	if playbacks := deploy.count(`SELECT count(*) FROM playbacks`); playbacks != 0 {
		t.Errorf("%d playbacks were started by a refused Play, want none", playbacks)
	}
	if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Errorf("%d jobs were started for a refused Play, want none", jobs)
	}

	// The join resolves into usable capacity: Play is admitted, not doomed.
	deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4 WHERE id = 'joining'`)
	deploy.playedConverted(request)
}
