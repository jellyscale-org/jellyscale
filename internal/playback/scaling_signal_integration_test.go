//go:build integration

package playback_test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

// Two workers each paced at 0.8x real time make a film that a player taking it
// as fast as it is answered catches up with, so its ask is held at the piece not
// made yet, and the stream replica notes that on the playback. The query the
// autoscaler runs, as the kustomize component ships it, asks for one more worker
// only for a viewer who waits: a report found the film made spent and an ask of
// it was noted held in the last 15 s. A player that buffers ahead holds asks as
// well while film stays ahead of it, and a report may even warn then: that asks
// for nothing. The signal rises with the report that finds the film spent, with
// the playback live, and falls with its end.
func TestTheScalingSignalRisesForAViewerWhoWaitsBeforeItsPlaybackEnds(t *testing.T) {
	deploy := started(t, map[string][]byte{"Waiting Tide (2004).mp4": hdr360(t, "navy", 80)},
		withOptions(rigOptions{workerCores: 1.65, ffmpegRate: "0.8", segmentHold: playbacks.Hold}))
	deploy.anotherWorker(workerOptions{cores: 1.65, ffmpegRate: "0.8"})
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Waiting Tide"), "device": mp4Browser()})
	streamStart := *playing.StreamStartMs

	// The player is given the init piece and eight of film, then waits for the
	// ninth as the workers go on making it.
	taking := deploy.startPlayer(playing, deploy.segmentNames(playing))
	servertest.WaitUntil(t, "the player to be given the init piece and eight of film", func() bool {
		select {
		case err := <-taking.failed:
			t.Fatalf("the player: %v", err)
		default:
		}
		return taking.pieces.Load() >= 9
	})

	// Neither worker makes any more, so the player's ask is held. What was noted
	// before they stopped is forgotten, as is the span: the next report anchors it.
	resume := deploy.stopMaking()
	deploy.sql(`UPDATE playbacks SET held_at = NULL, made_ms = NULL, made_at = NULL WHERE id = $1::uuid`, playing.ID)
	servertest.WaitUntil(t, "an ask held after the workers stopped", func() bool {
		return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND held_at IS NOT NULL`, playing.ID) == 1
	})
	deploy.reportedLive(playing.ID, streamStart)
	servertest.WaitUntil(t, "an ask held after the anchoring report", func() bool { return deploy.heldSinceReport(playing.ID) })

	// The viewer is at the start of the film and eight pieces are made ahead of
	// them: a span's wait later the report warns that nothing more is made, and
	// the player goes on asking for the next piece. The viewer does not wait.
	deploy.sql(`UPDATE playbacks SET made_at = now() - interval '30 seconds' WHERE id = $1::uuid`, playing.ID)
	deploy.stillLive(playing.ID, streamStart)
	servertest.WaitUntil(t, "an ask held after the report that found film ahead", func() bool { return deploy.heldSinceReport(playing.ID) })
	if got := deploy.workersAskedFor(playing.ID); got != 0 {
		t.Errorf("a held ask beside film that stays ahead asks for %v workers, want none", got)
	}

	// A minute with nothing made leaves under a piece ahead of the viewer: the
	// report that finds it so leaves the playback live, and the player's ask is
	// held again after it.
	end := streamStart + deploy.madeMsOf(playing.ID) - 2_000
	deploy.sql(`UPDATE playbacks SET position_ms = $2, reported_position_ms = $2, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID, end)
	deploy.stillLive(playing.ID, end)
	servertest.WaitUntil(t, "an ask held after the report that found the film spent", func() bool { return deploy.heldSinceReport(playing.ID) })
	if got := deploy.workersAskedFor(playing.ID); got != 1 {
		t.Errorf("a viewer who waits for film that is not made asks for %v workers, want 1", got)
	}
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, playing.ID); got != 1 {
		t.Fatal("the playback had ended when the signal rose, want it live")
	}

	// The next report ends the playback, and with it the viewer's wait.
	deploy.ageSpan(playing.ID)
	wantRefused(t, "the report that ends the playback", deploy.report(deploy.credential, playing.ID, end),
		http.StatusGone, "conversion-stopped", "play-again")
	if got := deploy.workersAskedFor(playing.ID); got != 0 {
		t.Errorf("an ended playback asks for %v workers, want none", got)
	}
	resume()
}

// workersAskedFor is how many workers more the autoscaler's query asks for
// because of the playback: its answer less its answer with the playback left
// out. One statement reads both from a single snapshot and clock with no row
// locks, so concurrent live reports cannot race the check.
func (deploy *rig) workersAskedFor(playbackID string) float64 {
	deploy.t.Helper()
	query := autoscalingQuery(deploy.t)
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	ctx := context.Background()
	var viewDef string
	if err := conn.QueryRow(ctx, `SELECT pg_get_viewdef('worker_scale_demand'::regclass)`).Scan(&viewDef); err != nil {
		deploy.t.Fatalf("read worker_scale_demand definition: %v", err)
	}
	viewDef = strings.TrimSuffix(strings.TrimSpace(viewDef), ";")
	const head = "WITH worker_cores AS"
	if !strings.HasPrefix(viewDef, head) {
		deploy.t.Fatalf("worker_scale_demand definition starts %.40q, want %q", viewDef, head)
	}
	without := "WITH playbacks AS (SELECT * FROM public.playbacks WHERE id <> $1::uuid), worker_cores AS" + strings.TrimPrefix(viewDef, head)
	var with, left float64
	if err := conn.QueryRow(ctx, "SELECT ("+query+"), ("+without+")", playbackID).Scan(&with, &left); err != nil {
		deploy.t.Fatalf("the autoscaling query: %v", err)
	}
	return with - left
}

// autoscalingQuery is the query the kustomize component gives the autoscaler.
func autoscalingQuery(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/kustomize/components/autoscaling/scaledobject.yaml")
	if err != nil {
		t.Fatalf("read the autoscaling example: %v", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "query:"); ok {
			query := strings.Trim(strings.TrimSpace(value), `"`)
			if query == "" || query == ">-" || query == "|" {
				t.Fatalf("the autoscaling example's query must be a non-empty inline string, got %q", value)
			}
			return query
		}
	}
	t.Fatal("the autoscaling example has no query")
	return ""
}
