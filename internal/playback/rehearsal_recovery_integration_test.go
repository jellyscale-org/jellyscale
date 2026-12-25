//go:build integration

package playback_test

import (
	"net/http"
	"testing"
)

func TestPlayTreatsUnconfirmedSlowStartupRehearsalAsBusy(t *testing.T) {
	deploy := started(t, map[string][]byte{"Steep Tide (2004).mp4": hdr4k(t, "pq", 2)},
		withOptions(rigOptions{workerCores: 4}))
	titleID := deploy.filmID("Steep Tide")

	// Unconfirmed slow startup rehearsal on a capable worker answers temporary machines-busy, never lasting machines-too-slow.
	// Set cores/start_cores explicitly so the test does not depend on host CPU count (on a 4-core runner, workerCores: 4 is not below the processors).
	deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4, start_cores = 4, class_cores = '{"live-tonemap-4k": 4, "rehearsal": 0.58, "rehearsal_unconfirmed": 1}'::jsonb WHERE roles = 'worker'`)
	got := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	wantRefused(t, "unconfirmed slow startup rehearsal", got, http.StatusServiceUnavailable, "machines-busy", "retry")
	if got.header.Get("Retry-After") == "" {
		t.Error("machines-busy from unconfirmed rehearsal omitted Retry-After")
	}
	deploy.wantLogged("a Play was refused", map[string]any{
		"title": titleID, "reason": "machines-busy",
		"cause": "a worker's slow start-up rehearsal has not been confirmed yet",
	})

	// Truly lacking cores refuses machines-too-slow immediately even if rehearsal is unconfirmed.
	deploy.sql(`UPDATE transcode_nodes SET cores = 2, slots = 2, start_cores = 2, class_cores = '{"live-tonemap-4k": 2, "rehearsal": 0.58, "rehearsal_unconfirmed": 1}'::jsonb WHERE roles = 'worker'`)
	got = deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	wantRefused(t, "worker lacking cores with unconfirmed rehearsal", got, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

	// Once confirmed still slow on a capable worker, Play refuses machines-too-slow.
	deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4, start_cores = 4, class_cores = '{"live-tonemap-4k": 4, "rehearsal": 0.58}'::jsonb WHERE roles = 'worker'`)
	got = deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	wantRefused(t, "confirmed slow rehearsal", got, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

	// Once settled fast (restriction cleared), Play admits the 4K HDR film.
	deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4, start_cores = 4, class_cores = '{"live-tonemap-4k": 4}'::jsonb WHERE roles = 'worker'`)
	deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
}
