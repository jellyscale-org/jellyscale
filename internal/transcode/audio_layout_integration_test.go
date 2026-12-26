//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/library"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

type audioLayoutFixture struct {
	itemID     string
	srcID      string
	readingID  string
	etag       string
	filmName   string
	films      store.Store
	source     playback.Source
	copyLayout playback.Layout
	regLayout  playback.Layout
}

func makeIrregularAudioFixture(t *testing.T, r *rig) audioLayoutFixture {
	t.Helper()
	testenv.FFmpeg(t)
	ctx := context.Background()
	mediaDir := t.TempDir()
	const filmName = "irregular.mkv"
	filmPath := filepath.Join(mediaDir, filmName)
	data := testenv.FFmpegFixture(t, ".mkv",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=20",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=20",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-x264-params", "scenecut=0:keyint=600:min-keyint=1",
		"-force_key_frames", "0,5,11,16",
		"-c:a", "pcm_s16le")
	if err := os.WriteFile(filmPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(filmPath)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, filmPath)
	if err != nil {
		t.Fatal(err)
	}
	readingRaw, err := json.Marshal(probe.Reading())
	if err != nil {
		t.Fatal(err)
	}
	films := store.NewPosix(mediaDir)
	stat, err := films.Stat(ctx, filmName)
	if err != nil {
		t.Fatal(err)
	}
	keyframes, err := library.ReadKeyframes(ctx, films, filmName, info.Size(), "mkv")
	if err != nil {
		t.Fatalf("ReadKeyframes: %v", err)
	}
	if len(keyframes) < 4 {
		t.Fatalf("expected >= 4 keyframes in irregular fixture, got %v", keyframes)
	}
	videoEnd, err := library.ReadVideoEnd(ctx, filmPath, keyframes[len(keyframes)-1])
	if err != nil {
		t.Fatalf("ReadVideoEnd: %v", err)
	}
	seq := time.Now().UnixNano() % 1_000_000_000_000
	itemID := fmt.Sprintf("00000000-0000-0000-1000-%012d", seq)
	srcID := fmt.Sprintf("00000000-0000-0000-2000-%012d", seq)
	readingID := fmt.Sprintf("00000000-0000-0000-3000-%012d", seq)
	r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
	r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
		VALUES ($1::uuid, $2::uuid, $3, $4, 'films', $5, 'present')`, srcID, itemID, filmName, stat.ETag, info.Size())
	r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms, keyframes, video_end, keyframe_state)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', 'mkv', $4::jsonb, $5, 0, $6, $7, 'read')`,
		readingID, srcID, stat.ETag, string(readingRaw), probe.RunTimeTicks/10_000, keyframes, videoEnd)
	r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)

	src := playback.Source{
		ID:           strings.ReplaceAll(srcID, "-", ""),
		ETag:         stat.ETag,
		RunTimeTicks: (probe.RunTimeTicks / 10_000) * 10_000,
		Streams:      probe.Reading().Streams(),
		Keyframes:    keyframes,
		VideoEnd:     videoEnd,
	}
	copyLayout, ok := playback.CopyLayout(keyframes, videoEnd-keyframes[0])
	if !ok {
		t.Fatalf("CopyLayout failed for irregular fixture keyframes=%v videoEnd=%d", keyframes, videoEnd)
	}
	regLayout := src.Layout(false)
	if copyLayout.Fingerprint() == regLayout.Fingerprint() {
		t.Fatalf("fixture keyframes unexpectedly match regular grid: copy=%+v reg=%+v", copyLayout, regLayout)
	}
	return audioLayoutFixture{
		itemID:     strings.ReplaceAll(itemID, "-", ""),
		srcID:      strings.ReplaceAll(srcID, "-", ""),
		readingID:  readingID,
		etag:       stat.ETag,
		filmName:   filmName,
		films:      films,
		source:     src,
		copyLayout: copyLayout,
		regLayout:  regLayout,
	}
}

func newLayoutAudioWorker(t *testing.T, r *rig, id string, films store.Store, segs store.Store) *Worker {
	t.Helper()
	return &Worker{
		Pool:          r.pool,
		Sources:       &library.Sources{Pool: r.pool, Made: "made"},
		Segments:      segs,
		SegmentsURI:   "made",
		Media:         func(string) (store.Store, error) { return films, nil },
		ID:            id,
		Cores:         2,
		MemoryBudget:  2 * playback.GiB,
		ScratchBudget: 2 * playback.GiB,
		Scratch:       t.TempDir(),
		Log:           r.log,
		NoSweep:       true,
		NoAssetSweep:  true,
	}
}

