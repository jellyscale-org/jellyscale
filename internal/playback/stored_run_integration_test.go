//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

// A viewer plays through pieces an earlier play of the film left stored (its jobs' rows
// are swept, the pieces kept for a day). The job of this play stops at the first of them,
// and the viewer reads on, a few seconds of read-ahead past its place, as a player does.
// The made film would stop at the run's end, nothing started to go on past it, and the
// viewer's place would catch up with it: the playback ended conversion-stopped with the
// run still ahead of the viewer, and a machine that never fell behind was blamed.
//
// The film is HDR10 and taller than the 1088 lines a 1080p film is coded in, so it is
// priced as a 4K source and the workers take it as a pair. It is 25 segments of 4 seconds,
// and pieces 3 to 18 are the stored run, with the row of a helper that was cut short inside
// it: a row no job of this play made, which the made film must still be counted through.
// The lead of 15 segments reaches the run's end from segment 5 on. The span the fall-behind
// rule judges is aged in its row by a report interval for each report, so that the
// judgement never waits on the machine's speed.
//
// Mutants the check must fail, each a line of a right build: a job that stops without
// recording the run it stopped at, or that records it only where no other row has a piece
// of it, so the made film ends at segment 3 and the viewer's place passes it; a segment ask
// that never plans past the run, so the helper at segment 19 is not there once the lead
// reaches it; one that waits for the planning before it answers, so that the ask made while
// the placement lock is held is not answered.
func TestAViewerPlayingThroughAStoredRunIsNotEndedAtItsEnd(t *testing.T) {
	deploy := started(t, map[string][]byte{"Stored Tide (2004).mp4": hdrTall(t, 100)},
		withOptions(rigOptions{maxProcs: 8, workerCores: 2.72}))
	deploy.anotherWorker(workerOptions{maxProcs: 8, cores: 2.72}) // The pair a 4K HDR re-encode is shared by.
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Stored Tide"), "device": mp4Browser()})
	if logs := deploy.logs(); !strings.Contains(logs, `"how":"shared"`) {
		t.Fatalf("the film was not admitted as shared by the pair:\n%s", logs)
	}

	hash := deploy.reservedSpec()
	pieces := store.NewPosix(deploy.madePath())
	for n := 3; n < 19; n++ {
		if err := pieces.Put(context.Background(), fmt.Sprintf("segments/%s/%d.mp4", hash, n), bytes.NewReader(bytes.Repeat([]byte("x"), 64))); err != nil {
			t.Fatal(err)
		}
	}
	deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, state, ended_at, output_version, generation)
		SELECT spec_hash, spec, 'helper', 3, 6, true, 'cancelled', now(), output_version, generation FROM transcode_jobs ORDER BY id LIMIT 1`)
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
	const runEnd, film = 19, 25
	streamStart := *playing.StreamStartMs
	asked := 2
	for position := int64(0); position <= 70_000; position += 10_000 {
		for asked < int(position/4000)+2 {
			asked++
			if asked == runEnd-14 {
				// The lead reaches the run's end: queueing the helper past it waits for the placement lock, which is
				// held, and the stored segment is sent without it.
				release := deploy.holdPlacement()
				if got := deploy.fetchSegment(playing, names[asked+1]); got.status != http.StatusOK {
					t.Fatalf("segment %d while the placement lock is held: %d %s", asked, got.status, got.body)
				}
				release()
				servertest.WaitUntil(t, "the helper past the stored run to be queued", func() bool {
					ask(asked) // The player asks again, and each ask looks.
					return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE start_segment = $1 AND helper`, runEnd) == 1
				})
			} else {
				ask(asked)
			}
			if asked >= runEnd-14 {
				// The helper makes what the lead of the segment asked for reaches, as the viewer goes.
				lead := min(asked+15, film)
				servertest.WaitUntil(t, "the helper past the stored run to make what the lead reaches", func() bool {
					return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE start_segment = $1 AND next_segment >= $2`, runEnd, lead) == 1
				})
			}
		}
		deploy.stillLive(playing.ID, streamStart+position)
		deploy.sql(`UPDATE playbacks SET made_at = made_at - interval '10 seconds' WHERE id = $1::uuid`, playing.ID)
	}
	// The viewer comes to the run's end and plays on through what the helper made, with no job of its own started there.
	for asked++; asked < film; asked++ {
		ask(asked)
	}
	if got := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE start_segment = $1`, runEnd); got != 1 {
		t.Errorf("%d jobs start at segment %d, want the helper alone", got, runEnd)
	}
	if got := deploy.countLog("a conversion fell behind real time and its playback ended"); got != 0 {
		t.Errorf("the playback's end was logged as a fall behind %d times", got)
	}
	if got := deploy.countLog("queueing a conversion ahead of a playback failed"); got != 0 {
		t.Errorf("queueing a conversion ahead failed %d times", got)
	}
}

// hdrTall is an HDR10 HEVC film of 1920x1200 lines, which costs a worker what a 4K film does (spec.Cost) with little over
// a quarter of its picture to make: a film this long at 3840x2160 takes a loaded 2-core runner longer than a fixture may.
func hdrTall(t *testing.T, seconds int) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=navy:size=1920x1200:rate=24:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-c:a", "aac")
}

