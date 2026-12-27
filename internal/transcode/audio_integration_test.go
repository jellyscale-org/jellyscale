//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func runAudioFixture(t *testing.T, path string, spec playback.Spec, layout playback.Layout, videoStart float64, start int) string {
	t.Helper()
	dir := t.TempDir()
	cmd, err := AudioCommand(context.Background(), path, spec, layout, videoStart, start)
	if err != nil {
		t.Fatalf("AudioCommand(start=%d): %v", start, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tail, coalesceErr := coalesceAudioDir(stdout, dir, layout, videoStart, start, nil)
	if coalesceErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := cmd.Wait()
	if coalesceErr != nil {
		t.Fatalf("coalesceAudioDir(start=%d): %v (stderr: %s)", start, coalesceErr, stderr.String())
	}
	if waitErr != nil {
		t.Fatalf("audio ffmpeg(start=%d): %v (stderr: %s)", start, waitErr, stderr.String())
	}
	if tail != nil && len(tail.samples) > 0 {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(tail.seg)+".m4s"), tail.bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func firstPacketPTS(t *testing.T, initPath, segPath string) int64 {
	t.Helper()
	joined := join(t, initPath, segPath)
	out := strings.TrimSpace(run(t, "ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "packet=pts", "-read_intervals", "%+#1", "-of", "csv=p=0", joined))
	pts, err := strconv.ParseInt(strings.Split(out, "\n")[0], 10, 64)
	if err != nil {
		t.Fatalf("parse pts %q: %v", out, err)
	}
	return pts
}

func TestAudioOnlyProducerAlignmentAndWarmRestartParity(t *testing.T) {
	testenv.FFmpeg(t)
	srcDir := t.TempDir()
	latePath := filepath.Join(srcDir, "late.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-itsoffset", "7.055", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24000/1001:duration=24",
		"-itsoffset", "7.508", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=23.5475",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "pcm_s16le", latePath)

	videoStart, _, err := filmStart(context.Background(), latePath)
	if err != nil {
		t.Fatal(err)
	}
	layout := playback.EncodedLayout(24 * ticksPerSecond)
	originSamples := int64(math.Round(videoStart * audioRate))
	originDTS := int64(tsOffset)*audioRate + originSamples

	// 1. AAC re-encode across late-starting audio (+459 ms gap).
	aacSpec := playback.Spec{
		Source:              "late-src",
		ETag:                "e1",
		AudioIndex:          1,
		AudioBitrate:        128_000,
		AudioEncode:         "aac",
		AudioEncodeChannels: 2,
		AudioOnly:           true,
	}
	fullDir := runAudioFixture(t, latePath, aacSpec, layout, videoStart, 0)
	fullInit := filepath.Join(fullDir, "init.mp4")

	// Exact segment count parity, single moof/mdat per segment, and [0, +1 frame) alignment.
	for n := range layout.Count() {
		segPath := filepath.Join(fullDir, strconv.Itoa(n)+".m4s")
		data, err := os.ReadFile(segPath)
		if err != nil {
			t.Fatalf("missing segment %d: %v", n, err)
		}
		if moofs, mdats := countTopBoxes(data, "moof"), countTopBoxes(data, "mdat"); moofs != 1 || mdats != 1 {
			t.Errorf("seg %d has %d moof and %d mdat, want 1 and 1", n, moofs, mdats)
		}
		pts := firstPacketPTS(t, fullInit, segPath)
		if n == 0 {
			if pts != originDTS-1024 {
				t.Errorf("seg 0 first pts = %d, want priming frame %d", pts, originDTS-1024)
			}
			continue
		}
		startTicks, _ := layout.Segment(n)
		boundary := originDTS + int64(math.Ceil(float64(startTicks)*audioRate/ticksPerSecond-1e-6))
		if pts < boundary || pts >= boundary+1024 {
			t.Errorf("seg %d first pts %d outside [%d, %d) (drift=%.3f ms)",
				n, pts, boundary, boundary+1024, float64(pts-boundary)*1000/audioRate)
		}
	}

	// Verify odd and even warm restarts achieve 0-sample exact grid parity.
	for _, start := range []int{1, 2, 3, 5} {
		restartDir := runAudioFixture(t, latePath, aacSpec, layout, videoStart, start)
		wantPTS := firstPacketPTS(t, fullInit, filepath.Join(fullDir, strconv.Itoa(start)+".m4s"))
		gotPTS := firstPacketPTS(t, filepath.Join(restartDir, "init.mp4"), filepath.Join(restartDir, strconv.Itoa(start)+".m4s"))
		if gotPTS != wantPTS {
			t.Errorf("AAC restart start=%d first pts = %d, want %d (diff=%d)", start, gotPTS, wantPTS, gotPTS-wantPTS)
		}
	}

	// Verify the late-audio gap in segment 0 is digital silence.
	joinedSeg0 := join(t, fullInit, filepath.Join(fullDir, "0.m4s"))
	pcmPath := filepath.Join(t.TempDir(), "seg0.pcm")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-i", joinedSeg0, "-ac", "1", "-ar", "48000", "-f", "s16le", pcmPath)
	pcm, err := os.ReadFile(pcmPath)
	if err != nil {
		t.Fatal(err)
	}
	// First 200 ms after priming frame must be silent (gap is ~459 ms).
	for i := 1024; i < 1024+9600 && (i*2+1) < len(pcm); i++ {
		sample := int16(binary.LittleEndian.Uint16(pcm[i*2:]))
		if sample != 0 {
			t.Fatalf("expected digital silence in late-audio gap, got sample %d at %d", sample, i)
		}
	}

	// 2. E-AC-3 re-encode alignment and 0-sample warm-restart parity.
	eac3Spec := aacSpec
	eac3Spec.AudioEncode = "eac3"
	eac3Spec.AudioBitrate = 192_000
	eac3Full := runAudioFixture(t, latePath, eac3Spec, layout, videoStart, 0)
	eac3Restart := runAudioFixture(t, latePath, eac3Spec, layout, videoStart, 1)
	wantE := firstPacketPTS(t, filepath.Join(eac3Full, "init.mp4"), filepath.Join(eac3Full, "1.m4s"))
	gotE := firstPacketPTS(t, filepath.Join(eac3Restart, "init.mp4"), filepath.Join(eac3Restart, "1.m4s"))
	if gotE != wantE {
		t.Errorf("E-AC-3 restart start=1 first pts = %d, want %d (diff=%d)", gotE, wantE, gotE-wantE)
	}

	// 3. Misaligned copied audio must be refused with ErrAudioCopyMisaligned.
	copySpec := playback.Spec{
		Source:     "late-src",
		ETag:       "e1",
		AudioIndex: 1,
		AudioCopy:  "pcm_s16le",
		AudioOnly:  true,
	}
	if _, err := AudioCommand(context.Background(), latePath, copySpec, layout, videoStart, 0); !errors.Is(err, ErrAudioCopyMisaligned) {
		t.Fatalf("AudioCommand on misaligned copied audio = %v, want ErrAudioCopyMisaligned", err)
	}

	// 4. Irregular copy layout cuts strictly within [0, +1 frame).
	irregular := playback.Layout{
		Starts: []int64{0, 42_500_000, 97_500_000, 151_250_000},
		End:    20 * ticksPerSecond,
	}
	irrDir := runAudioFixture(t, latePath, aacSpec, irregular, videoStart, 0)
	irrInit := filepath.Join(irrDir, "init.mp4")
	for n := 1; n < irregular.Count(); n++ {
		startTicks, _ := irregular.Segment(n)
		boundary := originDTS + int64(math.Ceil(float64(startTicks)*audioRate/ticksPerSecond-1e-6))
		pts := firstPacketPTS(t, irrInit, filepath.Join(irrDir, strconv.Itoa(n)+".m4s"))
		if pts < boundary || pts >= boundary+1024 {
			t.Errorf("irregular seg %d pts %d outside [%d, %d)", n, pts, boundary, boundary+1024)
		}
	}

	// 5. Early-starting audio trimmed to video_start.
	earlyPath := filepath.Join(srcDir, "early.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-itsoffset", "0.5", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24000/1001:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8.5",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "pcm_s16le", earlyPath)
	earlyStart, _, err := filmStart(context.Background(), earlyPath)
	if err != nil {
		t.Fatal(err)
	}
	earlyLayout := playback.EncodedLayout(8 * ticksPerSecond)
	earlyDir := runAudioFixture(t, earlyPath, aacSpec, earlyLayout, earlyStart, 0)
	earlyOrigin := int64(tsOffset)*audioRate + int64(math.Round(earlyStart*audioRate))
	if pts := firstPacketPTS(t, filepath.Join(earlyDir, "init.mp4"), filepath.Join(earlyDir, "0.m4s")); pts != earlyOrigin-1024 {
		t.Errorf("early audio seg 0 first pts = %d, want priming frame %d", pts, earlyOrigin-1024)
	}
}

func TestAudioJobWorkerEndToEnd(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)

	mediaDir := t.TempDir()
	filmPath := filepath.Join(mediaDir, "film.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "pcm_s16le", filmPath)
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
	var reading media.Reading
	if err := json.Unmarshal(readingRaw, &reading); err != nil {
		t.Fatal(err)
	}
	films := store.NewPosix(mediaDir)
	stat, err := films.Stat(ctx, "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	etag := stat.ETag
	itemID, srcID := "00000000-0000-0000-0000-000000000101", "00000000-0000-0000-0000-000000000201"
	r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
	r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
		VALUES ($1::uuid, $2::uuid, 'film.mkv', $3, 'films', $4, 'present')`, srcID, itemID, etag, info.Size())
	readingID := "00000000-0000-0000-0000-000000000301"
	r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', 'mkv', $4::jsonb, $5, 0)`, readingID, srcID, etag, string(readingRaw), probe.RunTimeTicks/10_000)
	r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)

	audioSpec := playback.Spec{
		Item:                strings.ReplaceAll(itemID, "-", ""),
		Source:              strings.ReplaceAll(srcID, "-", ""),
		ETag:                etag,
		AudioIndex:          1,
		AudioBitrate:        128_000,
		AudioEncode:         "aac",
		AudioEncodeChannels: 2,
		AudioOnly:           true,
	}
	j := r.jobs(t)
	admit, err := j.Reserve(ctx, Reservation{
		Spec:     audioSpec,
		Start:    0,
		Segments: 3,
		Viewer:   Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: "dev-1", Item: audioSpec.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || admit.Reason != "" || admit.JobID == 0 {
		t.Fatalf("Reserve(audio) = (%+v, %v), want admitted", admit, err)
	}
	if got := r.jobKind(t, admit.JobID); got != jobKindAudio {
		t.Fatalf("Reserve job kind = %q, want %q", got, jobKindAudio)
	}
	// Promote reservation as the first media ask does.
	r.exec(t, "UPDATE transcode_jobs SET reserved = false WHERE id = $1", admit.JobID)

	segs := store.NewPosix(t.TempDir())
	w := &Worker{
		Pool:          r.pool,
		Sources:       &library.Sources{Pool: r.pool, Made: "made"},
		Segments:      segs,
		SegmentsURI:   "made",
		Media:         func(string) (store.Store, error) { return films, nil },
		ID:            "w1",
		Cores:         2,
		MemoryBudget:  2 * playback.GiB,
		ScratchBudget: 2 * playback.GiB,
		Scratch:       t.TempDir(),
		Log:           r.log,
		NoSweep:       true,
		NoAssetSweep:  true,
	}
	job, ok, err := w.claim(ctx)
	if err != nil || !ok || job.ID != admit.JobID || job.Kind != jobKindAudio {
		t.Fatalf("claim = (%+v, %v, %v), want audio job %d", job, ok, err, admit.JobID)
	}
	job.progress = w.track(job)
	defer w.untrack(job.ID)
	w.run(ctx, job)

	var state string
	var errText *string
	if err := r.pool.QueryRow(ctx, "SELECT state, error FROM transcode_jobs WHERE id = $1", job.ID).Scan(&state, &errText); err != nil {
		t.Fatal(err)
	}
	if state != "done" || errText != nil {
		t.Fatalf("audio job ended state=%q error=%v, want done", state, errText)
	}
	for n := -1; n < 3; n++ {
		if _, err := segs.Stat(ctx, pieceKey(audioSpec.Hash(), 0, n)); err != nil {
			t.Errorf("missing stored audio piece %d: %v", n, err)
		}
	}
}

func TestAudioJobAdmissionLimitsAndVideoNonInterference(t *testing.T) {
	ctx := context.Background()
	audioSpec := playback.Spec{
		Source:              "src-limit",
		ETag:                "etag-limit",
		AudioIndex:          1,
		AudioBitrate:        128_000,
		AudioEncode:         "aac",
		AudioEncodeChannels: 2,
		AudioOnly:           true,
	}
	memNeed, scratchNeed, err := audioSpec.Price()
	if err != nil {
		t.Fatal(err)
	}

	// 1. CPU limit rejects audio when cores are saturated.
	t.Run("cpu saturated", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", audioSpec.Cost()-0.01, playback.GiB, playback.GiB)
		admit, err := r.jobs(t).LookAt(ctx, audioSpec, 0, r.user, "d1")
		if err != nil || admit.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("LookAt = (%+v, %v), want NoWorkerHoldsIt", admit, err)
		}
	})

	// 2. Memory limit rejects audio when memory budget is saturated.
	t.Run("memory saturated", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 2, memNeed-1, playback.GiB)
		admit, err := r.jobs(t).LookAt(ctx, audioSpec, 0, r.user, "d1")
		if err != nil || admit.Reason != playback.NoWorkerHasTheMemory {
			t.Fatalf("LookAt = (%+v, %v), want NoWorkerHasTheMemory", admit, err)
		}
	})

	// 3. Scratch limit rejects audio when storage budget is saturated.
	t.Run("scratch saturated", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 2, playback.GiB, scratchNeed-1)
		admit, err := r.jobs(t).LookAt(ctx, audioSpec, 0, r.user, "d1")
		if err != nil || admit.Reason != playback.NoWorkerHasTheScratch {
			t.Fatalf("LookAt = (%+v, %v), want NoWorkerHasTheScratch", admit, err)
		}
	})

	// 4. Network pacing bound (audioBound = 8) rejects 9th audio job while allowing video.
	t.Run("network pacing bound", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 4, 4*playback.GiB, 4*playback.GiB)
		for i := range audioBound {
			s := audioSpec
			s.Source = fmt.Sprintf("src-%d", i)
			raw, _ := json.Marshal(s)
			r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
				VALUES ($1, $2, $3, 0, 0, $4, 'running', 'w1', now() + interval '1 hour', $5, $6, $7, 'audio')`,
				s.Hash(), raw, fmt.Sprintf("o-%d", i), playback.OutputVersion, s.Cost(), memNeed, scratchNeed)
		}
		admit, err := r.jobs(t).LookAt(ctx, audioSpec, 0, r.user, "d1")
		if err != nil || admit.Reason != playback.NoWorkerWithFreeCores || !strings.Contains(admit.Text, "audio jobs") {
			t.Fatalf("LookAt(9th audio) = (%+v, %v), want NoWorkerWithFreeCores mentioning audio jobs", admit, err)
		}
		video := r.costSpec(t, "sdr1080")
		vAdmit, err := r.jobs(t).LookAt(ctx, video, 0, r.user, "d2")
		if err != nil || vAdmit.Reason != "" {
			t.Fatalf("LookAt(video beside %d audio jobs) = (%+v, %v), want admitted", audioBound, vAdmit, err)
		}
	})

	// 5. Claim priority: muxed viewer job queued after audio job is claimed first.
	t.Run("muxed claimed before audio", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 4, 4*playback.GiB, 4*playback.GiB)
		w := &Worker{Pool: r.pool, ID: "w1", Cores: 4, Log: r.log}
		audioRaw, _ := json.Marshal(audioSpec)
		var audioID int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind, created_at)
			VALUES ($1, $2, 'a-owner', 0, 0, $3, $4, $5, $6, 'audio', now() - interval '2 seconds') RETURNING id`,
			audioSpec.Hash(), audioRaw, playback.OutputVersion, audioSpec.Cost(), memNeed, scratchNeed).Scan(&audioID); err != nil {
			t.Fatal(err)
		}
		muxedSpec := r.costSpec(t, "sdr1080")
		muxedID := r.addJob(t, muxedSpec, "queued", "", false, 0)
		got, ok, err := w.claim(ctx)
		if err != nil || !ok || got.ID != muxedID || got.Kind != jobKindMuxed {
			t.Fatalf("claim = (%+v, %v, %v), want muxed job %d first", got, ok, err, muxedID)
		}
		// Next claim picks up the audio job cleanly.
		got, ok, err = w.claim(ctx)
		if err != nil || !ok || got.ID != audioID || got.Kind != jobKindAudio {
			t.Fatalf("second claim = (%+v, %v, %v), want audio job %d", got, ok, err, audioID)
		}
	})

	// 6. Kind mismatch (muxed spec labeled kind='audio') is released untouched.
	t.Run("kind mismatch released", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 4, 4*playback.GiB, 4*playback.GiB)
		w := &Worker{Pool: r.pool, ID: "w1", Cores: 4, Log: r.log}
		muxedSpec := r.costSpec(t, "sdr1080")
		raw, _ := json.Marshal(muxedSpec)
		var id int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
			VALUES ($1, $2, 'bad-kind', 0, 0, $3, $4, $5, $6, 'audio') RETURNING id`,
			muxedSpec.Hash(), raw, playback.OutputVersion, muxedSpec.Cost(), 850*playback.MiB, 100*playback.MiB).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := w.claim(ctx); err != nil || ok {
			t.Fatalf("worker claimed kind-mismatched job: (%+v, %v, %v)", got, ok, err)
		}
		var state string
		var worker, errText *string
		if err := r.pool.QueryRow(ctx, "SELECT state, worker, error FROM transcode_jobs WHERE id = $1", id).Scan(&state, &worker, &errText); err != nil {
			t.Fatal(err)
		}
		if state != "queued" || worker != nil || errText != nil {
			t.Fatalf("kind-mismatched job = (state=%q worker=%v error=%v), want untouched queued", state, worker, errText)
		}
	})

	// 7. Audio slowness never trips jobsAtRealTime() for video claims.
	t.Run("audio ignored by realtime guard", func(t *testing.T) {
		w := &Worker{ID: "w1"}
		p := w.track(claimed{ID: 1, Spec: audioSpec})
		p.began = time.Now().Add(-10 * time.Second)
		p.addFilm(1.0) // 0.1x speed
		if !w.jobsAtRealTime() {
			t.Fatal("slow audio job must not trip jobsAtRealTime guard")
		}
	})

	// Queued audio does not block muxed helpers when worker is at audioBound.
	t.Run("queued audio does not block helper at audio bound", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 4, 4*playback.GiB, 4*playback.GiB)
		w := &Worker{Pool: r.pool, ID: "w1", Cores: 4, Log: r.log}
		for i := range audioBound {
			s := audioSpec
			s.Source = fmt.Sprintf("src-n4-%d", i)
			raw, _ := json.Marshal(s)
			r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
				VALUES ($1, $2, $3, 0, 0, $4, 'running', 'w1', now() + interval '1 hour', $5, $6, $7, 'audio')`,
				s.Hash(), raw, fmt.Sprintf("on4-%d", i), playback.OutputVersion, s.Cost(), memNeed, scratchNeed)
		}
		qAudio := audioSpec
		qAudio.Source = "src-n4-queued"
		qRaw, _ := json.Marshal(qAudio)
		r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
			VALUES ($1, $2, 'on4-q', 0, 0, $3, $4, $5, $6, 'audio')`,
			qAudio.Hash(), qRaw, playback.OutputVersion, qAudio.Cost(), memNeed, scratchNeed)
		helperSpec := r.costSpec(t, "sdr1080")
		helperID := r.addJob(t, helperSpec, "queued", "", true, 0)
		got, ok, err := w.claim(ctx)
		if err != nil || !ok || got.ID != helperID {
			t.Fatalf("claim = (%+v, %v, %v), want helper %d", got, ok, err, helperID)
		}
	})

	// Waiver replacement video job beside viewer's own audio is claimed;
	// beside another viewer's audio it is not claimed under the waiver.
	t.Run("waiver ignores own audio at claim", func(t *testing.T) {
		r := newRig(t, nil)
		r.addBudgetNode(t, "w1", 4, 8*playback.GiB, 8*playback.GiB)
		r.exec(t, "UPDATE transcode_nodes SET start_cores = 4 WHERE id = 'w1'")
		w := &Worker{Pool: r.pool, ID: "w1", Cores: 4, Log: r.log}
		video := r.costSpec(t, "sdr1080")
		video.SourceCodec = "av1"
		video.SourceHeight = 2160 // Cost 4.8 (> 4.0 current cores), admitted baseline 5.0.
		basis := &AdmittedBasis{Workers: []AdmittedWorker{{ID: "w1", StartCores: 4, Capacity: 5.0}}}
		basisRaw, err := json.Marshal(basis)
		if err != nil {
			t.Fatal(err)
		}
		videoRaw, _ := json.Marshal(video)
		var videoID int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, replaces, start_segment, next_segment, output_version, cost, memory, scratch, admitted, kind)
			VALUES ($1, $2, 'ps-new', 'ps-old', 0, 0, $3, $4, $5, $6, $7::jsonb, 'muxed') RETURNING id`,
			video.Hash(), videoRaw, playback.OutputVersion, video.Cost(), 19*playback.GiB/10, 100*playback.MiB, string(basisRaw)).Scan(&videoID); err != nil {
			t.Fatal(err)
		}
		audioRaw, _ := json.Marshal(audioSpec)
		// Another viewer's audio blocks the waiver.
		var otherAudioID int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
			VALUES ($1, $2, 'ps-other', 0, 0, $3, 'running', 'w1', now() + interval '1 hour', $4, $5, $6, 'audio') RETURNING id`,
			audioSpec.Hash(), audioRaw, playback.OutputVersion, audioSpec.Cost(), memNeed, scratchNeed).Scan(&otherAudioID); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := w.claim(ctx); err != nil || ok {
			t.Fatalf("claim with other viewer's audio = (%+v, %v, %v), want false", got, ok, err)
		}
		// Switching the running audio job to the replaced session lets the waiver claim.
		r.exec(t, "UPDATE transcode_jobs SET owner = 'ps-old' WHERE id = $1", otherAudioID)
		got, ok, err := w.claim(ctx)
		if err != nil || !ok || got.ID != videoID {
			t.Fatalf("claim with viewer's own audio = (%+v, %v, %v), want video job %d", got, ok, err, videoID)
		}
	})
}

type failAfterBytesStore struct {
	store.Store
	limit int64
}

type failAfterBytesReader struct {
	io.ReadCloser
	left int64
}

func (r *failAfterBytesReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, errors.New("store down")
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.ReadCloser.Read(p)
	r.left -= int64(n)
	return n, err
}

func (s *failAfterBytesStore) Open(ctx context.Context, key string, offset int64, etag string) (io.ReadCloser, store.Object, error) {
	rc, obj, err := s.Store.Open(ctx, key, offset, etag)
	if err != nil {
		return nil, obj, err
	}
	if offset >= s.limit {
		rc.Close()
		return nil, obj, errors.New("store down")
	}
	return &failAfterBytesReader{ReadCloser: rc, left: s.limit - offset}, obj, nil
}

func insertAudioFixture(t *testing.T, r *rig, mediaDir, filmName string) (audioSpec playback.Spec, films store.Store, size int64) {
	t.Helper()
	ctx := context.Background()
	filmPath := filepath.Join(mediaDir, filmName)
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
	films = store.NewPosix(mediaDir)
	stat, err := films.Stat(ctx, filmName)
	if err != nil {
		t.Fatal(err)
	}
	itemID := fmt.Sprintf("00000000-0000-0000-0000-%012d", time.Now().UnixNano()%1_000_000_000_000)
	srcID := fmt.Sprintf("00000000-0000-0000-0001-%012d", time.Now().UnixNano()%1_000_000_000_000)
	readingID := fmt.Sprintf("00000000-0000-0000-0002-%012d", time.Now().UnixNano()%1_000_000_000_000)
	r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
	r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
		VALUES ($1::uuid, $2::uuid, $3, $4, 'films', $5, 'present')`, srcID, itemID, filmName, stat.ETag, info.Size())
	r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', 'mkv', $4::jsonb, $5, 0)`, readingID, srcID, stat.ETag, string(readingRaw), probe.RunTimeTicks/10_000)
	r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)
	audioSpec = playback.Spec{
		Item:                strings.ReplaceAll(itemID, "-", ""),
		Source:              strings.ReplaceAll(srcID, "-", ""),
		ETag:                stat.ETag,
		AudioIndex:          1,
		AudioBitrate:        128_000,
		AudioEncode:         "aac",
		AudioEncodeChannels: 2,
		AudioOnly:           true,
	}
	return audioSpec, films, info.Size()
}