func fetchStoredPiece(t *testing.T, ctx context.Context, segs store.Store, hash string, n int) string {
	t.Helper()
	rc, _, err := segs.Open(ctx, pieceKey(hash, 0, n), 0, "")
	if err != nil {
		t.Fatalf("open stored piece %s/%d: %v", hash, n, err)
	}
	defer rc.Close()
	out := filepath.Join(t.TempDir(), strconv.Itoa(n)+".m4s")
	if n < 0 {
		out = filepath.Join(t.TempDir(), "init.mp4")
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.ReadFrom(rc); err != nil {
		t.Fatal(err)
	}
	return out
}

func runQueuedAudioJobAt(t *testing.T, r *rig, w *Worker, audioSpec playback.Spec, owner string, start int) (int64, string, *string) {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(audioSpec)
	if err != nil {
		t.Fatal(err)
	}
	memNeed, scratchNeed, err := audioSpec.Price()
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
		VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8, 'audio') RETURNING id`,
		audioSpec.Hash(), raw, owner, start, playback.OutputVersion, audioSpec.Cost(), memNeed, scratchNeed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id, segment)
		VALUES ($1, $2, $3::uuid, $4, $5, $6)`, owner, audioSpec.Hash(), r.user, owner, id, start)
	job, ok, err := w.claim(ctx)
	if err != nil || !ok || job.ID != id {
		t.Fatalf("claim(start=%d) = (%+v, %v, %v), want job %d", start, job, ok, err, id)
	}
	job.progress = w.track(job)
	defer w.untrack(job.ID)
	w.run(ctx, job)
	var state string
	var errText *string
	if err := r.pool.QueryRow(ctx, "SELECT state, error FROM transcode_jobs WHERE id = $1", id).Scan(&state, &errText); err != nil {
		t.Fatal(err)
	}
	return id, state, errText
}

