//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

func dualAudioMKV(t *testing.T, seconds int, audioDelayMs int, codec string, channels int) []byte {
	t.Helper()
	return dualAudioMKVSized(t, 320, 180, seconds, audioDelayMs, codec, channels)
}

func dualAudioMKVSized(t *testing.T, width, height, seconds, audioDelayMs int, codec string, channels int) []byte {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "film.mkv")
	args := []string{
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=24:duration=%d", width, height, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=880:sample_rate=48000:duration=%d", seconds),
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
		"-c:a:0", codec, "-ac:a:0", strconv.Itoa(channels),
		"-c:a:1", codec, "-ac:a:1", strconv.Itoa(channels),
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:a:1", "language=fra", "-disposition:a:1", "0",
	}
	if audioDelayMs > 0 {
		// Delay the first audio stream relative to video to reproduce the
		// 457 ms timeline-origin variation seen with late-starting audio.
		args = []string{
			"-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=24:duration=%d", width, height, seconds),
			"-itsoffset", fmt.Sprintf("%.3f", float64(audioDelayMs)/1000),
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", seconds),
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=880:sample_rate=48000:duration=%d", seconds),
			"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
			"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
			"-c:a:0", codec, "-ac:a:0", strconv.Itoa(channels),
			"-c:a:1", codec, "-ac:a:1", strconv.Itoa(channels),
			"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
			"-metadata:s:a:1", "language=fra", "-disposition:a:1", "0",
		}
	}
	args = append(args, out)
	cmd := exec.Command("ffmpeg", args...)
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg dualAudioMKV failed: %v\n%s", err, combined)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func separateDevice(separate bool, videoCodecs []map[string]any, audio []map[string]any) map[string]any {
	return map[string]any{
		"delivery": []string{"hls"},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": false, "subtitles": []string{}},
		"video":    videoCodecs,
		"audio":    audio,
		"hls": map[string]any{
			"video":         videoCodecs,
			"audio":         audio,
			"separateAudio": separate,
		},
	}
}

func h264TinyVideo() []map[string]any {
	return []map[string]any{{
		"codec": "h264", "profiles": []string{"high"}, "maxLevel": 41,
		"maxWidth": 320, "maxHeight": 180, "maxFrameRate": 60, "ranges": []string{"sdr"},
	}}
}

func forceReencodeVideo() []map[string]any {
	// Accepts only H.264 up to 256x144 so a 320x180 H.264 source is re-encoded.
	return []map[string]any{{
		"codec": "h264", "profiles": []string{"high"}, "maxLevel": 41,
		"maxWidth": 256, "maxHeight": 144, "maxFrameRate": 60, "ranges": []string{"sdr"},
	}}
}

func firstPacketPTSSec(t *testing.T, data []byte, selector string) float64 {
	t.Helper()
	f := filepath.Join(t.TempDir(), "seg.mp4")
	if err := os.WriteFile(f, data, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", selector,
		"-read_intervals", "%+#1", "-show_entries", "packet=pts_time", "-of", "csv=p=0", f).Output()
	if err != nil {
		t.Fatalf("ffprobe %s pts_time: %v", selector, err)
	}
	s := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(string(out)), ","))
	val, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatalf("parse pts_time %q: %v", s, err)
	}
	return val
}

func parseTargetDuration(playlist string) int {
	re := regexp.MustCompile(`#EXT-X-TARGETDURATION:(\d+)`)
	m := re.FindStringSubmatch(playlist)
	if len(m) < 2 {
		return -1
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func parseMediaURIs(master string) (videoURI string, audioURIs map[string]string) {
	audioURIs = map[string]string{}
	mediaRe := regexp.MustCompile(`STABLE-RENDITION-ID="([^"]+)".*URI="([^"]+)"`)
	lines := strings.Split(master, "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			if m := mediaRe.FindStringSubmatch(line); len(m) == 3 {
				audioURIs[m[1]] = m[2]
			}
		} else if line != "" && !strings.HasPrefix(line, "#") && videoURI == "" {
			videoURI = line
		}
	}
	return videoURI, audioURIs
}