func runQueuedAudioJob(t *testing.T, r *rig, w *Worker, audioSpec playback.Spec) (claimed, string, *string) {
	t.Helper()
	ctx := context.Background()
	raw, _ := json.Marshal(audioSpec)
	memNeed, scratchNeed, err := audioSpec.Price()
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
		VALUES ($1, $2, $3, 0, 0, $4, $5, $6, $7, 'audio') RETURNING id`,
		audioSpec.Hash(), raw, psid(1), playback.OutputVersion, audioSpec.Cost(), memNeed, scratchNeed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id, segment)
		VALUES ($1, $2, $3::uuid, 'd1', $4, 0)`, psid(1), audioSpec.Hash(), r.user, id)
	job, ok, err := w.claim(ctx)
	if err != nil || !ok || job.ID != id {
		t.Fatalf("claim = (%+v, %v, %v), want %d", job, ok, err, id)
	}
	job.progress = w.track(job)
	defer w.untrack(job.ID)
	w.run(ctx, job)
	var state string
	var errText *string
	if err := r.pool.QueryRow(ctx, "SELECT state, error FROM transcode_jobs WHERE id = $1", job.ID).Scan(&state, &errText); err != nil {
		t.Fatal(err)
	}
	return job, state, errText
}

// A failed copied audio rendition ending early before video never writes copy_failures.
func TestAudioFailureNeverRecordsCopyFailures(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	mediaDir := t.TempDir()
	filmPath := filepath.Join(mediaDir, "short_audio.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=20",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=10",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "ac3", filmPath)

	audioSpec, films, _ := insertAudioFixture(t, r, mediaDir, "short_audio.mkv")
	audioSpec.AudioCopy = "ac3"
	audioSpec.AudioEncode = ""
	audioSpec.AudioEncodeChannels = 0
	audioSpec.AudioBitrate = 192_000

	w := &Worker{
		Pool: r.pool, Sources: &library.Sources{Pool: r.pool, Made: "made"},
		Segments: store.NewPosix(t.TempDir()), SegmentsURI: "made",
		Media: func(string) (store.Store, error) { return films, nil },
		ID:    "w1", Cores: 2, MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB,
		Scratch: t.TempDir(), Log: r.log, NoSweep: true, NoAssetSweep: true,
	}
	job, state, _ := runQueuedAudioJob(t, r, w, audioSpec)
	if state != "failed" {
		t.Fatalf("short copied audio state = %q, want failed", state)
	}
	var fault *string
	if err := r.pool.QueryRow(ctx, "SELECT fault FROM transcode_jobs WHERE id = $1", job.ID).Scan(&fault); err != nil {
		t.Fatal(err)
	}
	if fault != nil && *fault == faultFilm {
		t.Fatalf("audio job recorded fault=film; must never poison film")
	}
	var count int
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM copy_failures").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("copy_failures has %d rows after failed audio job, want 0", count)
	}
}

