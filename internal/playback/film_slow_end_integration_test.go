//go:build integration

package playback_test

import (
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A playback ended because its film could not be read fast enough says so to the operator, in its lines and counters,
// and holds nothing against the workers: the film is played again at once.
func TestAPlaybackEndedForASlowFilmNamesTheFilmAndIsPlayedAgain(t *testing.T) {
	deploy := started(t, map[string][]byte{"Slow Reel (2004).mp4": hdr360(t, "navy", 80)},
		withMetrics(),
		withOptions(rigOptions{workerCores: 1.65, ffmpegRate: "0.8"}))
	deploy.anotherWorker(workerOptions{cores: 1.65, ffmpegRate: "0.8"})
	request := map[string]any{"titleId": deploy.filmID("Slow Reel"), "device": mp4Browser()}
	playing := deploy.playedConverted(request)
	// What a worker finds of its film's reads is its own check's matter; here every job of this database says the film
	// holds it, on each write of its row.
	deploy.sql(`CREATE FUNCTION held_by_film() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.slow_cause := 'film'; RETURN NEW; END $$`)
	deploy.sql(`CREATE TRIGGER held_by_film BEFORE INSERT OR UPDATE ON transcode_jobs FOR EACH ROW EXECUTE FUNCTION held_by_film()`)
	deploy.sql(`UPDATE transcode_jobs SET slow_cause = 'film'`)
	deploy.waitForSegments(playing, deploy.segmentNames(playing), 3)
	streamStart := *playing.StreamStartMs
	deploy.reportedLive(playing.ID, streamStart)
	resume := deploy.stopMaking()

	// Under a piece is made ahead of the viewer after a minute with nothing made.
	end := streamStart + deploy.madeMsOf(playing.ID) - 2_000
	deploy.sql(`UPDATE playbacks SET position_ms = $2, reported_position_ms = $2, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID, end)
	deploy.stillLive(playing.ID, end)
	deploy.ageSpan(playing.ID)
	wantRefused(t, "the report that ends the playback", deploy.report(deploy.credential, playing.ID, end),
		http.StatusGone, "conversion-stopped", "play-again")
	resume()

	servertest.WaitUntil(t, "the warning that names the film", func() bool {
		return deploy.countLog("a conversion fell behind real time because the film could not be read fast enough and its playback ended") == 1
	})
	deploy.wantFix(deploy.wantLogged("a playback ended mid-film", map[string]any{"playback": playing.ID,
		"reason": "conversion-stopped", "cause": "the conversion fell behind real time: the film could not be read fast enough"}))
	if cause := deploy.slowCauseOf(); cause != "film" {
		t.Errorf("spec_generations.slow_cause = %q, want film", cause)
	}
	served := deploy.apiMetrics()
	for _, name := range []string{
		`jellyscale_playback_fall_behind_total{app="android-mobile",cause="film"}`,
		`jellyscale_playback_ended_total{app="android-mobile",cause="fell_behind_film",reason="conversion-stopped"}`,
	} {
		if got := series(t, served, name); got != 1 {
			t.Errorf("%s = %v, want 1", name, got)
		}
	}
	servertest.WaitUntil(t, "the ended playback's jobs to finish stopping", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
	})
	deploy.playedConverted(request) // Not refused as the pair that was too slow.
}
