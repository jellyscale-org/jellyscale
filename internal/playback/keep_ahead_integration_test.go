//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/transcode"
)

// Sound beside a copied picture is cut on the film's keyframes, so it has fewer pieces than the 4 s grid:
// nothing is queued past the last of them, where there is no film left to make.
func TestSoundBesideACopyIsQueuedAheadOnItsOwnPieces(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	seedWorker(t, pool)
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	zero := int64(0)
	title, versions := seedFilm(t, pool, uhd, media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC",
		Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero})
	const length = seededLengthMs * ticksPerMs
	var keyframes []int64
	for tick := int64(0); tick < length; tick += 10_000 * ticksPerMs {
		keyframes = append(keyframes, tick)
	}
	if _, err := pool.Exec(ctx, `UPDATE readings SET keyframes = $1`, keyframes); err != nil {
		t.Fatal(err)
	}
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	sound, ok := transcode.PreparedAudioSpecForTrack(versions[0].ID, copies[0], length, true, 1)
	if !ok {
		t.Fatal("PreparedAudioSpecForTrack returned false")
	}
	stream := PlanStream{Spec: sound, Hash: sound.Hash(), OutputVersion: spec.OutputVersion, ReadingID: versions[0].ID,
		LengthMs: seededLengthMs, IndexDigest: indexDigest(keyframes, length)}
	const count = 60 // 600 s in 10 s pieces.
	made, err := json.Marshal(sound)
	if err != nil {
		t.Fatal(err)
	}
	// An earlier play's job made the film this far, and its pieces are no longer asked about.
	madeTo := func(next int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `DELETE FROM transcode_jobs`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, ended_at, output_version)
			VALUES ($1, $2, 'an earlier play', 0, $3, 'done', now(), $4)`, stream.Hash, made, next, spec.OutputVersion); err != nil {
			t.Fatal(err)
		}
	}
	service := explainService(pool)
	service.Making = &transcode.Jobs{Pool: pool, Segments: store.NewPosix(t.TempDir())}
	viewer := transcode.Viewer{PlaySessionID: "pb", UserID: seedViewer(t, pool).ProfileID, DeviceID: "pb", Item: sound.Item}
	queued := func() []int {
		t.Helper()
		if err := service.queueAhead(ctx, stream, 0, viewer, count-5); err != nil {
			t.Fatal(err)
		}
		rows, err := pool.Query(ctx, `SELECT start_segment FROM transcode_jobs WHERE state = 'queued' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		starts, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil {
			t.Fatal(err)
		}
		return starts
	}
	madeTo(count)
	if got := queued(); len(got) != 0 {
		t.Errorf("with the whole film made, jobs were queued at %v, want none", got)
	}
	madeTo(count - 1)
	if got := queued(); len(got) != 1 || got[0] != count-1 {
		t.Fatalf("with the last piece not made, jobs were queued at %v, want one at %d", got, count-1)
	}
}