// An audio job longer than Lead pauses at the lead instead of stalling, and
// advances once the viewer moves forward.
func TestAudioJobPausesAtLeadAndAdvances(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	mediaDir := t.TempDir()
	filmPath := filepath.Join(mediaDir, "long.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=28",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=28",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "pcm_s16le", filmPath)

	audioSpec, films, _ := insertAudioFixture(t, r, mediaDir, "long.mkv")
	segs := store.NewPosix(t.TempDir())
	w := &Worker{
		Pool: r.pool, Sources: &library.Sources{Pool: r.pool, Made: "made"},
		Segments: segs, SegmentsURI: "made",
		Media: func(string) (store.Store, error) { return films, nil },
		ID:    "w1", Cores: 2, MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB,
		Lead: 8 * time.Second, Stall: 3 * time.Second,
		Scratch: t.TempDir(), Log: r.log, NoSweep: true, NoAssetSweep: true,
	}
	raw, _ := json.Marshal(audioSpec)
	memNeed, scratchNeed, _ := audioSpec.Price()
	var id int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
		VALUES ($1, $2, $3, 0, 0, $4, $5, $6, $7, 'audio') RETURNING id`,
		audioSpec.Hash(), raw, psid(1), playback.OutputVersion, audioSpec.Cost(), memNeed, scratchNeed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id, segment)
		VALUES ($1, $2, $3::uuid, 'd1', $4, 0)`, psid(1), audioSpec.Hash(), r.user, id)

	job, ok, err := w.claim(ctx)
	if err != nil || !ok || job.ID != id {
		t.Fatalf("claim = (%+v, %v, %v), want %d", job, ok, err, id)
	}
	job.progress = w.track(job)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		defer w.untrack(job.ID)
		w.run(ctx, job)
	}()

	// Wait until segments 0 and 1 are stored (Lead = 8s = 2 segments).
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var nextSeg int
		_ = r.pool.QueryRow(ctx, "SELECT next_segment FROM transcode_jobs WHERE id = $1", id).Scan(&nextSeg)
		if nextSeg >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Advance viewer within catchUpSegments window as playback progresses so the
	// lead lifts without leaving the job behind.
	for _, target := range []struct{ viewer, wantNext int }{{2, 4}, {4, 6}, {6, 7}} {
		r.exec(t, "UPDATE transcode_viewers SET segment = $3, last_seen_at = now() WHERE play_session_id = $1 AND spec_hash = $2", psid(1), audioSpec.Hash(), target.viewer)
		stepDeadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(stepDeadline) {
			var nextSeg int
			_ = r.pool.QueryRow(ctx, "SELECT next_segment FROM transcode_jobs WHERE id = $1", id).Scan(&nextSeg)
			if nextSeg >= target.wantNext {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	select {
	case <-runDone:
	case <-time.After(20 * time.Second):
		t.Fatal("audio job did not finish after viewer moved")
	}
	var state string
	var errText *string
	if err := r.pool.QueryRow(ctx, "SELECT state, error FROM transcode_jobs WHERE id = $1", id).Scan(&state, &errText); err != nil {
		t.Fatal(err)
	}
	if state != "done" || errText != nil {
		t.Fatalf("long audio job ended state=%q error=%v, want done", state, errText)
	}
}

// Mid-read source failure fails the job and never stores silent tail segments.
func TestAudioMidReadFailureDoesNotStoreSilence(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	mediaDir := t.TempDir()
	filmPath := filepath.Join(mediaDir, "midfail.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=24",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "pcm_s16le", filmPath)

	audioSpec, films, size := insertAudioFixture(t, r, mediaDir, "midfail.mkv")
	failing := &failAfterBytesStore{Store: films, limit: size / 2}
	segs := store.NewPosix(t.TempDir())
	w := &Worker{
		Pool: r.pool, Sources: &library.Sources{Pool: r.pool, Made: "made"},
		Segments: segs, SegmentsURI: "made",
		Media: func(string) (store.Store, error) { return failing, nil },
		ID:    "w1", Cores: 2, MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB,
		Scratch: t.TempDir(), Log: r.log, NoSweep: true, NoAssetSweep: true,
	}
	_, state, _ := runQueuedAudioJob(t, r, w, audioSpec)
	if state != "failed" {
		t.Fatalf("audio job with mid-read store failure ended state=%q, want failed", state)
	}
	if _, err := segs.Stat(ctx, pieceKey(audioSpec.Hash(), 0, 5)); err == nil {
		t.Fatal("silent final segment 5 was stored after mid-read source failure")
	}
}

// cancelOnStatStore cancels the job context the first time Stat sees wantKey,
// hitting the upload/cancel race deterministically without sleeping.
type cancelOnStatStore struct {
	store.Store
	wantKey string
	once    bool
	cancel  func()
}

func (s *cancelOnStatStore) Stat(ctx context.Context, key string) (store.Object, error) {
	if !s.once && key == s.wantKey {
		s.once = true
		s.cancel()
	}
	return s.Store.Stat(ctx, key)
}

// Cancelling encodeAudio right during the post-upload Stat never hangs
// and never stores a truncated tail segment.
func TestAudioCancelDoesNotHangOrStoreTruncatedTail(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	mediaDir := t.TempDir()
	filmPath := filepath.Join(mediaDir, "cancel.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=20",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=20",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "pcm_s16le", filmPath)
	audioSpec, films, _ := insertAudioFixture(t, r, mediaDir, "cancel.mkv")

	for i := range 6 {
		baseSegs := store.NewPosix(t.TempDir())
		jobCtx, cancel := context.WithCancel(ctx)
		segs := &cancelOnStatStore{
			Store:   baseSegs,
			wantKey: pieceKey(audioSpec.Hash(), 0, 1+(i%2)),
			cancel:  cancel,
		}
		w := &Worker{
			Pool: r.pool, Sources: &library.Sources{Pool: r.pool, Made: "made"},
			Segments: segs, SegmentsURI: "made",
			Media: func(string) (store.Store, error) { return films, nil },
			ID:    "w1", Cores: 2, MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB,
			Scratch: t.TempDir(), Log: r.log, NoSweep: true, NoAssetSweep: true,
		}
		raw, _ := json.Marshal(audioSpec)
		memNeed, scratchNeed, _ := audioSpec.Price()
		var id int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
			VALUES ($1, $2, $3, 0, 0, $4, $5, $6, $7, 'audio') RETURNING id`,
			audioSpec.Hash(), raw, psid(i+10), playback.OutputVersion, audioSpec.Cost(), memNeed, scratchNeed).Scan(&id); err != nil {
			t.Fatal(err)
		}
		r.exec(t, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id, segment)
			VALUES ($1, $2, $3::uuid, $4, $5, 0)`, psid(i+10), audioSpec.Hash(), r.user, fmt.Sprintf("dc-%d", i), id)
		job, ok, err := w.claim(ctx)
		if err != nil || !ok || job.ID != id {
			t.Fatalf("iter %d claim = (%+v, %v, %v), want %d", i, job, ok, err, id)
		}
		job.progress = w.track(job)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer w.untrack(job.ID)
			w.run(jobCtx, job)
		}()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatalf("iter %d: audio job hung on cancel", i)
		}
		if !segs.once {
			t.Fatalf("iter %d: cancelOnStatStore never triggered on %s", i, segs.wantKey)
		}
		if _, err := baseSegs.Stat(ctx, pieceKey(audioSpec.Hash(), 0, 4)); err == nil {
			t.Fatalf("iter %d: final segment 4 was stored despite cancellation", i)
		}
	}
}