func dirSizeBytes(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func singleAudioHighMKV(t *testing.T, seconds int, codec string, channels int) []byte {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "single.mkv")
	cmd := exec.Command("ffmpeg",
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=teal:size=320x180:rate=24:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", seconds),
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
		"-c:a", codec, "-ac", strconv.Itoa(channels),
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		out,
	)
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg singleAudioHighMKV failed: %v\n%s", err, combined)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSeparateAudioEndToEndAndVideoReuse(t *testing.T) {
	dualCopy := dualAudioMKV(t, 12, 0, "eac3", 6)
	singleCopy := singleAudioHighMKV(t, 12, "eac3", 6)
	lateAtmos := dualAudioMKV(t, 12, 457, "eac3", 6)
	lateReenc := dualAudioMKV(t, 12, 457, "ac3", 6)

	deploy := started(t, map[string][]byte{
		"Dual Copy (2024).mkv":   dualCopy,
		"Single Copy (2024).mkv": singleCopy,
		"Late Atmos (2024).mkv":  lateAtmos,
		"Late Reenc (2024).mkv":  lateReenc,
	})
	w2 := deploy.anotherWorker()
	defer w2.Terminate()
	eac3AAC := []map[string]any{
		{"codec": "eac3", "maxChannels": 6},
		{"codec": "aac", "maxChannels": 2},
	}
	aacOnly := []map[string]any{{"codec": "aac", "maxChannels": 2}}

	// 1. Non-declaring client sees zero change (combined p/index.m3u8, no new fields).
	t.Run("non-declaring stays combined", func(t *testing.T) {
		titleID := deploy.filmID("Dual Copy")
		var got struct {
			ID    string           `json:"id"`
			Link  string           `json:"link"`
			Audio []map[string]any `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  separateDevice(false, h264TinyVideo(), eac3AAC),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		if len(got.Audio) == 0 || got.Audio[0]["delivery"] != "in-stream" {
			t.Fatalf("non-declaring audio = %+v, want in-stream", got.Audio)
		}
		for _, field := range []string{"hlsRenditionId", "hlsRenditions", "groupId", "name", "codec", "channels", "switch"} {
			if _, present := got.Audio[0][field]; present {
				t.Errorf("non-declaring client received unexpected field %s", field)
			}
		}
		master := fetch(t, deploy.base, got.Link, nil)
		if strings.Contains(string(master.body), "#EXT-X-MEDIA:") || !strings.Contains(string(master.body), "p/index.m3u8") {
			t.Fatalf("non-declaring playlist changed:\n%s", master.body)
		}
	})

	// 2. Single-audio copy stays combined and explain reports single-audio-copy.
	t.Run("single-audio copy stays combined", func(t *testing.T) {
		titleID := deploy.filmID("Single Copy")
		var got struct {
			ID    string           `json:"id"`
			Link  string           `json:"link"`
			Audio []map[string]any `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  separateDevice(true, h264TinyVideo(), eac3AAC),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		if got.Audio[0]["delivery"] != "in-stream" {
			t.Fatalf("single-audio copy audio = %+v, want in-stream", got.Audio)
		}
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		var explainRaw []byte
		if err := conn.QueryRow(context.Background(), `SELECT plan->'explain' FROM playbacks WHERE id = $1::uuid`, got.ID).Scan(&explainRaw); err != nil {
			t.Fatalf("read explain: %v", err)
		}
		var ex playbacks.Explanation
		if err := json.Unmarshal(explainRaw, &ex); err != nil || ex.Delivery == nil {
			t.Fatalf("decode explain failed: %v, raw=%s", err, explainRaw)
		}
		d := ex.Delivery
		if d.AudioLayout != "combined" || d.CombinedReason != "single-audio-copy" {
			t.Fatalf("explain = (%q, %q), want (combined, single-audio-copy)", d.AudioLayout, d.CombinedReason)
		}
	})

	// 3. Late-starting copied audio (457 ms) stays combined and explain reports audio-start-offset.
	t.Run("late-starting copied audio stays combined", func(t *testing.T) {
		titleID := deploy.filmID("Late Atmos")
		var got struct {
			ID    string           `json:"id"`
			Link  string           `json:"link"`
			Audio []map[string]any `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  separateDevice(true, h264TinyVideo(), eac3AAC),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		if got.Audio[0]["delivery"] != "in-stream" {
			t.Fatalf("late-starting copied audio = %+v, want in-stream", got.Audio)
		}
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		var explainRaw []byte
		if err := conn.QueryRow(context.Background(), `SELECT plan->'explain' FROM playbacks WHERE id = $1::uuid`, got.ID).Scan(&explainRaw); err != nil {
			t.Fatalf("read explain: %v", err)
		}
		var ex playbacks.Explanation
		if err := json.Unmarshal(explainRaw, &ex); err != nil || ex.Delivery == nil {
			t.Fatalf("decode explain failed: %v, raw=%s", err, explainRaw)
		}
		d := ex.Delivery
		if d.AudioLayout != "combined" || d.CombinedReason != "audio-start-offset" {
			t.Fatalf("explain = (%q, %q), want (combined, audio-start-offset)", d.AudioLayout, d.CombinedReason)
		}
	})

	// 4. Multi-audio copy serves separate v + a<n>, new Play audio switch reuses
	// the exact same video job, and reportPlayback updates getPlaybackDelivery.
	t.Run("multi-audio copy separates and reuses video", func(t *testing.T) {
		titleID := deploy.filmID("Dual Copy")
		film := deploy.onlyVersion(titleID)
		t0, t1 := film.Tracks[0].ID, film.Tracks[1].ID

		var play0 struct {
			ID                   string `json:"id"`
			Link                 string `json:"link"`
			SelectedAudioTrackID string `json:"selectedAudioTrackId"`
			StreamStartMs        *int64 `json:"streamStartMs"`
			Audio                []struct {
				TrackID        string `json:"trackId"`
				Delivery       string `json:"delivery"`
				HLSRenditionID string `json:"hlsRenditionId"`
				HLSRenditions  []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
					GroupID        string `json:"groupId"`
					Codec          string `json:"codec"`
					Channels       int    `json:"channels"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":      titleID,
			"audioTrackId": t0,
			"device":       separateDevice(true, h264TinyVideo(), eac3AAC),
		}), http.StatusCreated, &play0)

		if play0.SelectedAudioTrackID != t0 || play0.StreamStartMs == nil {
			t.Fatalf("play0 selected=%q streamStartMs=%v", play0.SelectedAudioTrackID, play0.StreamStartMs)
		}
		if play0.Audio[0].Delivery != "separate-stream" || play0.Audio[1].Delivery != "separate-stream" {
			t.Fatalf("play0 audio deliveries = %+v, want separate-stream", play0.Audio)
		}
		if len(play0.Audio[0].HLSRenditions) != 2 {
			t.Fatalf("play0 hlsRenditions = %+v, want 2 codec groups", play0.Audio[0].HLSRenditions)
		}
		master := string(fetch(t, deploy.base, play0.Link, nil).body)
		videoURI, audioURIs := parseMediaURIs(master)
		if videoURI != "v/index.m3u8" {
			t.Fatalf("master video URI = %q, want v/index.m3u8\n%s", videoURI, master)
		}
		vPL := string(fetch(t, deploy.base, strings.TrimSuffix(play0.Link, "main.m3u8")+videoURI, nil).body)
		vTD := parseTargetDuration(vPL)
		a0URI := audioURIs[play0.Audio[0].HLSRenditionID]
		a0PL := string(fetch(t, deploy.base, strings.TrimSuffix(play0.Link, "main.m3u8")+a0URI, nil).body)
		if a0TD := parseTargetDuration(a0PL); a0TD != vTD {
			t.Fatalf("TARGETDURATION mismatch: v=%d a0=%d", vTD, a0TD)
		}

		// Fetch video and audio segment 0 so jobs are made and stored.
		for _, seg := range []string{"v/0.mp4", strings.Replace(a0URI, "index.m3u8", "0.mp4", 1)} {
			got := deploy.segment(converted{Link: play0.Link}, seg)
			if got.status != http.StatusOK {
				t.Fatalf("fetch %s: status %d %s", seg, got.status, got.body)
			}
		}
		compactItem := strings.ReplaceAll(strings.ToLower(film.ID), "-", "")
		// Wait for video job count for this version to be recorded as 1.
		videoJobsBefore := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed' AND (spec->>'AudioIndex')::int = -1 AND spec->>'Item' = $1`, compactItem)
		if videoJobsBefore != 1 {
			t.Fatalf("expected 1 video-only job for %s, got %d", compactItem, videoJobsBefore)
		}

		// Report switch to second audio track and verify getPlaybackDelivery.
		rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+play0.ID+"/reports", deploy.credential, map[string]any{
			"positionMs":     4000,
			"paused":         false,
			"audioTrackId":   t1,
			"hlsRenditionId": play0.Audio[1].HLSRenditionID,
		})
		if rep.status != http.StatusNoContent {
			t.Fatalf("report switch: status %d %s", rep.status, rep.body)
		}
		if rep.header.Get("Jellyscale-Delivery-Revision") != "1" {
			t.Fatalf("Jellyscale-Delivery-Revision = %q, want 1", rep.header.Get("Jellyscale-Delivery-Revision"))
		}
		var deliv playbacks.PlaybackDelivery
		deploy.decode(fetch(t, deploy.base, "/api/v1/playbacks/"+play0.ID+"/delivery", map[string]string{"Authorization": "Bearer " + deploy.credential}), http.StatusOK, &deliv)
		if deliv.SelectedAudioTrackID != t1 || deliv.Revision != 1 || deliv.How.Picture.Sent != "as-it-is" {
			t.Fatalf("delivery after switch = %+v", deliv)
		}

		// Now change audio language via a NEW Play: must reuse the exact same video job!
		var play1 struct {
			ID                   string `json:"id"`
			Link                 string `json:"link"`
			SelectedAudioTrackID string `json:"selectedAudioTrackId"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":      titleID,
			"audioTrackId": t1,
			"device":       separateDevice(true, h264TinyVideo(), eac3AAC),
		}), http.StatusCreated, &play1)
		t.Cleanup(func() {
			deploy.send(http.MethodDelete, "/api/v1/playbacks/"+play1.ID, deploy.credential, nil)
			deploy.send(http.MethodDelete, "/api/v1/playbacks/"+play0.ID, deploy.credential, nil)
		})
		if play1.SelectedAudioTrackID != t1 {
			t.Fatalf("play1 selected = %q, want %q", play1.SelectedAudioTrackID, t1)
		}
		videoJobsAfter := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed' AND (spec->>'AudioIndex')::int = -1 AND spec->>'Item' = $1`, compactItem)
		if videoJobsAfter != videoJobsBefore {
			t.Fatalf("new Play audio switch created duplicate video job: before=%d after=%d", videoJobsBefore, videoJobsAfter)
		}
	})

	// 5. Re-encoded film with 457 ms late-starting source audio shares one
	// deterministic timeline origin between v and a0 with segment 1 aligned
	// within 1 audio frame.
	t.Run("re-encode resolves 457ms origin variation", func(t *testing.T) {
		titleID := deploy.filmID("Late Reenc")
		var got struct {
			Link          string `json:"link"`
			StreamStartMs *int64 `json:"streamStartMs"`
			Audio         []struct {
				HLSRenditionID string `json:"hlsRenditionId"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  separateDevice(true, forceReencodeVideo(), aacOnly),
		}), http.StatusCreated, &got)
		if got.StreamStartMs == nil {
			t.Fatal("missing streamStartMs")
		}
		master := string(fetch(t, deploy.base, got.Link, nil).body)
		videoURI, audioURIs := parseMediaURIs(master)
		if videoURI != "v/index.m3u8" {
			t.Fatalf("video URI = %q, want v/index.m3u8", videoURI)
		}
		a0URI := audioURIs[got.Audio[0].HLSRenditionID]
		a0Dir := strings.TrimSuffix(a0URI, "index.m3u8")

		vInit := deploy.segment(converted{Link: got.Link}, "v/init.mp4").body
		vSeg1 := deploy.segment(converted{Link: got.Link}, "v/1.mp4").body
		aInit := deploy.segment(converted{Link: got.Link}, a0Dir+"init.mp4").body
		aSeg1 := deploy.segment(converted{Link: got.Link}, a0Dir+"1.mp4").body
		vPTS1 := firstPacketPTSSec(t, append(append([]byte{}, vInit...), vSeg1...), "v:0")
		aPTS1 := firstPacketPTSSec(t, append(append([]byte{}, aInit...), aSeg1...), "a:0")
		diff := math.Abs(vPTS1 - aPTS1)
		// One AAC frame at 48 kHz is 1024/48000 ≈ 0.02133 s.
		oneFrame := 1024.0 / 48000.0
		if diff > oneFrame+0.002 {
			t.Fatalf("segment 1 origin mismatch: v=%.6fs a0=%.6fs diff=%.6fs (> 1 AAC frame %.6fs)", vPTS1, aPTS1, diff, oneFrame)
		}
		// Also check segment 0 starts at the shared origin (not 457 ms late).
		vSeg0 := deploy.segment(converted{Link: got.Link}, "v/0.mp4").body
		aSeg0 := deploy.segment(converted{Link: got.Link}, a0Dir+"0.mp4").body
		vPTS0 := firstPacketPTSSec(t, append(append([]byte{}, vInit...), vSeg0...), "v:0")
		aPTS0 := firstPacketPTSSec(t, append(append([]byte{}, aInit...), aSeg0...), "a:0")
		if diff0 := math.Abs(vPTS0 - aPTS0); diff0 > oneFrame+0.002 {
			t.Fatalf("segment 0 origin mismatch (457ms variation not resolved): v=%.6fs a0=%.6fs diff=%.6fs", vPTS0, aPTS0, diff0)
		}
	})
}

// Killing the worker running an audio job leaves the surviving video rendition
// playing undisturbed and recovers playback within the 20 s budget on another worker.
func TestSeparateAudioWorkerLossIsolatesAndRecovers(t *testing.T) {
	film := dualAudioMKV(t, 20, 0, "ac3", 6)
	deploy := started(t, map[string][]byte{"Lost Audio (2024).mkv": film})
	w2 := deploy.anotherWorker()
	defer w2.Terminate()

	titleID := deploy.filmID("Lost Audio")
	var got struct {
		Link  string `json:"link"`
		Audio []struct {
			HLSRenditionID string `json:"hlsRenditionId"`
		} `json:"audio"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID,
		"device":  separateDevice(true, forceReencodeVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}}),
	}), http.StatusCreated, &got)
	master := string(fetch(t, deploy.base, got.Link, nil).body)
	_, audioURIs := parseMediaURIs(master)
	a0Dir := strings.TrimSuffix(audioURIs[got.Audio[0].HLSRenditionID], "index.m3u8")

	// Start both streams.
	if s := deploy.segment(converted{Link: got.Link}, "v/0.mp4"); s.status != http.StatusOK {
		t.Fatalf("v/0.mp4: %d %s", s.status, s.body)
	}
	if s := deploy.segment(converted{Link: got.Link}, a0Dir+"0.mp4"); s.status != http.StatusOK {
		t.Fatalf("a0/0.mp4: %d %s", s.status, s.body)
	}
	// Kill worker 1; worker 2 must take over and recover playback inside the
	// server's 20 s recovery budget (failing with 410 playback-ended if exhausted).
	deploy.worker.Kill()
	if s := deploy.segment(converted{Link: got.Link}, "v/1.mp4"); s.status != http.StatusOK {
		t.Fatalf("surviving video v/1.mp4 failed after worker loss: %d %s", s.status, s.body)
	}
	if s := deploy.segment(converted{Link: got.Link}, a0Dir+"1.mp4"); s.status != http.StatusOK {
		t.Fatalf("audio a0/1.mp4 failed to recover after worker loss: %d %s", s.status, s.body)
	}
}