// holdPlacement takes the lock every placement decision waits on, until it is released.
func (deploy *rig) holdPlacement() (release func()) {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	deploy.t.Cleanup(func() { conn.Close(context.Background()) })
	tx, err := conn.Begin(context.Background())
	if err != nil {
		deploy.t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0))"); err != nil {
		deploy.t.Fatal(err)
	}
	return func() {
		if err := tx.Rollback(context.Background()); err != nil {
			deploy.t.Fatal(err)
		}
	}
}

// fetchSegment asks for a segment once: an answer to ask again is the answer.
func (deploy *rig) fetchSegment(playing converted, name string) answer {
	deploy.t.Helper()
	return fetch(deploy.t, deploy.base, playing.in(name), nil)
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

// Stored sound is sent without asking a job for it, so the ask for it is what starts the sound past it: here the job
// reserved at the start is queued at the first piece not stored once the first stored piece is asked for.
func TestAnAskForStoredSoundStartsTheSoundPastIt(t *testing.T) {
	deploy := started(t, map[string][]byte{"Stored Reed (2004).mkv": dualAudioMKV(t, 40, 0, "ac3", 6)})
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Stored Reed"),
		"device": separateDevice(true, forceReencodeVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}})})
	master := string(fetch(t, deploy.base, playing.Link, nil).body)
	_, audio := parseMediaURIs(master)
	var first string
	for _, uri := range audio {
		if first == "" || uri < first {
			first = uri
		}
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var hash string
	if err := conn.QueryRow(context.Background(), `SELECT spec_hash FROM transcode_jobs WHERE (spec->>'AudioOnly')::boolean AND reserved ORDER BY id LIMIT 1`).Scan(&hash); err != nil {
		t.Fatalf("no sound job is reserved: %v\n%s", err, master)
	}
	pieces := store.NewPosix(deploy.madePath())
	for n := range 3 {
		if err := pieces.Put(context.Background(), fmt.Sprintf("segments/%s/%d.mp4", hash, n), bytes.NewReader(bytes.Repeat([]byte("x"), 64))); err != nil {
			t.Fatal(err)
		}
	}
	deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, ended_at, output_version, generation)
		SELECT spec_hash, spec, 'an earlier play', 0, 3, 'done', now(), output_version, generation FROM transcode_jobs WHERE spec_hash = $1`, hash)
	if got := deploy.segment(playing, strings.Replace(first, "index.m3u8", "0.mp4", 1)); got.status != http.StatusOK {
		t.Fatalf("the stored sound: %d %s", got.status, got.body)
	}
	servertest.WaitUntil(t, "the reserved sound job to be queued past the stored sound", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND NOT reserved AND start_segment = 3`, hash) == 1
	})
}