// Fractional video start (1/24 s = 0.041667) on MPEG-TS achieves 0-sample
// warm-restart parity across odd and even segments for AAC, AC-3, and E-AC-3.
func TestAudioFractionalStartWarmRestartParity(t *testing.T) {
	testenv.FFmpeg(t)
	srcDir := t.TempDir()
	tsPath := filepath.Join(srcDir, "frac.ts")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-itsoffset", "0.041667", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=32",
		"-itsoffset", "0.041667", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=32",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "ac3", "-b:a", "192k",
		"-mpegts_copyts", "1", tsPath)
	// Fallback check: ensure videoStart is read directly from the stream.
	videoStart, _, err := filmStart(context.Background(), tsPath)
	if err != nil {
		t.Fatal(err)
	}
	layout := playback.EncodedLayout(32 * ticksPerSecond)
	for _, codec := range []string{"aac", "ac3", "eac3"} {
		spec := playback.Spec{
			Source: "frac-src", ETag: "e1", AudioIndex: 1,
			AudioBitrate: 192_000, AudioEncode: codec, AudioEncodeChannels: 2, AudioOnly: true,
		}
		fullDir := runAudioFixture(t, tsPath, spec, layout, videoStart, 0)
		fullInit := filepath.Join(fullDir, "init.mp4")
		for _, start := range []int{1, 2, 5, 7} {
			restartDir := runAudioFixture(t, tsPath, spec, layout, videoStart, start)
			wantPTS := firstPacketPTS(t, fullInit, filepath.Join(fullDir, strconv.Itoa(start)+".m4s"))
			gotPTS := firstPacketPTS(t, filepath.Join(restartDir, "init.mp4"), filepath.Join(restartDir, strconv.Itoa(start)+".m4s"))
			if gotPTS != wantPTS {
				t.Errorf("%s videoStart=%.6f start=%d pts=%d, want %d (diff=%d)", codec, videoStart, start, gotPTS, wantPTS, gotPTS-wantPTS)
			}
		}
	}
}