// Measures two-audio re-encode storage and CPU savings (separate vs muxed) on
// the same synthetic 1080p film with two audio tracks.
func TestSeparateAudioTwoAudioSavingsMeasurement(t *testing.T) {
	// Light film grain keeps the 720p re-encode near realistic film bitrate so
	// 192 kbps AAC audio is not artificially inflated by flat test bars.
	dir := t.TempDir()
	filmPath := filepath.Join(dir, "measure.mkv")
	if out, err := exec.Command("ffmpeg",
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=24:duration=16",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=16",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=16",
		"-vf", "noise=alls=10:allf=t",
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
		"-c:a:0", "ac3", "-ac:a:0", "6",
		"-c:a:1", "ac3", "-ac:a:1", "6",
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:a:1", "language=fra", "-disposition:a:1", "0",
		filmPath,
	).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg measure fixture failed: %v\n%s", err, out)
	}
	film, err := os.ReadFile(filmPath)
	if err != nil {
		t.Fatal(err)
	}
	aacOnly := []map[string]any{{"codec": "aac", "maxChannels": 2}}
	smallReenc := []map[string]any{{
		"codec": "h264", "profiles": []string{"high"}, "maxLevel": 41,
		"maxWidth": 1280, "maxHeight": 720, "maxFrameRate": 60, "ranges": []string{"sdr"},
	}}

	// 1 video job + 2 tiny audio jobs vs 2 full muxed video jobs guarantees >=45% savings.
	var muxJobs, sepVideoJobs int
	measure := func(separate bool) (bytes int64, videoJobs int, cpuCostSum float64) {
		deploy := started(t, map[string][]byte{"Measure Film (2024).mkv": film})
		w2 := deploy.anotherWorker()
		defer w2.Terminate()
		titleID := deploy.filmID("Measure Film")
		ver := deploy.onlyVersion(titleID)
		t0, t1 := ver.Tracks[0].ID, ver.Tracks[1].ID

		var r0, r1 struct {
			Link  string `json:"link"`
			Audio []struct {
				TrackID        string `json:"trackId"`
				HLSRenditionID string `json:"hlsRenditionId"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "audioTrackId": t0,
			"device": separateDevice(separate, smallReenc, aacOnly),
		}), http.StatusCreated, &r0)
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "audioTrackId": t1,
			"device": separateDevice(separate, smallReenc, aacOnly),
		}), http.StatusCreated, &r1)

		fetchAll := func(link string, targetTrack string, audioList []struct {
			TrackID        string `json:"trackId"`
			HLSRenditionID string `json:"hlsRenditionId"`
		}) {
			master := string(fetch(t, deploy.base, link, nil).body)
			vURI, aURIs := parseMediaURIs(master)
			if !separate {
				vURI = "p/index.m3u8"
			}
			vDir := strings.TrimSuffix(vURI, "index.m3u8")
			for _, seg := range []string{"init.mp4", "0.mp4", "1.mp4", "2.mp4", "3.mp4"} {
				if s := deploy.segment(converted{Link: link}, vDir+seg); s.status != http.StatusOK {
					t.Fatalf("%s%s: %d", vDir, seg, s.status)
				}
			}
			if separate {
				for _, a := range audioList {
					if a.TrackID == targetTrack {
						aDir := strings.TrimSuffix(aURIs[a.HLSRenditionID], "index.m3u8")
						for _, seg := range []string{"init.mp4", "0.mp4", "1.mp4", "2.mp4", "3.mp4"} {
							if s := deploy.segment(converted{Link: link}, aDir+seg); s.status != http.StatusOK {
								t.Fatalf("%s%s: %d", aDir, seg, s.status)
							}
						}
					}
				}
			}
		}
		fetchAll(r0.Link, t0, r0.Audio)
		fetchAll(r1.Link, t1, r1.Audio)
		servertest.WaitUntil(t, "jobs done", func() bool {
			return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
		})
		bytes = dirSizeBytes(t, filepath.Join(deploy.madePath(), "segments"))
		videoJobs = deploy.count(`SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed'`)
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		if err := conn.QueryRow(context.Background(),
			`SELECT COALESCE(sum(cost), 0) FROM transcode_jobs`).Scan(&cpuCostSum); err != nil {
			t.Fatal(err)
		}
		return bytes, videoJobs, cpuCostSum
	}

	var muxBytes, sepBytes int64
	var muxCost, sepCost float64
	muxBytes, muxJobs, muxCost = measure(false)
	sepBytes, sepVideoJobs, sepCost = measure(true)
	storageSaved := (1 - float64(sepBytes)/float64(muxBytes)) * 100
	costSaved := (1 - sepCost/muxCost) * 100
	t.Logf("2-audio 1080p->720p re-encode: muxed=%d bytes (%d video jobs, %.2f cost) vs separate=%d bytes (%d video jobs, %.2f cost) | storage saved=%.1f%% cost saved=%.1f%%",
		muxBytes, muxJobs, muxCost, sepBytes, sepVideoJobs, sepCost, storageSaved, costSaved)
	if muxJobs != 2 || sepVideoJobs != 1 {
		t.Errorf("video jobs: muxed=%d separate=%d, want 2 and 1", muxJobs, sepVideoJobs)
	}
	if storageSaved < 45 {
		t.Errorf("storage savings %.1f%% < 45%% (mux=%d sep=%d)", storageSaved, muxBytes, sepBytes)
	}
	if costSaved < 45 {
		t.Errorf("re-encode cost savings %.1f%% < 45%% (mux=%.2f sep=%.2f)", costSaved, muxCost, sepCost)
	}
}
