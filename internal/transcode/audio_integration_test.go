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
	coalesceErr := coalesceAudioDir(stdout, dir, layout, videoStart, start, nil)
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
}