// Compatible regular-grid audio specs across different video resolutions, codecs,
// bitrates, and encoder families share the exact same job identity and cached segments.
func TestAudioLayoutCompatibleVideoSpecsShareJobAndSegments(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	fix := makeIrregularAudioFixture(t, r)

	base, err := playback.NewAudioSpec(fix.itemID, playback.AudioParams{
		SourceID:     fix.srcID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
	}, fix.source)
	if err != nil {
		t.Fatal(err)
	}
	vaapi720 := base
	vaapi720.Width, vaapi720.Height, vaapi720.VideoBitrate, vaapi720.GPUDecode = 1280, 720, 4_000_000, playback.DecodeH264
	hevc4K := base
	hevc4K.Width, hevc4K.Height, hevc4K.VideoBitrate, hevc4K.VideoCodec, hevc4K.HDR = 3840, 2160, 25_000_000, "hevc", playback.PQ
	if vaapi720.Hash() != base.Hash() || hevc4K.Hash() != base.Hash() {
		t.Fatalf("compatible regular-grid video contexts produced distinct audio hashes: base=%s vaapi=%s hevc=%s",
			base.Hash(), vaapi720.Hash(), hevc4K.Hash())
	}

	segs := store.NewPosix(t.TempDir())
	w := newLayoutAudioWorker(t, r, "w1", fix.films, segs)
	j := r.jobs(t)

	admit1, err := j.Reserve(ctx, Reservation{
		Spec:     base,
		Start:    0,
		Segments: fix.regLayout.Count(),
		Viewer:   Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: "d1", Item: base.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || admit1.Reason != "" || admit1.JobID == 0 {
		t.Fatalf("Reserve(base) = (%+v, %v)", admit1, err)
	}
	// A second compatible video context joins the exact same reserved audio job.
	admit2, err := j.Reserve(ctx, Reservation{
		Spec:     vaapi720,
		Start:    0,
		Segments: fix.regLayout.Count(),
		Viewer:   Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: "d2", Item: vaapi720.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || admit2.Reason != "" || admit2.JobID != admit1.JobID {
		t.Fatalf("Reserve(vaapi720) = (%+v, %v), want reused job %d", admit2, err, admit1.JobID)
	}
	r.exec(t, "UPDATE transcode_jobs SET reserved = false WHERE id = $1", admit1.JobID)
	job, ok, err := w.claim(ctx)
	if err != nil || !ok || job.ID != admit1.JobID {
		t.Fatalf("claim = (%+v, %v, %v), want %d", job, ok, err, admit1.JobID)
	}
	job.progress = w.track(job)
	defer w.untrack(job.ID)
	w.run(ctx, job)
	var state string
	if err := r.pool.QueryRow(ctx, "SELECT state FROM transcode_jobs WHERE id = $1", job.ID).Scan(&state); err != nil || state != "done" {
		t.Fatalf("shared audio job state=%q err=%v, want done", state, err)
	}
	if jobs := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE kind = 'audio'"); jobs != 1 {
		t.Fatalf("expected 1 audio job shared across compatible layouts, got %d", jobs)
	}
	for n := -1; n < fix.regLayout.Count(); n++ {
		if _, err := segs.Stat(ctx, pieceKey(hevc4K.Hash(), 0, n)); err != nil {
			t.Errorf("4K HEVC compatible spec missing cached piece %d: %v", n, err)
		}
	}
}

// Irregular copied-video keyframes and a regular re-encode grid produce distinct
// audio hashes, distinct transcode_jobs rows, distinct storage prefixes, and
// segment boundaries matching their respective effective layouts.
func TestAudioLayoutIncompatibleCopyVsReencodeSeparation(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	fix := makeIrregularAudioFixture(t, r)

	regSpec, err := playback.NewAudioSpec(fix.itemID, playback.AudioParams{
		SourceID:     fix.srcID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
	}, fix.source)
	if err != nil {
		t.Fatal(err)
	}
	copySpec, err := playback.NewAudioSpec(fix.itemID, playback.AudioParams{
		SourceID:     fix.srcID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, fix.source)
	if err != nil {
		t.Fatal(err)
	}
	if regSpec.Hash() == copySpec.Hash() {
		t.Fatalf("incompatible copy and re-encode audio layouts share hash %s", regSpec.Hash())
	}

	segs := store.NewPosix(t.TempDir())
	w := newLayoutAudioWorker(t, r, "w1", fix.films, segs)

	regID, state, errText := runQueuedAudioJobAt(t, r, w, regSpec, psid(1), 0)
	if state != "done" || errText != nil {
		t.Fatalf("regular audio job failed: state=%q err=%v", state, errText)
	}
	copyID, state, errText := runQueuedAudioJobAt(t, r, w, copySpec, psid(2), 0)
	if state != "done" || errText != nil {
		t.Fatalf("copy-layout audio job failed: state=%q err=%v", state, errText)
	}
	if regID == copyID {
		t.Fatalf("expected distinct job rows for incompatible layouts, both got %d", regID)
	}

	checkBoundaries := func(name, hash string, layout playback.Layout, originTicks int64) {
		t.Helper()
		originDTS := int64(tsOffset)*audioRate + int64(math.Round(float64(originTicks)*audioRate/ticksPerSecond))
		initPath := fetchStoredPiece(t, ctx, segs, hash, -1)
		for n := 1; n < layout.Count(); n++ {
			segPath := fetchStoredPiece(t, ctx, segs, hash, n)
			startTicks, _ := layout.Segment(n)
			boundary := originDTS + int64(math.Ceil(float64(startTicks)*audioRate/ticksPerSecond-1e-6))
			pts := firstPacketPTS(t, initPath, segPath)
			if pts < boundary || pts >= boundary+1024 {
				t.Errorf("%s seg %d first pts %d outside [%d, %d) (drift=%.3f ms)",
					name, n, pts, boundary, boundary+1024, float64(pts-boundary)*1000/audioRate)
			}
		}
		if _, err := segs.Stat(ctx, pieceKey(hash, 0, layout.Count())); err == nil {
			t.Errorf("%s unexpectedly stored segment %d past layout count %d", name, layout.Count(), layout.Count())
		}
	}
	checkBoundaries("regular", regSpec.Hash(), fix.regLayout, 0)
	checkBoundaries("copy-irregular", copySpec.Hash(), fix.copyLayout, fix.source.Keyframes[0])
}

// Seeks, worker handoffs / warm restarts, the Spec.Hash() claim guard, and
// fallback transitions (after DropKeyframes moves keyframes to dropped_keyframes)
// remain cache-safe and preserve exact sample-grid parity.
func TestAudioLayoutSeekHandoffClaimGuardAndFallbackSafety(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	r.addBudgetNode(t, "w2", 2, 2*playback.GiB, 2*playback.GiB)
	fix := makeIrregularAudioFixture(t, r)

	copySpec, err := playback.NewAudioSpec(fix.itemID, playback.AudioParams{
		SourceID:     fix.srcID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, fix.source)
	if err != nil {
		t.Fatal(err)
	}
	regSpec, err := playback.NewAudioSpec(fix.itemID, playback.AudioParams{
		SourceID:     fix.srcID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
	}, fix.source)
	if err != nil {
		t.Fatal(err)
	}

	fullSegs := store.NewPosix(t.TempDir())
	w1 := newLayoutAudioWorker(t, r, "w1", fix.films, fullSegs)
	_, state, errText := runQueuedAudioJobAt(t, r, w1, copySpec, psid(1), 0)
	if state != "done" || errText != nil {
		t.Fatalf("full irregular audio run failed: state=%q err=%v", state, errText)
	}

	// Claim guard: mutating AudioLayout in spec_json without updating spec_hash
	// leaves the job queued untouched rather than claiming or failing it.
	tampered := copySpec
	tampered.AudioLayout = regSpec.AudioLayout
	tamperedRaw, err := json.Marshal(tampered)
	if err != nil {
		t.Fatal(err)
	}
	var badID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
		VALUES ($1, $2, $3, 0, 0, $4, 0.05, $5, $6, 'audio') RETURNING id`,
		copySpec.Hash(), tamperedRaw, psid(9), playback.OutputVersion, playback.LightMemory, playback.MiB).Scan(&badID); err != nil {
		t.Fatal(err)
	}
	w2Segs := store.NewPosix(t.TempDir())
	w2 := newLayoutAudioWorker(t, r, "w2", fix.films, w2Segs)
	if got, ok, err := w2.claim(ctx); err != nil || ok {
		t.Fatalf("worker claimed audio job with mismatched AudioLayout: (%+v, %v, %v)", got, ok, err)
	}
	var badState string
	var badWorker, badErr *string
	if err := r.pool.QueryRow(ctx, "SELECT state, worker, error FROM transcode_jobs WHERE id = $1", badID).Scan(&badState, &badWorker, &badErr); err != nil {
		t.Fatal(err)
	}
	if badState != "queued" || badWorker != nil || badErr != nil {
		t.Fatalf("mismatched AudioLayout job was modified: state=%q worker=%v err=%v", badState, badWorker, badErr)
	}
	r.exec(t, "DELETE FROM transcode_jobs WHERE id = $1", badID)

	// Worker handoff + seek at irregular boundary start=2 produces 0-sample parity.
	_, state, errText = runQueuedAudioJobAt(t, r, w2, copySpec, psid(2), 2)
	if state != "done" || errText != nil {
		t.Fatalf("handoff seek run failed: state=%q err=%v", state, errText)
	}
	wantPTS := firstPacketPTS(t, fetchStoredPiece(t, ctx, fullSegs, copySpec.Hash(), -1), fetchStoredPiece(t, ctx, fullSegs, copySpec.Hash(), 2))
	gotPTS := firstPacketPTS(t, fetchStoredPiece(t, ctx, w2Segs, copySpec.Hash(), -1), fetchStoredPiece(t, ctx, w2Segs, copySpec.Hash(), 2))
	if gotPTS != wantPTS {
		t.Fatalf("irregular handoff seek seg 2 pts = %d, want %d (diff=%d)", gotPTS, wantPTS, gotPTS-wantPTS)
	}

	// Fallback transition: DropKeyframes empties keyframes and moves them to dropped_keyframes.
	dropped, err := w1.Sources.DropKeyframes(ctx, fix.srcID, fix.etag)
	if err != nil || !dropped {
		t.Fatalf("DropKeyframes = (%v, %v), want true", dropped, err)
	}
	// An in-flight fallback audio job pinned to the dropped irregular layout still
	// resolves DroppedKeyframes and matches the pre-drop segment boundaries exactly.
	fbSegs := store.NewPosix(t.TempDir())
	wFB := newLayoutAudioWorker(t, r, "w2", fix.films, fbSegs)
	_, state, errText = runQueuedAudioJobAt(t, r, wFB, copySpec, psid(3), 1)
	if state != "done" || errText != nil {
		t.Fatalf("fallback dropped-keyframe audio run failed: state=%q err=%v", state, errText)
	}
	wantFB := firstPacketPTS(t, fetchStoredPiece(t, ctx, fullSegs, copySpec.Hash(), -1), fetchStoredPiece(t, ctx, fullSegs, copySpec.Hash(), 1))
	gotFB := firstPacketPTS(t, fetchStoredPiece(t, ctx, fbSegs, copySpec.Hash(), -1), fetchStoredPiece(t, ctx, fbSegs, copySpec.Hash(), 1))
	if gotFB != wantFB {
		t.Fatalf("fallback irregular seg 1 pts = %d, want %d (diff=%d)", gotFB, wantFB, gotFB-wantFB)
	}

	// A new playback planned on the regular re-encode grid after DropKeyframes gets
	// a distinct hash and writes its own regular segments without colliding with copySpec.
	_, state, errText = runQueuedAudioJobAt(t, r, wFB, regSpec, psid(4), 0)
	if state != "done" || errText != nil {
		t.Fatalf("post-drop regular audio run failed: state=%q err=%v", state, errText)
	}
	if regSpec.Hash() == copySpec.Hash() {
		t.Fatal("post-drop regular spec collided with dropped irregular copy spec")
	}
	originDTS := int64(tsOffset) * audioRate
	regInit := fetchStoredPiece(t, ctx, fbSegs, regSpec.Hash(), -1)
	regSeg1 := fetchStoredPiece(t, ctx, fbSegs, regSpec.Hash(), 1)
	regBoundary := originDTS + int64(math.Ceil(float64(fix.regLayout.Starts[1])*audioRate/ticksPerSecond-1e-6))
	regPTS := firstPacketPTS(t, regInit, regSeg1)
	if regPTS < regBoundary || regPTS >= regBoundary+1024 {
		t.Fatalf("post-drop regular seg 1 pts %d outside [%d, %d)", regPTS, regBoundary, regBoundary+1024)
	}

	// A spec whose AudioLayout matches neither regular, active keyframes, nor dropped keyframes fails clearly.
	staleLayout := playback.Layout{Starts: []int64{0, 7 * ticksPerSecond, 14 * ticksPerSecond}, End: 20 * ticksPerSecond}
	staleSpec := copySpec.WithAudioLayout(staleLayout, 0)
	staleSegs := store.NewPosix(t.TempDir())
	wStale := newLayoutAudioWorker(t, r, "w1", fix.films, staleSegs)
	_, state, errText = runQueuedAudioJobAt(t, r, wStale, staleSpec, psid(5), 0)
	if state != "failed" || errText == nil || !strings.Contains(*errText, ErrAudioLayoutMismatch.Error()) {
		t.Fatalf("stale AudioLayout job ended state=%q err=%v, want failed with %q", state, errText, ErrAudioLayoutMismatch)
	}
	if _, err := staleSegs.Stat(ctx, pieceKey(staleSpec.Hash(), 0, 0)); err == nil {
		t.Fatalf("stale AudioLayout job unexpectedly stored segment 0")
	}
}

// A regular copied-video layout explicitly anchored at origin 0 and an unpinned
// regular re-encode (whose worker probes filmStart) share identical relative
// boundaries but must not collide when their effective origins differ.
func TestAudioLayoutZeroOriginVsProbedStartSeparation(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)

	mediaDir := t.TempDir()
	const filmName = "late_video_regular.mkv"
	filmPath := filepath.Join(mediaDir, filmName)
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-itsoffset", "0.500", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12.5",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
		"-c:a", "pcm_s16le", filmPath)

	info, err := os.Stat(filmPath)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, filmPath)
	if err != nil {
		t.Fatal(err)
	}
	readingRaw, err := json.Marshal(probe.Reading())
	if err != nil {
		t.Fatal(err)
	}
	films := store.NewPosix(mediaDir)
	stat, err := films.Stat(ctx, filmName)
	if err != nil {
		t.Fatal(err)
	}

	const durationTicks = 12 * ticksPerSecond
	keyframes := []int64{0, 4 * ticksPerSecond, 8 * ticksPerSecond}
	seq := time.Now().UnixNano() % 1_000_000_000_000
	itemID := fmt.Sprintf("00000000-0000-0000-4000-%012d", seq)
	srcID := fmt.Sprintf("00000000-0000-0000-5000-%012d", seq)
	readingID := fmt.Sprintf("00000000-0000-0000-6000-%012d", seq)
	r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
	r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
		VALUES ($1::uuid, $2::uuid, $3, $4, 'films', $5, 'present')`, srcID, itemID, filmName, stat.ETag, info.Size())
	r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms, keyframes, video_end, keyframe_state)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', 'mkv', $4::jsonb, $5, 0, $6, $7, 'read')`,
		readingID, srcID, stat.ETag, string(readingRaw), durationTicks/10_000, keyframes, durationTicks)
	r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)

	src := playback.Source{
		ID:           strings.ReplaceAll(srcID, "-", ""),
		ETag:         stat.ETag,
		RunTimeTicks: durationTicks,
		Streams:      probe.Reading().Streams(),
		Keyframes:    keyframes,
		VideoEnd:     durationTicks,
	}
	reencodeProbed, err := playback.NewAudioSpec(strings.ReplaceAll(itemID, "-", ""), playback.AudioParams{
		SourceID:     src.ID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
	}, src)
	if err != nil {
		t.Fatal(err)
	}
	copyZero, err := playback.NewAudioSpec(strings.ReplaceAll(itemID, "-", ""), playback.AudioParams{
		SourceID:     src.ID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, src)
	if err != nil {
		t.Fatal(err)
	}
	if reencodeProbed.AudioLayout != copyZero.AudioLayout {
		t.Fatalf("expected identical relative layout fingerprints: %s vs %s", reencodeProbed.AudioLayout, copyZero.AudioLayout)
	}
	if reencodeProbed.Hash() == copyZero.Hash() {
		t.Fatalf("unpinned re-encode and explicit zero-origin copy collided on hash %s", copyZero.Hash())
	}

	videoStart, _, err := filmStart(ctx, filmPath)
	if err != nil {
		t.Fatal(err)
	}
	if videoStart < 0.4 {
		t.Fatalf("expected late video start near 0.5s, got %.3fs", videoStart)
	}

	segs := store.NewPosix(t.TempDir())
	w := newLayoutAudioWorker(t, r, "w1", films, segs)

	copyID, state, errText := runQueuedAudioJobAt(t, r, w, copyZero, psid(1), 0)
	if state != "done" || errText != nil {
		t.Fatalf("copyZero audio job failed: state=%q err=%v", state, errText)
	}
	reencID, state, errText := runQueuedAudioJobAt(t, r, w, reencodeProbed, psid(2), 0)
	if state != "done" || errText != nil {
		t.Fatalf("reencodeProbed audio job failed: state=%q err=%v", state, errText)
	}
	if copyID == reencID {
		t.Fatalf("expected distinct job rows for explicit zero origin vs probed origin, both got %d", copyID)
	}

	// Confirm Postgres jsonb preserved explicit 0 vs omitted origin.
	var hasCopyOrigin, hasReencOrigin bool
	if err := r.pool.QueryRow(ctx, `SELECT spec ? 'AudioOriginTicks' FROM transcode_jobs WHERE id = $1`, copyID).Scan(&hasCopyOrigin); err != nil {
		t.Fatal(err)
	}
	if err := r.pool.QueryRow(ctx, `SELECT spec ? 'AudioOriginTicks' FROM transcode_jobs WHERE id = $1`, reencID).Scan(&hasReencOrigin); err != nil {
		t.Fatal(err)
	}
	if !hasCopyOrigin || hasReencOrigin {
		t.Fatalf("spec jsonb AudioOriginTicks presence: copy=%v reencode=%v, want true/false", hasCopyOrigin, hasReencOrigin)
	}

	// copyZero must stay anchored at 0.0s (not overridden by filmStart=0.5s).
	copyPTS := firstPacketPTS(t, fetchStoredPiece(t, ctx, segs, copyZero.Hash(), -1), fetchStoredPiece(t, ctx, segs, copyZero.Hash(), 1))
	zeroBoundary := int64(tsOffset)*audioRate + 4*audioRate
	if copyPTS < zeroBoundary || copyPTS >= zeroBoundary+1024 {
		t.Fatalf("copyZero seg 1 pts %d outside [%d, %d) (origin 0.0s violated)", copyPTS, zeroBoundary, zeroBoundary+1024)
	}

	// reencodeProbed must be anchored at probed filmStart (~0.5s, not 0.0s).
	reencPTS := firstPacketPTS(t, fetchStoredPiece(t, ctx, segs, reencodeProbed.Hash(), -1), fetchStoredPiece(t, ctx, segs, reencodeProbed.Hash(), 1))
	probedOriginDTS := int64(tsOffset)*audioRate + int64(math.Round(videoStart*audioRate))
	probedBoundary := probedOriginDTS + 4*audioRate
	if reencPTS < probedBoundary || reencPTS >= probedBoundary+1024 {
		t.Fatalf("reencodeProbed seg 1 pts %d outside [%d, %d) (probed origin %.3fs violated)", reencPTS, probedBoundary, probedBoundary+1024, videoStart)
	}
	if copyPTS == reencPTS {
		t.Fatalf("zero-origin copy and probed-origin re-encode produced identical seg 1 pts %d", copyPTS)
	}
}

// Re-encode specs work on a 23.976 fps MP4 whose measured video length has a
// sub-millisecond fraction and on an untagged MKV where audio runs 7 s past the
// picture, because builder and worker derive the layout from LengthMs and hash
// End in whole milliseconds.
func TestAudioLayoutReencodeSubMsMP4AndAudioOutlastsVideo(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()

	t.Run("23.976fps MP4 sub-millisecond measured end", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
		mediaDir := t.TempDir()
		const filmName = "ntsc_subms.mp4"
		filmPath := filepath.Join(mediaDir, filmName)
		data := testenv.FFmpegFixture(t, ".mp4",
			"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24000/1001",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=21",
			"-frames:v", "500", "-shortest",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "96",
			"-c:a", "aac", "-b:a", "128k")
		if err := os.WriteFile(filmPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filmPath)
		if err != nil {
			t.Fatal(err)
		}
		probe, err := library.ProbeInput(ctx, filmPath)
		if err != nil {
			t.Fatal(err)
		}
		readingRaw, err := json.Marshal(probe.Reading())
		if err != nil {
			t.Fatal(err)
		}
		films := store.NewPosix(mediaDir)
		stat, err := films.Stat(ctx, filmName)
		if err != nil {
			t.Fatal(err)
		}
		keyframes, err := library.ReadKeyframes(ctx, films, filmName, info.Size(), "mp4")
		if err != nil {
			t.Fatal(err)
		}
		videoEnd, err := library.ReadVideoEnd(ctx, filmPath, keyframes[len(keyframes)-1])
		if err != nil {
			t.Fatal(err)
		}
		lengthTicks := videoEnd - keyframes[0]
		if lengthTicks%10_000 == 0 {
			t.Fatalf("expected sub-millisecond MP4 length, got %d ticks", lengthTicks)
		}
		lengthMs := lengthTicks / 10_000
		seq := time.Now().UnixNano() % 1_000_000_000_000
		itemID := fmt.Sprintf("00000000-0000-0000-7000-%012d", seq)
		srcID := fmt.Sprintf("00000000-0000-0000-8000-%012d", seq)
		readingID := fmt.Sprintf("00000000-0000-0000-9000-%012d", seq)
		r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
		r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
			VALUES ($1::uuid, $2::uuid, $3, $4, 'films', $5, 'present')`, srcID, itemID, filmName, stat.ETag, info.Size())
		r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms, keyframes, video_end, keyframe_state)
			VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', 'mp4', $4::jsonb, $5, 0, $6, $7, 'read')`,
			readingID, srcID, stat.ETag, string(readingRaw), lengthMs, keyframes, videoEnd)
		r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)

		src := playback.Source{
			ID:           strings.ReplaceAll(srcID, "-", ""),
			ETag:         stat.ETag,
			RunTimeTicks: lengthMs * 10_000,
			Streams:      probe.Reading().Streams(),
		}
		// Pin the raw sub-millisecond measured layout as reencode.go constructs it.
		rawPlanLayout := playback.EncodedLayout(lengthTicks)
		audioSpec, err := playback.NewAudioSpec(strings.ReplaceAll(itemID, "-", ""), playback.AudioParams{
			SourceID:     src.ID,
			AudioIndex:   1,
			AudioBitrate: 128_000,
			LengthMs:     lengthMs,
		}, src)
		if err != nil {
			t.Fatal(err)
		}
		audioSpec.AudioLayout = rawPlanLayout.Fingerprint()

		segs := store.NewPosix(t.TempDir())
		w := newLayoutAudioWorker(t, r, "w1", films, segs)
		_, state, errText := runQueuedAudioJobAt(t, r, w, audioSpec, psid(1), 0)
		if state != "done" || errText != nil {
			t.Fatalf("sub-ms MP4 audio job failed: state=%q err=%v", state, errText)
		}
		for n := -1; n < rawPlanLayout.Count(); n++ {
			if _, err := segs.Stat(ctx, pieceKey(audioSpec.Hash(), 0, n)); err != nil {
				t.Errorf("missing piece %d of %d: %v", n, rawPlanLayout.Count(), err)
			}
		}
	})

	t.Run("untagged MKV where audio outlasts video by 7s", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
		mediaDir := t.TempDir()
		const filmName = "long_audio_untagged.mkv"
		filmPath := filepath.Join(mediaDir, filmName)
		data := testenv.FFmpegFixture(t, ".mkv",
			"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=20",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=27",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
			"-c:a", "pcm_s16le")
		if err := os.WriteFile(filmPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filmPath)
		if err != nil {
			t.Fatal(err)
		}
		probe, err := library.ProbeInput(ctx, filmPath)
		if err != nil {
			t.Fatal(err)
		}
		reading := probe.Reading()
		// Clear per-stream duration tags to simulate an untagged MKV where
		// container length reflects the 27 s audio stream while video ends at 20 s.
		if reading.Picture != nil {
			reading.Picture.LengthMs = 0
		}
		readingRaw, err := json.Marshal(reading)
		if err != nil {
			t.Fatal(err)
		}
		films := store.NewPosix(mediaDir)
		stat, err := films.Stat(ctx, filmName)
		if err != nil {
			t.Fatal(err)
		}
		seq := time.Now().UnixNano() % 1_000_000_000_000
		itemID := fmt.Sprintf("00000000-0000-0000-a000-%012d", seq)
		srcID := fmt.Sprintf("00000000-0000-0000-b000-%012d", seq)
		readingID := fmt.Sprintf("00000000-0000-0000-c000-%012d", seq)
		r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
		r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
			VALUES ($1::uuid, $2::uuid, $3, $4, 'films', $5, 'present')`, srcID, itemID, filmName, stat.ETag, info.Size())
		r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms)
			VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', 'mkv', $4::jsonb, 27000, 0)`,
			readingID, srcID, stat.ETag, string(readingRaw))
		r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)

		src := playback.Source{
			ID:           strings.ReplaceAll(srcID, "-", ""),
			ETag:         stat.ETag,
			RunTimeTicks: 27 * ticksPerSecond,
			Streams:      reading.Streams(),
		}
		audioSpec, err := playback.NewAudioSpec(strings.ReplaceAll(itemID, "-", ""), playback.AudioParams{
			SourceID:     src.ID,
			AudioIndex:   1,
			AudioBitrate: 128_000,
			LengthMs:     20_000,
		}, src)
		if err != nil {
			t.Fatal(err)
		}
		if audioSpec.LengthMs != 20_000 {
			t.Fatalf("audioSpec.LengthMs = %d, want 20000", audioSpec.LengthMs)
		}

		segs := store.NewPosix(t.TempDir())
		w := newLayoutAudioWorker(t, r, "w1", films, segs)
		_, state, errText := runQueuedAudioJobAt(t, r, w, audioSpec, psid(1), 0)
		if state != "done" || errText != nil {
			t.Fatalf("untagged MKV audio job failed: state=%q err=%v", state, errText)
		}
		for n := -1; n < 5; n++ {
			if _, err := segs.Stat(ctx, pieceKey(audioSpec.Hash(), 0, n)); err != nil {
				t.Errorf("missing expected segment %d: %v", n, err)
			}
		}
		if _, err := segs.Stat(ctx, pieceKey(audioSpec.Hash(), 0, 5)); err == nil {
			t.Fatalf("unexpected segment 5 stored past 20 s picture length")
		}
	})
}