// Truncated MP4 faststart and MKV sources fail instead of caching apad silence.
func TestAudioTruncatedSourcesNeverStoreSilentTail(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	cases := []struct {
		name      string
		ext       string
		container string
		duration  int
		keepPct   int
		codec     string
		extra     []string
		firstBad  int
	}{
		{"mp4_faststart_aac_55pct", "mp4", "mp4", 24, 55, "aac", []string{"-movflags", "+faststart"}, 4},
		{"mkv_55pct", "mkv", "mkv", 24, 55, "pcm_s16le", nil, 4},
		{"mkv_long_15pct", "mkv", "mkv", 120, 15, "aac", nil, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
			mediaDir := t.TempDir()
			fullName := "full." + tc.ext
			truncName := "trunc." + tc.ext
			fullPath := filepath.Join(mediaDir, fullName)
			truncPath := filepath.Join(mediaDir, truncName)

			args := []string{
				"-nostdin", "-v", "error", "-y",
				"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=160x90:rate=24:duration=%d", tc.duration),
				"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", tc.duration),
				"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", tc.codec,
			}
			args = append(args, tc.extra...)
			args = append(args, fullPath)
			run(t, "ffmpeg", args...)

			probe, err := library.ProbeInput(ctx, fullPath)
			if err != nil {
				t.Fatal(err)
			}
			readingRaw, err := json.Marshal(probe.Reading())
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(fullPath)
			if err != nil {
				t.Fatal(err)
			}
			cutSize := int64(len(data) * tc.keepPct / 100)
			if err := os.WriteFile(truncPath, data[:cutSize], 0o644); err != nil {
				t.Fatal(err)
			}
			films := store.NewPosix(mediaDir)
			stat, err := films.Stat(ctx, truncName)
			if err != nil {
				t.Fatal(err)
			}
			itemID := fmt.Sprintf("00000000-0000-0000-0010-%012d", time.Now().UnixNano()%1_000_000_000_000)
			srcID := fmt.Sprintf("00000000-0000-0000-0011-%012d", time.Now().UnixNano()%1_000_000_000_000)
			readingID := fmt.Sprintf("00000000-0000-0000-0012-%012d", time.Now().UnixNano()%1_000_000_000_000)
			r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
			r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
				VALUES ($1::uuid, $2::uuid, $3, $4, 'films', $5, 'present')`, srcID, itemID, truncName, stat.ETag, cutSize)
			r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms)
				VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', $4, $5::jsonb, $6, 0)`, readingID, srcID, stat.ETag, tc.container, string(readingRaw), probe.RunTimeTicks/10_000)
			r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)

			audioSpec := playback.Spec{
				Item:                strings.ReplaceAll(itemID, "-", ""),
				Source:              strings.ReplaceAll(srcID, "-", ""),
				ETag:                stat.ETag,
				AudioIndex:          1,
				AudioBitrate:        128_000,
				AudioEncode:         "aac",
				AudioEncodeChannels: 2,
				AudioOnly:           true,
			}
			segs := store.NewPosix(t.TempDir())
			w := &Worker{
				Pool: r.pool, Sources: &library.Sources{Pool: r.pool, Made: "made"},
				Segments: segs, SegmentsURI: "made",
				Media: func(string) (store.Store, error) { return films, nil },
				ID:    "w1", Cores: 2, MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB,
				Scratch: t.TempDir(), Log: r.log, NoSweep: true, NoAssetSweep: true,
			}
			_, state, _ := runQueuedAudioJob(t, r, w, audioSpec)
			if state != "failed" {
				t.Fatalf("truncated %s ended state=%q, want failed", tc.name, state)
			}
			layout := playback.EncodedLayout(probe.RunTimeTicks)
			for n := tc.firstBad; n < layout.Count(); n++ {
				if _, err := segs.Stat(ctx, pieceKey(audioSpec.Hash(), 0, n)); err == nil {
					t.Fatalf("truncated %s stored silent padded segment %d", tc.name, n)
				}
			}
		})
	}
}

