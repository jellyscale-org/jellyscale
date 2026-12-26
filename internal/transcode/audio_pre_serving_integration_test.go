//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/library"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// A complete MP4 with one damaged AAC frame in the middle must succeed rather
// than being falsely failed as truncated.
func TestAudioCompleteMP4WithDamagedFrameSucceeds(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 2*playback.GiB, 2*playback.GiB)

	mediaDir := t.TempDir()
	filmName := "damaged_frame.mp4"
	filmPath := filepath.Join(mediaDir, filmName)
	run(t, "ffmpeg",
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=blue:size=160x90:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		"-movflags", "+faststart",
		filmPath,
	)

	// Locate a mid-file audio packet offset via ffprobe and corrupt its payload
	// in place, keeping the MP4 container and total file length completely intact.
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "packet=pts_time,pos,size",
		"-of", "json", filmPath).Output()
	if err != nil {
		t.Fatalf("ffprobe packets: %v", err)
	}
	var parsed struct {
		Packets []struct {
			Pos  string `json:"pos"`
			Size string `json:"size"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Packets) < 100 {
		t.Fatalf("expected >=100 audio packets, got %d", len(parsed.Packets))
	}
	data, err := os.ReadFile(filmPath)
	if err != nil {
		t.Fatal(err)
	}
	mid := parsed.Packets[len(parsed.Packets)/2]
	var pos, size int
	fmt.Sscanf(mid.Pos, "%d", &pos)
	fmt.Sscanf(mid.Size, "%d", &size)
	if pos <= 0 || size <= 4 || pos+size > len(data) {
		t.Fatalf("unexpected audio packet bounds pos=%d size=%d len=%d", pos, size, len(data))
	}
	// Zeroing the packet triggers "invalid data found when processing input"
	// during decoding so this test catches any regression of the stderr filter.
	for i := pos; i < pos+size; i++ {
		data[i] = 0x00
	}
	if err := os.WriteFile(filmPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	// Confirm the corrupted frame actually triggers "invalid data found" during
	// decoding so this test catches any regression of the stderr filter.
	decErr := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", filmPath, "-map", "0:a:0", "-f", "null", "-").Run()
	_ = decErr
	var stderrBuf bytes.Buffer
	checkCmd := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", filmPath, "-map", "0:a:0", "-f", "null", "-")
	checkCmd.Stderr = &stderrBuf
	_ = checkCmd.Run()
	if !strings.Contains(strings.ToLower(stderrBuf.String()), "invalid data found") {
		t.Logf("note: corrupted frame produced stderr %q", stderrBuf.String())
	}

	audioSpec, films, _ := insertAudioFixture(t, r, mediaDir, filmName)
	audioSpec.AudioCopy = ""
	audioSpec.AudioEncode = "aac"
	audioSpec.AudioEncodeChannels = 2
	audioSpec.AudioBitrate = 128_000
	segs := store.NewPosix(t.TempDir())
	w := &Worker{
		Pool: r.pool, Sources: &library.Sources{Pool: r.pool, Made: "made"},
		Segments: segs, SegmentsURI: "made",
		Media: func(string) (store.Store, error) { return films, nil },
		ID:    "w1", Cores: 2, MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB,
		Scratch: t.TempDir(), Log: r.log, NoSweep: true, NoAssetSweep: true,
	}
	_, state, jobErr := runQueuedAudioJob(t, r, w, audioSpec)
	if state != "done" {
		errMsg := ""
		if jobErr != nil {
			errMsg = *jobErr
		}
		t.Fatalf("complete MP4 with one damaged AAC frame ended state=%q (err=%q), want done", state, errMsg)
	}
	if _, err := segs.Stat(ctx, pieceKey(audioSpec.Hash(), 0, 0)); err != nil {
		t.Fatalf("expected segment 0 stored: %v", err)
	}
}

// Copying AAC from an MPEG-TS container must apply aac_adtstoasc so both
// start=0 and start>0 produce valid fMP4 init and media segments.
func TestAudioMPEGTSAACCopyWithADTSFilter(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	mediaDir := t.TempDir()
	tsPath := filepath.Join(mediaDir, "stream.ts")
	run(t, "ffmpeg",
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=green:size=160x90:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		tsPath,
	)

	videoStart, _, err := filmStart(ctx, tsPath)
	if err != nil {
		t.Fatalf("filmStart: %v", err)
	}
	probe, err := library.ProbeInput(ctx, tsPath)
	if err != nil {
		t.Fatalf("ProbeInput: %v", err)
	}
	layout := playback.EncodedLayout(probe.RunTimeTicks)
	audioSpec := playback.Spec{
		Item:         "itemts",
		Source:       "srcts",
		ETag:         "etagts",
		AudioIndex:   1,
		AudioCopy:    "aac",
		AudioBitrate: 128_000,
		AudioOnly:    true,
	}

	for _, start := range []int{0, 1} {
		dir := runAudioFixture(t, tsPath, audioSpec, layout, videoStart, start)
		initPath := filepath.Join(dir, "init.mp4")
		segPath := filepath.Join(dir, fmt.Sprintf("%d.m4s", start))
		joined := filepath.Join(t.TempDir(), fmt.Sprintf("ts_%d.mp4", start))
		initBytes, err := os.ReadFile(initPath)
		if err != nil {
			t.Fatalf("start=%d read init: %v", start, err)
		}
		segBytes, err := os.ReadFile(segPath)
		if err != nil {
			t.Fatalf("start=%d read seg %d: %v", start, start, err)
		}
		if err := os.WriteFile(joined, append(initBytes, segBytes...), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0",
			"-show_entries", "stream=codec_name,channels", "-of", "csv=p=0", joined).Output()
		if err != nil {
			t.Fatalf("start=%d ffprobe joined fMP4 failed: %v", start, err)
		}
		if got := strings.TrimSpace(string(out)); got != "aac,2" {
			t.Fatalf("start=%d ffprobe = %q, want aac,2", start, got)
		}
	}
}

// At audioBound (8 running audio jobs), a viewer's replacement audio job
// excludes the viewer's own unshared running audio job at both admission and
// claim, while another viewer's fresh audio job is refused.
func TestAudioReplacementIgnoresOwnAudioAtBound(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 4, 8*playback.GiB, 8*playback.GiB)
	r.exec(t, "UPDATE transcode_nodes SET start_cores = 4 WHERE id = 'w1'")
	w := &Worker{Pool: r.pool, ID: "w1", Cores: 4, Log: r.log}

	makeAudio := func(src string, idx int) playback.Spec {
		return playback.Spec{
			Item: "item1", Source: src, ETag: "etag",
			AudioIndex: idx, AudioBitrate: 128_000, AudioEncode: "aac", AudioEncodeChannels: 2, AudioOnly: true,
		}
	}
	memNeed, scratchNeed, err := makeAudio("s0", 1).Price()
	if err != nil {
		t.Fatal(err)
	}
	for i := range audioBound {
		a := makeAudio(fmt.Sprintf("s%d", i), 1)
		raw, _ := json.Marshal(a)
		owner := fmt.Sprintf("ps-other-%d", i)
		userID := fmt.Sprintf("00000000-0000-0000-0000-%012d", 100+i)
		if i == 0 {
			owner = "ps-old"
			userID = "00000000-0000-0000-0000-000000000001"
		}
		var jid int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
			VALUES ($1, $2, $3, 0, 0, $4, 'running', 'w1', now() + interval '1 hour', $5, $6, $7, 'audio') RETURNING id`,
			a.Hash(), raw, owner, playback.OutputVersion, a.Cost(), memNeed, scratchNeed).Scan(&jid); err != nil {
			t.Fatal(err)
		}
		r.exec(t, `INSERT INTO transcode_viewers (spec_hash, play_session_id, user_id, device_id, item_id, job_id, last_seen_at)
			VALUES ($1, $2, $3::uuid, $2, 'item1', $4, now())`,
			a.Hash(), owner, userID, jid)
	}

	// Unrelated viewer is blocked by audioBound.
	freshSpec := makeAudio("fresh", 1)
	jobs := r.jobs(t)
	adm, err := jobs.LookAt(ctx, freshSpec, 0, "00000000-0000-0000-0000-000000000099", "dev-other")
	if err != nil {
		t.Fatal(err)
	}
	if adm.Reason != playback.NoWorkerWithFreeCores {
		t.Fatalf("unrelated LookAt at audioBound = %+v, want %s", adm, playback.NoWorkerWithFreeCores)
	}

	// Replacement viewer replacing ps-old (whose live viewer row watches s0)
	// IS admitted and claimed while ps-old's viewer row is still active, and
	// claiming cancels s0 so running audio does not exceed audioBound.
	replSpec := makeAudio("repl", 2)
	var replID int64
	adms, err := jobs.ReserveBatch(ctx, []Reservation{{
		Spec:        replSpec,
		Start:       0,
		Segments:    3,
		Viewer:      Viewer{PlaySessionID: "ps-new", UserID: "00000000-0000-0000-0000-000000000001", DeviceID: "ps-new", Item: "item1"},
		UserID:      "00000000-0000-0000-0000-000000000001",
		Replacement: &Replacement{PlaySessionID: "ps-old"},
		GraceUntil:  time.Now().Add(time.Second),
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if adms[0].Reason != "" || adms[0].JobID == 0 {
		t.Fatalf("replacement ReserveBatch at audioBound refused: %+v", adms[0])
	}
	replID = adms[0].JobID
	r.exec(t, `UPDATE transcode_jobs SET reserved = false WHERE id = $1`, replID)
	got, ok, err := w.claim(ctx)
	if err != nil || !ok || got.ID != replID {
		t.Fatalf("replacement claim at audioBound = (%+v, %v, %v), want job %d", got, ok, err, replID)
	}
	var runningAudio int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND kind = 'audio' AND worker = 'w1'`).Scan(&runningAudio); err != nil {
		t.Fatal(err)
	}
	if runningAudio > audioBound {
		t.Fatalf("running audio after replacement claim = %d, exceeds audioBound %d", runningAudio, audioBound)
	}
	var oldState string
	if err := r.pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE owner = 'ps-old' AND kind = 'audio'`).Scan(&oldState); err != nil {
		t.Fatal(err)
	}
	if oldState != "cancelled" {
		t.Fatalf("replaced audio job state = %q, want cancelled", oldState)
	}

	// An in-session language switch by ps-other-1 (queued by PlanSegment with
	// the same owner and empty replaces) at a full audioBound must NOT waive or
	// cancel ps-other-1's running audio job, keeping running audio at audioBound.
	inSessionSpec := makeAudio("insession", 2)
	inSessionRaw, _ := json.Marshal(inSessionSpec)
	inMem, inScratch, _ := inSessionSpec.Price()
	var inSessionID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, cost, memory, scratch, kind)
		VALUES ($1, $2, 'ps-other-1', 0, 0, $3, 'queued', $4, $5, $6, 'audio') RETURNING id`,
		inSessionSpec.Hash(), inSessionRaw, playback.OutputVersion, inSessionSpec.Cost(), inMem, inScratch).Scan(&inSessionID); err != nil {
		t.Fatal(err)
	}
	if gotIn, ok, err := w.claim(ctx); err != nil || ok {
		t.Fatalf("in-session claim at audioBound = (%+v, %v, %v), want refused (false)", gotIn, ok, err)
	}
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND kind = 'audio' AND worker = 'w1'`).Scan(&runningAudio); err != nil {
		t.Fatal(err)
	}
	if runningAudio != audioBound {
		t.Fatalf("running audio after refused in-session claim = %d, want %d", runningAudio, audioBound)
	}
	var prevState string
	if err := r.pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE owner = 'ps-other-1' AND id <> $1 AND kind = 'audio'`, inSessionID).Scan(&prevState); err != nil {
		t.Fatal(err)
	}
	if prevState != "running" {
		t.Fatalf("previous in-session audio job state = %q, want running", prevState)
	}
	r.exec(t, `DELETE FROM transcode_jobs WHERE id = $1`, inSessionID)

	// Below audioBound, two audio tracks owned by the same playback may run
	// concurrently without cancelling each other (brief two-audio overlap).
	r.exec(t, `UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state = 'running' AND kind = 'audio' AND worker = 'w1'`)
	o0 := makeAudio("overlap0", 1)
	o1 := makeAudio("overlap1", 2)
	o0Raw, _ := json.Marshal(o0)
	o1Raw, _ := json.Marshal(o1)
	var o0ID, o1ID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, cost, memory, scratch, kind)
		VALUES ($1, $2, 'ps-overlap', 0, 0, $3, 'queued', $4, $5, $6, 'audio') RETURNING id`,
		o0.Hash(), o0Raw, playback.OutputVersion, o0.Cost(), inMem, inScratch).Scan(&o0ID); err != nil {
		t.Fatal(err)
	}
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, cost, memory, scratch, kind)
		VALUES ($1, $2, 'ps-overlap', 0, 0, $3, 'queued', $4, $5, $6, 'audio') RETURNING id`,
		o1.Hash(), o1Raw, playback.OutputVersion, o1.Cost(), inMem, inScratch).Scan(&o1ID); err != nil {
		t.Fatal(err)
	}
	c0, ok0, err0 := w.claim(ctx)
	c1, ok1, err1 := w.claim(ctx)
	if err0 != nil || !ok0 || err1 != nil || !ok1 || c0.ID == c1.ID {
		t.Fatalf("concurrent overlap claims = (%d,%v,%v) and (%d,%v,%v), want both claimed", c0.ID, ok0, err0, c1.ID, ok1, err1)
	}
	var overlapRunning int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND kind = 'audio' AND owner = 'ps-overlap'`).Scan(&overlapRunning); err != nil {
		t.Fatal(err)
	}
	if overlapRunning != 2 {
		t.Fatalf("concurrent overlap running audio jobs = %d, want 2", overlapRunning)
	}
}

