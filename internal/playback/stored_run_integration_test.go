//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

// A viewer plays through pieces an earlier play of the film left stored (its jobs' rows
// are swept, the pieces kept for a day). The job of this play stops at the first of them,
// and the viewer reads on, a few seconds of read-ahead past its place, as a player does.
// The made film would stop at the run's end, nothing started to go on past it, and the
// viewer's place would catch up with it: the playback ended conversion-stopped with the
// run still ahead of the viewer, and a machine that never fell behind was blamed.
//
// The film is 25 segments of 4 seconds, and pieces 3 to 18 are the stored run. The lead
// of 15 segments reaches the run's end from segment 5 on. The span the fall-behind rule
// judges is aged in its row by a report interval for each report, so that the judgement
// never waits on the machine's speed.
//
// Mutants the check must fail, each a line of a right build: a job that stops without
// recording the run it stopped at, so the made film ends at segment 3 and the viewer's
// place passes it; a segment ask that never plans past the run, so the job at segment 19
// is not there once the lead reaches it; one that plans it before the lead does.
func TestAViewerPlayingThroughAStoredRunIsNotEndedAtItsEnd(t *testing.T) {
	deploy := started(t, map[string][]byte{"Stored Tide (2004).mp4": hdr4k(t, "pq", 100)},
		withOptions(rigOptions{maxProcs: 8, workerCores: 2.72}))
	deploy.anotherWorker(workerOptions{maxProcs: 8, cores: 2.72}) // The pair a 4K HDR re-encode is shared by.
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Stored Tide"), "device": mp4Browser()})
	if logs := deploy.logs(); !strings.Contains(logs, `"how":"shared"`) {
		t.Fatalf("the film was not admitted as shared by the pair:\n%s", logs)
	}

	hash := deploy.reservedSpec()
	pieces := store.NewPosix(deploy.madePath())
	for n := 3; n < 19; n++ {
		if err := pieces.Put(context.Background(), transcode.SegmentKey(hash, n), bytes.NewReader(bytes.Repeat([]byte("x"), 64))); err != nil {
			t.Fatal(err)
		}
	}
	names := deploy.segmentNames(playing)
	ask := func(n int) { // Segment n, after the init segment in the playlist's names.
		t.Helper()
		if got := deploy.segment(playing, names[n+1]); got.status != http.StatusOK {
			t.Fatalf("segment %d: %d %s", n, got.status, got.body)
		}
	}
	ask(-1)
	for n := 0; n <= 2; n++ {
		ask(n)
	}
	servertest.WaitUntil(t, "the job to stop at the stored run", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued', 'running')`) == 0
	})

	// The viewer plays on in real time, reading two segments past its place, and reports every 10 seconds.
	const runEnd = 19
	streamStart := *playing.StreamStartMs
	asked := 2
	for position := int64(0); position <= 70_000; position += 10_000 {
		for asked < int(position/4000)+2 {
			asked++
			ask(asked)
			// Nothing is started further ahead than the lead of the segment asked for.
			wanted := 0
			if asked >= runEnd-14 {
				wanted = 1
			}
			if got := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE start_segment = $1`, runEnd); got != wanted {
				t.Fatalf("after the ask for segment %d there are %d jobs starting at segment %d, want %d", asked, got, runEnd, wanted)
			}
			if asked == runEnd-14 {
				// The viewer is 14 segments from the run's end; the job past it makes what the viewer has not come to.
				servertest.WaitUntil(t, "the job past the stored run to make four of its pieces", func() bool {
					return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE start_segment = $1 AND next_segment >= $2`, runEnd, runEnd+4) == 1
				})
			}
		}
		deploy.stillLive(playing.ID, streamStart+position)
		deploy.sql(`UPDATE playbacks SET made_at = made_at - interval '10 seconds' WHERE id = $1::uuid`, playing.ID)
	}
	if got := deploy.countLog("a conversion fell behind real time and its playback ended"); got != 0 {
		t.Errorf("the playback's end was logged as a fall behind %d times", got)
	}
}

// reservedSpec is the spec the playback's job was reserved for.
func (deploy *rig) reservedSpec() string {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	var hash string
	if err := conn.QueryRow(context.Background(), `SELECT spec_hash FROM transcode_jobs ORDER BY id LIMIT 1`).Scan(&hash); err != nil {
		deploy.t.Fatal(err)
	}
	return hash
}