type killOnPutStore struct {
	store.Store
	target string
	once   sync.Once
	kill   func()
}

func (s *killOnPutStore) Put(ctx context.Context, key string, body io.Reader) error {
	if key == s.target {
		s.once.Do(s.kill)
	}
	return s.Store.Put(ctx, key, body)
}

// Killing ffmpeg mid-segment during an upload with the job context still live
// never stores a truncated tail segment.
func TestAudioKillDuringUploadNeverStoresTruncatedSegment(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	mediaDir := t.TempDir()
	filmPath := filepath.Join(mediaDir, "kill.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=28",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=28",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "ac3", "-b:a", "192k", filmPath)

	audioSpec, films, _ := insertAudioFixture(t, r, mediaDir, "kill.mkv")
	baseSegs := store.NewPosix(t.TempDir())
	var job *claimed
	killed := make(chan struct{}, 1)
	segs := &killOnPutStore{
		Store:  baseSegs,
		target: pieceKey(audioSpec.Hash(), 0, 1),
		kill: func() {
			if job != nil && job.progress != nil {
				job.progress.mu.Lock()
				pid := job.progress.ffmpegPID
				job.progress.mu.Unlock()
				if pid > 0 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					select {
					case killed <- struct{}{}:
					default:
					}
				}
			}
		},
	}
	w := &Worker{
		Pool: r.pool, Sources: &library.Sources{Pool: r.pool, Made: "made"},
		Segments: segs, SegmentsURI: "made",
		Media: func(string) (store.Store, error) { return films, nil },
		ID:    "w1", Cores: 2, MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB,
		Scratch: t.TempDir(), Log: r.log, NoSweep: true, NoAssetSweep: true,
	}
	raw, _ := json.Marshal(audioSpec)
	memNeed, scratchNeed, _ := audioSpec.Price()
	var id int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
		VALUES ($1, $2, $3, 0, 0, $4, $5, $6, $7, 'audio') RETURNING id`,
		audioSpec.Hash(), raw, psid(1), playback.OutputVersion, audioSpec.Cost(), memNeed, scratchNeed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id, segment)
		VALUES ($1, $2, $3::uuid, 'd1', $4, 0)`, psid(1), audioSpec.Hash(), r.user, id)

	claimedJob, ok, err := w.claim(ctx)
	if err != nil || !ok || claimedJob.ID != id {
		t.Fatalf("claim = (%+v, %v, %v), want %d", claimedJob, ok, err, id)
	}
	claimedJob.progress = w.track(claimedJob)
	job = &claimedJob
	defer w.untrack(claimedJob.ID)
	w.run(ctx, claimedJob)

	select {
	case <-killed:
	default:
		t.Fatal("ffmpeg was not killed during upload")
	}
	var state string
	if err := r.pool.QueryRow(ctx, "SELECT state FROM transcode_jobs WHERE id = $1", id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "failed" {
		t.Fatalf("state after SIGKILL = %q, want failed", state)
	}
	// Every stored segment must be a complete 4s segment (never a partial tail).
	initObj, _, err := baseSegs.Open(ctx, pieceKey(audioSpec.Hash(), 0, -1), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	initBytes, _ := io.ReadAll(initObj)
	initObj.Close()
	for n := range 7 {
		rc, _, err := baseSegs.Open(ctx, pieceKey(audioSpec.Hash(), 0, n), 0, "")
		if err != nil {
			continue
		}
		segBytes, _ := io.ReadAll(rc)
		rc.Close()
		ticks, err := segmentTicks(initBytes, segBytes)
		if err != nil {
			t.Fatalf("stored seg %d unreadable: %v", n, err)
		}
		if ticks < 3*ticksPerSecond {
			t.Fatalf("stored seg %d is truncated (%d ticks < 3s)", n, ticks)
		}
	}
}

// Deterministic cancel-between-EOF-and-exit: a PATH shim emits a valid fMP4
// init + fragment, closes stdout while remaining alive, and signals via a
// FIFO/file so the test cancels right in that window with no arbitrary sleep.
func TestAudioCancelBetweenEOFAndExitReturnsPromptly(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)
	mediaDir := t.TempDir()
	filmPath := filepath.Join(mediaDir, "eof.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "pcm_s16le", filmPath)
	audioSpec, films, _ := insertAudioFixture(t, r, mediaDir, "eof.mkv")

	// Write a valid fMP4 fixture (init + one fragment) for the shim to emit.
	fmp4Path := filepath.Join(t.TempDir(), "sample.mp4")
	var buf bytes.Buffer
	buf.Write(testAudioInit(1, 48000, 1024, 0, 0x02000000))
	buf.Write(testPerFrameFragment(1, 1, uint64(tsOffset)*48000, 1024, 0x02000000, bytes.Repeat([]byte{0x11}, 64), true))
	if err := os.WriteFile(fmp4Path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	readyPath := filepath.Join(t.TempDir(), "ready")
	shimDir := t.TempDir()
	shim := fmt.Sprintf("#!/bin/sh\ncat %q\nexec 1>&-\n: > %q\nexec sleep 60\n", fmp4Path, readyPath)
	if err := os.WriteFile(filepath.Join(shimDir, "ffmpeg"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	w := &Worker{
		Pool: r.pool, Sources: &library.Sources{Pool: r.pool, Made: "made"},
		Segments: store.NewPosix(t.TempDir()), SegmentsURI: "made",
		Media: func(string) (store.Store, error) { return films, nil },
		ID:    "w1", Cores: 2, MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB,
		Scratch: t.TempDir(), Log: r.log, NoSweep: true, NoAssetSweep: true,
	}
	raw, _ := json.Marshal(audioSpec)
	memNeed, scratchNeed, _ := audioSpec.Price()
	var id int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, kind)
		VALUES ($1, $2, $3, 0, 0, $4, $5, $6, $7, 'audio') RETURNING id`,
		audioSpec.Hash(), raw, psid(1), playback.OutputVersion, audioSpec.Cost(), memNeed, scratchNeed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id, segment)
		VALUES ($1, $2, $3::uuid, 'd1', $4, 0)`, psid(1), audioSpec.Hash(), r.user, id)

	job, ok, err := w.claim(ctx)
	if err != nil || !ok || job.ID != id {
		t.Fatalf("claim = (%+v, %v, %v), want %d", job, ok, err, id)
	}
	jobCtx, cancel := context.WithCancel(ctx)
	job.progress = w.track(job)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer w.untrack(job.ID)
		w.run(jobCtx, job)
	}()

	// Wait for the shim to close stdout and signal readiness.
	waitDeadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		if time.Now().After(waitDeadline) {
			cancel()
			t.Fatal("shim never signaled stdout EOF")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("encodeAudio hung when cancelled between stdout EOF and process exit")
	}
}