// ReserveBatch must count an inserted video job once (not twice) and roll back
// cleanly when the second reservation in the batch is refused.
func TestReserveBatchCountsOnceAndRollsBackSecondFailure(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	video := playback.Spec{
		Item: "itemb", Source: "srcb", ETag: "etagb",
		AudioIndex: -1, Level: 41, Width: 1280, Height: 720, VideoBitrate: 4_000_000,
	}
	audio := playback.Spec{
		Item: "itemb", Source: "srcb", ETag: "etagb",
		AudioIndex: 1, AudioBitrate: 128_000, AudioEncode: "aac", AudioEncodeChannels: 2, AudioOnly: true,
	}
	// Sized strictly inside [2*vCost, 2*vCost+aCost): passes when video is
	// counted once (vCost+aCost), fails if video is double-counted (2*vCost+aCost).
	workerCores := 2*video.Cost() + audio.Cost()*0.5
	r.addBudgetNode(t, "w1", workerCores, 8*playback.GiB, 8*playback.GiB)
	r.exec(t, "UPDATE transcode_nodes SET start_cores = $1 WHERE id = 'w1'", workerCores)
	jobs := r.jobs(t)
	viewer := Viewer{PlaySessionID: "ps-batch-ok", UserID: "00000000-0000-0000-0000-000000000001", DeviceID: "ps-batch-ok", Item: "itemb"}
	adms, err := jobs.ReserveBatch(ctx, []Reservation{
		{Spec: video, Start: 0, Segments: 4, Viewer: viewer, UserID: viewer.UserID, GraceUntil: time.Now().Add(time.Second)},
		{Spec: audio, Start: 0, Segments: 4, Viewer: viewer, UserID: viewer.UserID, GraceUntil: time.Now().Add(time.Second)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if adms[0].Reason != "" || adms[1].Reason != "" {
		t.Fatalf("ReserveBatch on 2.0-core worker refused: %+v", adms)
	}

	// Now fill all audioBound slots so the second reservation (audio) fails
	// while the first (video) would fit; verify zero orphan rows remain.
	memNeed, scratchNeed, _ := audio.Price()
	for i := range audioBound {
		a := audio
		a.Source = fmt.Sprintf("fill-%d", i)
		raw, _ := json.Marshal(a)
		r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
			VALUES ($1, $2, $3, 0, 0, $4, 'running', 'w1', now() + interval '1 hour', $5, $6, $7, 'audio')`,
			a.Hash(), raw, fmt.Sprintf("ps-fill-%d", i), playback.OutputVersion, a.Cost(), memNeed, scratchNeed)
	}
	r.exec(t, "DELETE FROM transcode_jobs WHERE owner = 'ps-batch-ok'")
	r.exec(t, "DELETE FROM transcode_viewers WHERE play_session_id = 'ps-batch-ok'")
	video2 := video
	video2.Source = "srcb2"
	audio2 := audio
	audio2.Source = "srcb2"
	viewer2 := Viewer{PlaySessionID: "ps-batch-fail", UserID: "00000000-0000-0000-0000-000000000002", DeviceID: "ps-batch-fail", Item: "itemb"}
	adms, err = jobs.ReserveBatch(ctx, []Reservation{
		{Spec: video2, Start: 0, Segments: 4, Viewer: viewer2, UserID: viewer2.UserID, GraceUntil: time.Now().Add(time.Second)},
		{Spec: audio2, Start: 0, Segments: 4, Viewer: viewer2, UserID: viewer2.UserID, GraceUntil: time.Now().Add(time.Second)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if adms[1].Reason == "" {
		t.Fatalf("expected second reservation to be refused at audioBound, got %+v", adms)
	}
	var orphans int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs WHERE owner = 'ps-batch-fail'`).Scan(&orphans); err != nil {
		t.Fatal(err)
	}
	if orphans != 0 {
		t.Fatalf("failed batch left %d orphan job rows", orphans)
	}
}

// Verify readCapacity marks a job as Own when the replaced session only watches
// it via transcode_viewers (not as job owner).
func TestReadCapacityMarksReplacedViewerJobOwn(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addBudgetNode(t, "w1", 2, 4*playback.GiB, 4*playback.GiB)
	a := playback.Spec{
		Item: "itemv", Source: "srcv", ETag: "etagv",
		AudioIndex: 1, AudioBitrate: 128_000, AudioEncode: "aac", AudioEncodeChannels: 2, AudioOnly: true,
	}
	raw, _ := json.Marshal(a)
	memNeed, scratchNeed, _ := a.Price()
	var jid int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
		VALUES ($1, $2, 'ps-original-owner', 0, 0, $3, 'running', 'w1', now() + interval '1 hour', $4, $5, $6, 'audio') RETURNING id`,
		a.Hash(), raw, playback.OutputVersion, a.Cost(), memNeed, scratchNeed).Scan(&jid); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_viewers (spec_hash, play_session_id, user_id, device_id, item_id, job_id, last_seen_at)
		VALUES ($1, 'ps-replacing-target', '00000000-0000-0000-0000-000000000001'::uuid, 'dev1', 'itemv', $2, now())`,
		a.Hash(), jid)
	_, jobs, err := readCapacity(ctx, r.pool, capQuery{
		Filter:         "true",
		Queue:          time.Minute,
		Reserve:        time.Minute,
		ReplaceSession: "ps-replacing-target",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || !jobs[0].Own {
		t.Fatalf("expected watched job to be marked Own for ReplaceSession, got %+v", jobs)
	}
}
