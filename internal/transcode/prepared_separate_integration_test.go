//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/collection"
	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
)

// Background 1080p preparation for a multi-audio 4K HDR film prepares one
// separate video-only rendition plus the default (and marked original, when
// different) audio-only rendition(s), never duplicating combined video+audio
// inventories across audio tracks. Existing combined prepared renditions stay
// intact and non-stale until they expire naturally.
func TestPreparePrefersSeparateVideoAndKeepsLegacyCombined(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.preparingNode(t)
	uhd := r.spec.Source
	orig := true
	tracks := []media.Track{
		{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true},
		{Index: 2, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, BitRate: 128_000, Language: "fra"},
		{Index: 3, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "jpn", Original: &orig},
	}
	pic := uhdHDR
	pic.FrameRate = 24
	rawReading, err := json.Marshal(media.Reading{Picture: &pic, Tracks: tracks})
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE readings SET tracks = $2, length_ms = 90000, video_end = 900000000
		WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, uhd, rawReading)

	location := r.location(t)
	copies, err := collection.CopiesIn(ctx, r.pool, []string{location})
	if err != nil || len(copies) != 1 {
		t.Fatalf("CopiesIn = %d (%v), want 1", len(copies), err)
	}
	c := copies[0]
	const lengthTicks = int64(90_000) * 10_000
	segs := playback.EncodedLayout(lengthTicks).Count()

	// Seed a legacy ready combined 1080p rendition for track 1 and a partial combined rendition for track 2.
	legacyReady, ok := PreparedSpecForAudio(c.VersionID, c.Copy, lengthTicks, true, 1)
	if !ok {
		t.Fatal("PreparedSpecForAudio(1) returned false")
	}
	legacyPartial, ok := PreparedSpecForAudio(c.VersionID, c.Copy, lengthTicks, true, 2)
	if !ok {
		t.Fatal("PreparedSpecForAudio(2) returned false")
	}
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $3, now(), now() - interval '10 days')`, legacyReady.Hash(), legacyReady.Source, segs)
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, kept_at)
		VALUES ($1, $2, 0, $3, 1, now())`, legacyPartial.Hash(), legacyPartial.Source, segs)

	w := &Worker{Pool: r.pool, Log: r.log, Media: storetest.Open, Prepare: []string{location}, Budget: 1 << 40}
	runQueue := func() []playback.Spec {
		t.Helper()
		var queued []playback.Spec
		for range 8 {
			r.pass(t, w)
			jobs := r.prepareJobs(t)
			if len(jobs) == 0 {
				break
			}
			if len(jobs) != 1 {
				t.Fatalf("queued %d jobs in one pass, want 1", len(jobs))
			}
			var raw []byte
			if err := r.pool.QueryRow(ctx, `SELECT spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var made playback.Spec
			if err := json.Unmarshal(raw, &made); err != nil {
				t.Fatal(err)
			}
			queued = append(queued, made)
			r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
			r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now() WHERE spec_hash = $1", made.Hash())
		}
		return queued
	}

	// Existing partial combined rows resume ahead of fresh bulk work, then
	// separate video-only and default/original audio-only renditions are queued
	// directly even when a ready combined rendition exists. French track 2
	// audio-only and a new combined row for track 3 are never queued.
	queued := runQueue()
	if len(queued) != 4 {
		t.Fatalf("queued %d prepare jobs (%+v), want 4 (resumed partial combined, video-only, audio 1, audio 3)", len(queued), queued)
	}
	if queued[0].Hash() != legacyPartial.Hash() {
		t.Errorf("first queued job = %s, want resumed partial combined %s", queued[0].Hash(), legacyPartial.Hash())
	}
	if !queued[1].Prepared || queued[1].AudioOnly || queued[1].AudioIndex != -1 || queued[1].AudioBitrate != 0 {
		t.Errorf("second queued job = %+v, want separate video-only 1080p rendition", queued[1])
	}
	if !queued[2].AudioOnly || queued[2].AudioIndex != 1 {
		t.Errorf("third queued job = %+v, want default audio-only track 1", queued[2])
	}
	if !queued[3].AudioOnly || queued[3].AudioIndex != 3 {
		t.Errorf("fourth queued job = %+v, want marked original audio-only track 3", queued[3])
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL AND evicted_at IS NULL AND kept_at > '-infinity'`, legacyReady.Hash()); n != 1 {
		t.Errorf("existing ready combined rendition was invalidated or modified (count=%d)", n)
	}
	combinedTrack3, _ := PreparedSpecForAudio(c.VersionID, c.Copy, lengthTicks, true, 3)
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1`, combinedTrack3.Hash()); n != 0 {
		t.Errorf("unexpected combined row created for track 3 (count=%d)", n)
	}
}

// Budget eviction and regeneration of separate prepared renditions keep
// sweeps.store_bytes truthful and increment evicted/regenerated outcomes.
func TestPreparedSeparateBudgetEvictionAndRegenerationMetrics(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	location := r.location(t)
	copies, err := collection.CopiesIn(ctx, r.pool, []string{location})
	if err != nil || len(copies) != 1 {
		t.Fatalf("CopiesIn = %d (%v), want 1", len(copies), err)
	}
	c := copies[0]
	const lengthTicks = int64(90_000) * 10_000
	video, ok := PreparedVideoSpec(c.VersionID, c.Copy, lengthTicks, true)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false")
	}
	audio, ok := PreparedAudioSpecForTrack(c.VersionID, c.Copy, lengthTicks, true, 1)
	if !ok {
		t.Fatal("PreparedAudioSpecForTrack returned false")
	}

	segs := playback.EncodedLayout(lengthTicks).Count()
	vHash, aHash := video.Hash(), audio.Hash()
	mem := r.segments
	for _, h := range []string{vHash, aHash} {
		r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, $2, 0, $3, $3, now(), now() - interval '2 days')`, h, video.Source, segs)
		if err := mem.Put(ctx, pieceKey(h, 0, -1), bytesReader([]byte("init"))); err != nil {
			t.Fatal(err)
		}
		for i := range segs {
			if err := mem.Put(ctx, pieceKey(h, 0, i), bytesReader([]byte("0123456789"))); err != nil {
				t.Fatal(err)
			}
		}
	}

	counterValue := func(outcome string) float64 {
		var m dto.Metric
		if err := preparedOutcomes.WithLabelValues(outcome).Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetCounter().GetValue()
	}
	beforeEvicted := counterValue("evicted")
	beforeRegen := counterValue("regenerated")

	// Budget holds zero -> sweep evicts both prepared specs and sets store_bytes to 0.
	w := &Worker{Pool: r.pool, Log: r.log, Media: storetest.Open, Segments: mem, Prepare: []string{location}, Budget: 1, PreparedKeep: preparedKeep}
	if err := w.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE evicted_at IS NOT NULL`); n != 2 {
		t.Fatalf("evicted prepared rows = %d, want 2", n)
	}
	var storeBytes int64
	if err := r.pool.QueryRow(ctx, `SELECT store_bytes FROM sweeps WHERE name = 'segments'`).Scan(&storeBytes); err != nil {
		t.Fatal(err)
	}
	if storeBytes != 0 {
		t.Errorf("sweeps.store_bytes after eviction = %d, want 0", storeBytes)
	}
	if delta := counterValue("evicted") - beforeEvicted; delta != 2 {
		t.Errorf("evicted outcome delta = %v, want 2", delta)
	}

	// Play demand clears the video tombstone and counts as regenerated.
	if err := r.pool.AcquireFunc(ctx, func(conn *pgxpool.Conn) error {
		return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			return DemandPreparedIn(ctx, tx, vHash)
		})
	}); err != nil {
		t.Fatal(err)
	}
	if delta := counterValue("regenerated") - beforeRegen; delta != 1 {
		t.Errorf("regenerated outcome delta = %v, want 1", delta)
	}
	// Missing store segment reset also increments regenerated (sweep moved aHash to generation 1).
	r.exec(t, `UPDATE prepared_renditions SET generation = 1, ready_at = now(), made = segments, evicted_at = NULL WHERE spec_hash = $1`, aHash)
	if _, reset, err := resetLostPrepared(ctx, r.pool, aHash, 1, false, time.Time{}, false); err != nil || !reset {
		t.Fatalf("resetLostPrepared = (%v, %v), want (true, nil)", reset, err)
	}
	if delta := counterValue("regenerated") - beforeRegen; delta != 2 {
		t.Errorf("regenerated outcome delta after lost reset = %v, want 2", delta)
	}
}

// When spec_generations holds multiple rows alongside existing combined
// renditions, prepare completes cleanly without SQLSTATE 21000, refreshes
// stale-generation rows first, and proactively queues separate video-only and
// default/original audio-only renditions.
func TestPrepareSucceedsWithMultipleSpecGenerationsAndCombinedRows(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.preparingNode(t)
	orig := true
	tracks := []media.Track{
		{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true},
		{Index: 2, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, BitRate: 128_000, Language: "fra"},
		{Index: 3, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "jpn", Original: &orig},
	}
	pic := uhdHDR
	pic.FrameRate = 24
	rawReading, err := json.Marshal(media.Reading{Picture: &pic, Tracks: tracks})
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE readings SET tracks = $2, length_ms = 90000, video_end = 900000000
		WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, r.spec.Source, rawReading)

	location := r.location(t)
	secondSource := uuid.NewString()
	r.addFilm(t, secondSource, filmVersion(t), media.Reading{}, nil)
	r.exec(t, `UPDATE readings SET tracks = $2, length_ms = 90000, video_end = 900000000
		WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, secondSource, rawReading)

	copies, err := collection.CopiesIn(ctx, r.pool, []string{location})
	if err != nil || len(copies) != 2 {
		t.Fatalf("CopiesIn = %d (%v), want 2", len(copies), err)
	}
	const lengthTicks = int64(90_000) * 10_000
	segs := playback.EncodedLayout(lengthTicks).Count()

	first, second := copies[0], copies[1]
	firstCombined, ok := PreparedSpecForAudio(first.VersionID, first.Copy, lengthTicks, true, 1)
	if !ok {
		t.Fatal("PreparedSpecForAudio(first, 1) returned false")
	}
	firstOtherTrack, ok := PreparedSpecForAudio(first.VersionID, first.Copy, lengthTicks, true, 2)
	if !ok {
		t.Fatal("PreparedSpecForAudio(first, 2) returned false")
	}
	secondCombined, ok := PreparedSpecForAudio(second.VersionID, second.Copy, lengthTicks, true, 1)
	if !ok {
		t.Fatal("PreparedSpecForAudio(second, 1) returned false")
	}
	firstVideo, ok := PreparedVideoSpec(first.VersionID, first.Copy, lengthTicks, true)
	if !ok {
		t.Fatal("PreparedVideoSpec(first) returned false")
	}

	r.exec(t, `INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1), ($2, 2), ($3, 1), ($4, 3)`,
		firstCombined.Hash(), firstOtherTrack.Hash(), secondCombined.Hash(), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 1, $3, $3, now(), now() - interval '5 days')`, firstCombined.Hash(), firstCombined.Source, segs)
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $3, now(), now() - interval '5 days')`, secondCombined.Hash(), secondCombined.Source, segs)

	w := &Worker{Pool: r.pool, Log: r.log, Media: storetest.Open, Prepare: []string{location}, Budget: 1 << 40}
	if err := w.prepare(ctx); err != nil {
		t.Fatalf("prepare failed: %v", err)
	}
	var rawSpec []byte
	var jobGen int
	if err := r.pool.QueryRow(ctx, `SELECT spec, generation FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&rawSpec, &jobGen); err != nil {
		t.Fatal(err)
	}
	var made playback.Spec
	if err := json.Unmarshal(rawSpec, &made); err != nil {
		t.Fatal(err)
	}
	if made.Hash() != secondCombined.Hash() || jobGen != 1 {
		t.Fatalf("first queued job = (hash=%s, gen=%d), want stale combined refresh (%s, 1)", made.Hash(), jobGen, secondCombined.Hash())
	}

	// Completing the stale row allows the next pass to proactively queue the
	// first film's separate video-only rendition immediately.
	r.exec(t, `UPDATE transcode_jobs SET state = 'done' WHERE prepare`)
	r.exec(t, `UPDATE prepared_renditions SET made = segments, ready_at = now() WHERE spec_hash = $1 AND generation = 1`, secondCombined.Hash())
	if err := w.prepare(ctx); err != nil {
		t.Fatalf("second prepare pass failed: %v", err)
	}
	if err := r.pool.QueryRow(ctx, `SELECT spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&rawSpec); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawSpec, &made); err != nil {
		t.Fatal(err)
	}
	if made.Hash() != firstVideo.Hash() {
		t.Fatalf("second queued job = %s, want separate video-only rendition %s", made.Hash(), firstVideo.Hash())
	}
}

func bytesReader(b []byte) *sliceReader { return &sliceReader{b: b} }

type sliceReader struct {
	b []byte
	i int
}

func (r *sliceReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}