// A copied-video source whose first keyframe is non-zero exercises both the
// worker's pinned-origin anchor and its rejection of a mismatched origin.
func TestAudioLayoutNonZeroFirstKeyframe(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)

	mediaDir := t.TempDir()
	const filmName = "nonzero_kf.mkv"
	filmPath := filepath.Join(mediaDir, filmName)
	data := testenv.FFmpegFixture(t, ".mkv",
		"-itsoffset", "0.500", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=20",
		"-itsoffset", "0.500", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=20",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-x264-params", "scenecut=0:keyint=600:min-keyint=1",
		"-force_key_frames", "0,5,11,16",
		"-c:a", "pcm_s16le")
	if err := os.WriteFile(filmPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filmPath)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, filmPath)
	if err != nil {
		t.Fatal(err)
	}
	readingRaw, err := json.Marshal(probe.Reading())
	if err != nil {
		t.Fatal(err)
	}
	films := store.NewPosix(mediaDir)
	stat, err := films.Stat(ctx, filmName)
	if err != nil {
		t.Fatal(err)
	}
	keyframes, err := library.ReadKeyframes(ctx, films, filmName, info.Size(), "mkv")
	if err != nil {
		t.Fatal(err)
	}
	if len(keyframes) < 4 || keyframes[0] == 0 {
		t.Fatalf("expected non-zero first keyframe, got %v", keyframes)
	}
	videoEnd, err := library.ReadVideoEnd(ctx, filmPath, keyframes[len(keyframes)-1])
	if err != nil {
		t.Fatal(err)
	}
	seq := time.Now().UnixNano() % 1_000_000_000_000
	itemID := fmt.Sprintf("00000000-0000-0000-d000-%012d", seq)
	srcID := fmt.Sprintf("00000000-0000-0000-e000-%012d", seq)
	readingID := fmt.Sprintf("00000000-0000-0000-f000-%012d", seq)
	r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
	r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
		VALUES ($1::uuid, $2::uuid, $3, $4, 'films', $5, 'present')`, srcID, itemID, filmName, stat.ETag, info.Size())
	r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms, keyframes, video_end, keyframe_state)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', 'mkv', $4::jsonb, $5, 0, $6, $7, 'read')`,
		readingID, srcID, stat.ETag, string(readingRaw), (videoEnd-keyframes[0])/10_000, keyframes, videoEnd)
	r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)

	src := playback.Source{
		ID:           strings.ReplaceAll(srcID, "-", ""),
		ETag:         stat.ETag,
		RunTimeTicks: videoEnd - keyframes[0],
		Streams:      probe.Reading().Streams(),
		Keyframes:    keyframes,
		VideoEnd:     videoEnd,
	}
	copyLayout, ok := playback.CopyLayout(keyframes, videoEnd-keyframes[0])
	if !ok {
		t.Fatalf("CopyLayout failed for keyframes=%v videoEnd=%d", keyframes, videoEnd)
	}
	copySpec, err := playback.NewAudioSpec(strings.ReplaceAll(itemID, "-", ""), playback.AudioParams{
		SourceID:     src.ID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, src)
	if err != nil {
		t.Fatal(err)
	}
	segs := store.NewPosix(t.TempDir())
	w := newLayoutAudioWorker(t, r, "w1", films, segs)
	_, state, errText := runQueuedAudioJobAt(t, r, w, copySpec, psid(1), 0)
	if state != "done" || errText != nil {
		t.Fatalf("non-zero-origin copy audio job failed: state=%q err=%v", state, errText)
	}
	originDTS := int64(tsOffset)*audioRate + int64(math.Round(float64(keyframes[0])*audioRate/ticksPerSecond))
	initPath := fetchStoredPiece(t, ctx, segs, copySpec.Hash(), -1)
	for n := 1; n < copyLayout.Count(); n++ {
		startTicks, _ := copyLayout.Segment(n)
		boundary := originDTS + int64(math.Ceil(float64(startTicks)*audioRate/ticksPerSecond-1e-6))
		pts := firstPacketPTS(t, initPath, fetchStoredPiece(t, ctx, segs, copySpec.Hash(), n))
		if pts < boundary || pts >= boundary+1024 {
			t.Errorf("seg %d first pts %d outside [%d, %d)", n, pts, boundary, boundary+1024)
		}
	}

	// Wrong origin (0 instead of non-zero keyframes[0]) must fail with ErrAudioLayoutMismatch.
	wrongOrigin := copySpec.WithAudioLayout(copyLayout, 0)
	badSegs := store.NewPosix(t.TempDir())
	wBad := newLayoutAudioWorker(t, r, "w1", films, badSegs)
	_, state, errText = runQueuedAudioJobAt(t, r, wBad, wrongOrigin, psid(2), 0)
	if state != "failed" || errText == nil || !strings.Contains(*errText, ErrAudioLayoutMismatch.Error()) {
		t.Fatalf("mismatched origin job ended state=%q err=%v, want failed with %q", state, errText, ErrAudioLayoutMismatch)
	}
}

// A momentary rescan (ErrUnchecked) during keyframe lookup returns a retryable
// error matching the muxed path instead of failing with ErrAudioLayoutMismatch.
func TestAudioLayoutUncheckedSourceRetries(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	fix := makeIrregularAudioFixture(t, r)
	copySpec, err := playback.NewAudioSpec(fix.itemID, playback.AudioParams{
		SourceID:     fix.srcID,
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, fix.source)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE media_sources SET checked_token = NULL WHERE id = $1::uuid`, fix.srcID)
	w := newLayoutAudioWorker(t, r, "w1", fix.films, store.NewPosix(t.TempDir()))
	_, err = w.resolveAudioLayout(ctx, fix.srcID, copySpec, fix.source)
	if err == nil {
		t.Fatal("expected error when source is unchecked")
	}
	if _, again := whose(err, w.Scratch); !again {
		t.Fatalf("resolveAudioLayout on unchecked source returned %v (again=false), want retryable error (again=true)", err)
	}
}
