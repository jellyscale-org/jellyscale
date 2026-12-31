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
	"sync"
	"testing"
	"time"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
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
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}},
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
				TrackID       string `json:"trackId"`
				Delivery      string `json:"delivery"`
				HLSRenditions []struct {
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
		a0URI := audioURIs[play0.Audio[0].HLSRenditions[0].HLSRenditionID]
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
			"hlsRenditionId": play0.Audio[1].HLSRenditions[0].HLSRenditionID,
		})
		if rep.status != http.StatusNoContent {
			t.Fatalf("report switch: status %d %s", rep.status, rep.body)
		}
		if rep.header.Get("Jellyscale-Delivery-Revision") != "1" {
			t.Fatalf("Jellyscale-Delivery-Revision = %q, want 1", rep.header.Get("Jellyscale-Delivery-Revision"))
		}
		var deliv playbacks.PlaybackDelivery
		deploy.decode(fetch(t, deploy.base, "/api/v1/playbacks/"+play0.ID+"/delivery", map[string]string{"Authorization": "Bearer " + deploy.credential}), http.StatusOK, &deliv)
		if deliv.VersionID == "" || deliv.SelectedAudioTrackID == nil || *deliv.SelectedAudioTrackID != t1 || deliv.Revision != 1 || deliv.How.Picture.Sent != "as-it-is" {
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
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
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
		a0URI := audioURIs[got.Audio[0].HLSRenditions[0].HLSRenditionID]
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

	// 6. Legacy reading missing startTicks stays combined instead of failing on the worker.
	t.Run("legacy missing startTicks stays combined", func(t *testing.T) {
		titleID := deploy.filmID("Dual Copy")
		film := deploy.onlyVersion(titleID)
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		var origTracks string
		if err := conn.QueryRow(context.Background(), `SELECT tracks::text FROM readings WHERE id = $1::uuid`, film.ID).Scan(&origTracks); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = conn.Exec(context.Background(), `UPDATE readings SET tracks = $2::jsonb WHERE id = $1::uuid`, film.ID, origTracks)
		})
		if _, err := conn.Exec(context.Background(), `UPDATE readings SET tracks = jsonb_set(tracks, '{tracks}', COALESCE((
			SELECT jsonb_agg(elem - 'startTicks' ORDER BY ord)
			FROM jsonb_array_elements(tracks->'tracks') WITH ORDINALITY AS t(elem, ord)
		), '[]'::jsonb)) WHERE id = $1::uuid`, film.ID); err != nil {
			t.Fatal(err)
		}
		var got struct {
			ID    string           `json:"id"`
			Audio []map[string]any `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  separateDevice(true, h264TinyVideo(), eac3AAC),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		if got.Audio[0]["delivery"] != "in-stream" {
			t.Fatalf("missing startTicks audio = %+v, want in-stream", got.Audio)
		}
		var explainRaw []byte
		if err := conn.QueryRow(context.Background(), `SELECT plan->'explain' FROM playbacks WHERE id = $1::uuid`, got.ID).Scan(&explainRaw); err != nil {
			t.Fatal(err)
		}
		var ex playbacks.Explanation
		if err := json.Unmarshal(explainRaw, &ex); err != nil || ex.Delivery == nil {
			t.Fatalf("decode explain failed: %v raw=%s", err, explainRaw)
		}
		if ex.Delivery.AudioLayout != "combined" || ex.Delivery.CombinedReason != "audio-start-offset" {
			t.Fatalf("explain = (%q, %q), want (combined, audio-start-offset)", ex.Delivery.AudioLayout, ex.Delivery.CombinedReason)
		}
	})
}

// AAC with +10 ms video start offset (priming packet at -21 ms) must stay
// combined instead of planning separate and failing on the worker.
// FLAC lossless stays combined as-it-is instead of converting to AAC.
// A failed alternate audio rendition (a1) answers 404 while v and a0 stay 200.
// Switching between audio tracks with different codecs and channels reuses the same video job.
func TestSeparateAudioEdgeSafetyAndAlternateIsolation(t *testing.T) {
	dir := t.TempDir()
	// AAC with +10 ms picture offset (video packet at +0.010 s, AAC priming
	// packet at -0.021 s, audio stream start_time at 0.000 s).
	vOnlyPath := filepath.Join(dir, "v_only.mkv")
	aOnlyPath := filepath.Join(dir, "a_only.mka")
	aacOffsetPath := filepath.Join(dir, "aac_offset.mkv")
	for _, args := range [][]string{
		{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=12",
			"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0", vOnlyPath},
		{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
			"-c:a", "aac", "-ac", "2", aOnlyPath},
		{"-nostdin", "-v", "error", "-y", "-itsoffset", "0.010", "-i", vOnlyPath, "-i", aOnlyPath, "-i", aOnlyPath,
			"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0", "-c", "copy",
			"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
			"-metadata:s:a:1", "language=fra", "-disposition:a:1", "0", aacOffsetPath},
	} {
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg aac_offset (%v): %v\n%s", args, err, out)
		}
	}
	aacOffset, err := os.ReadFile(aacOffsetPath)
	if err != nil {
		t.Fatal(err)
	}

	// FLAC lossless film.
	flacFilm := dualAudioMKV(t, 12, 0, "flac", 2)

	// Mixed codec/channel film: eng AC-3 6ch + fra AAC 2ch.
	mixedPath := filepath.Join(dir, "mixed.mkv")
	if out, err := exec.Command("ffmpeg",
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=12",
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
		"-c:a:0", "ac3", "-ac:a:0", "6",
		"-c:a:1", "aac", "-ac:a:1", "2",
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:a:1", "language=fra", "-disposition:a:1", "0",
		mixedPath,
	).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg mixed: %v\n%s", err, out)
	}
	mixedFilm, err := os.ReadFile(mixedPath)
	if err != nil {
		t.Fatal(err)
	}

	deploy := started(t, map[string][]byte{
		"AAC Offset (2024).mkv":  aacOffset,
		"FLAC Film (2024).mkv":   flacFilm,
		"Mixed Codec (2024).mkv": mixedFilm,
	})
	w2 := deploy.anotherWorker()
	defer w2.Terminate()

	t.Run("AAC +10ms offset stays combined and plays cleanly", func(t *testing.T) {
		titleID := deploy.filmID("AAC Offset")
		var got struct {
			ID    string           `json:"id"`
			Link  string           `json:"link"`
			Audio []map[string]any `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  separateDevice(true, h264TinyVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		if got.Audio[0]["delivery"] != "in-stream" {
			t.Fatalf("AAC +10ms audio = %+v, want in-stream", got.Audio)
		}
		if s := deploy.segment(converted{Link: got.Link}, "p/0.mp4"); s.status != http.StatusOK {
			t.Fatalf("combined p/0.mp4 failed: %d %s", s.status, s.body)
		}
	})

	t.Run("FLAC stays combined as-it-is", func(t *testing.T) {
		titleID := deploy.filmID("FLAC Film")
		var got struct {
			ID   string `json:"id"`
			Link string `json:"link"`
			How  struct {
				Sound struct {
					Sent  string `json:"sent"`
					Codec string `json:"codec"`
				} `json:"sound"`
			} `json:"how"`
			Audio []map[string]any `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device": separateDevice(true, h264TinyVideo(), []map[string]any{
				{"codec": "flac", "maxChannels": 6},
				{"codec": "aac", "maxChannels": 2},
			}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		if got.Audio[0]["delivery"] != "in-stream" || got.How.Sound.Codec != "flac" || got.How.Sound.Sent != "as-it-is" {
			t.Fatalf("FLAC play = audio:%+v how.sound:%+v, want combined flac as-it-is", got.Audio, got.How.Sound)
		}
	})

	t.Run("mixed codec/channel new Play reuses video job", func(t *testing.T) {
		titleID := deploy.filmID("Mixed Codec")
		film := deploy.onlyVersion(titleID)
		t0, t1 := film.Tracks[0].ID, film.Tracks[1].ID
		dev := separateDevice(true, h264TinyVideo(), []map[string]any{
			{"codec": "ac3", "maxChannels": 6},
			{"codec": "aac", "maxChannels": 2},
		})
		var p0, p1 struct {
			ID    string `json:"id"`
			Link  string `json:"link"`
			Audio []struct {
				TrackID       string `json:"trackId"`
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "audioTrackId": t0, "device": dev}), http.StatusCreated, &p0)
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "audioTrackId": t1, "device": dev}), http.StatusCreated, &p1)
		t.Cleanup(func() {
			deploy.send(http.MethodDelete, "/api/v1/playbacks/"+p0.ID, deploy.credential, nil)
			deploy.send(http.MethodDelete, "/api/v1/playbacks/"+p1.ID, deploy.credential, nil)
		})
		if s := deploy.segment(converted{Link: p0.Link}, "v/0.mp4"); s.status != http.StatusOK {
			t.Fatalf("p0 v/0.mp4: %d %s", s.status, s.body)
		}
		if s := deploy.segment(converted{Link: p1.Link}, "v/0.mp4"); s.status != http.StatusOK {
			t.Fatalf("p1 v/0.mp4: %d %s", s.status, s.body)
		}
		compactItem := strings.ReplaceAll(strings.ToLower(film.ID), "-", "")
		videoJobs := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed' AND (spec->>'AudioIndex')::int = -1 AND spec->>'Item' = $1`, compactItem)
		if videoJobs != 1 {
			t.Fatalf("mixed codec/channel new Play created %d video jobs, want 1", videoJobs)
		}
	})

	t.Run("failed alternate audio leaves video and active audio running", func(t *testing.T) {
		titleID := deploy.filmID("Mixed Codec")
		film := deploy.onlyVersion(titleID)
		t0, t1 := film.Tracks[0].ID, film.Tracks[1].ID
		dev := separateDevice(true, forceReencodeVideo(), []map[string]any{
			{"codec": "aac", "maxChannels": 2},
		})
		var got struct {
			ID    string `json:"id"`
			Link  string `json:"link"`
			Audio []struct {
				TrackID       string `json:"trackId"`
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "audioTrackId": t0, "device": dev}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		master := string(fetch(t, deploy.base, got.Link, nil).body)
		_, audioURIs := parseMediaURIs(master)
		var a0Dir, a1Dir string
		for _, a := range got.Audio {
			if a.TrackID == t0 {
				a0Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
			} else if a.TrackID == t1 {
				a1Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
			}
		}
		// Start v and a0 normally.
		if s := deploy.segment(converted{Link: got.Link}, "v/0.mp4"); s.status != http.StatusOK {
			t.Fatalf("v/0.mp4: %d %s", s.status, s.body)
		}
		if s := deploy.segment(converted{Link: got.Link}, a0Dir+"0.mp4"); s.status != http.StatusOK {
			t.Fatalf("a0/0.mp4: %d %s", s.status, s.body)
		}
		// Point a1's stored spec to an invalid output_version/hash by inserting a failed job for a1's spec.
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		a1Name := strings.TrimSuffix(a1Dir, "/")
		var a1Hash string
		if err := conn.QueryRow(context.Background(), `SELECT plan->'streams'->$2->>'hash' FROM playbacks WHERE id = $1::uuid`, got.ID, a1Name).Scan(&a1Hash); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, error, ended_at, kind)
			VALUES ($1, (SELECT plan->'streams'->$2->'spec' FROM playbacks WHERE id = $3::uuid), $3, 0, 0, $4, 'failed', 'forced alternate failure', now(), 'audio')`,
			a1Hash, a1Name, got.ID, spec.OutputVersion); err != nil {
			t.Fatal(err)
		}
		// Requesting a1 fails with 404 not-offered, NOT 410 playback-ended.
		if s := deploy.segment(converted{Link: got.Link}, a1Dir+"0.mp4"); s.status != http.StatusNotFound {
			t.Fatalf("failed alternate %s0.mp4: got %d %s, want 404 not-offered", a1Dir, s.status, s.body)
		}
		// Surviving video and active audio continue answering 200.
		if s := deploy.segment(converted{Link: got.Link}, "v/1.mp4"); s.status != http.StatusOK {
			t.Fatalf("surviving v/1.mp4 after alternate failure: %d %s", s.status, s.body)
		}
		if s := deploy.segment(converted{Link: got.Link}, a0Dir+"1.mp4"); s.status != http.StatusOK {
			t.Fatalf("surviving a0/1.mp4 after alternate failure: %d %s", s.status, s.body)
		}
	})
}

// Killing the worker running an audio job leaves the surviving video rendition
// playing undisturbed and recovers playback within the 20 s budget on another worker.
func TestSeparateAudioWorkerLossIsolatesAndRecovers(t *testing.T) {
	film := dualAudioMKV(t, 24, 0, "ac3", 6)
	deploy := started(t, map[string][]byte{"Lost Audio (2024).mkv": film})

	titleID := deploy.filmID("Lost Audio")
	var got struct {
		ID    string `json:"id"`
		Link  string `json:"link"`
		Audio []struct {
			HLSRenditions []struct {
				HLSRenditionID string `json:"hlsRenditionId"`
			} `json:"hlsRenditions"`
		} `json:"audio"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID,
		"device":  separateDevice(true, forceReencodeVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}}),
	}), http.StatusCreated, &got)
	master := string(fetch(t, deploy.base, got.Link, nil).body)
	_, audioURIs := parseMediaURIs(master)
	a0Dir := strings.TrimSuffix(audioURIs[got.Audio[0].HLSRenditions[0].HLSRenditionID], "index.m3u8")

	// Start both streams while only deploy.worker exists so deploy.worker is
	// guaranteed to own the audio job before the second worker joins.
	if s := deploy.segment(converted{Link: got.Link}, "v/0.mp4"); s.status != http.StatusOK {
		t.Fatalf("v/0.mp4: %d %s", s.status, s.body)
	}
	if s := deploy.segment(converted{Link: got.Link}, a0Dir+"0.mp4"); s.status != http.StatusOK {
		t.Fatalf("a0/0.mp4: %d %s", s.status, s.body)
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	a0Name := strings.TrimSuffix(a0Dir, "/")
	var a0Hash, origWorker string
	if err := conn.QueryRow(context.Background(), `SELECT plan->'streams'->$2->>'hash' FROM playbacks WHERE id = $1::uuid`, got.ID, a0Name).Scan(&a0Hash); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(context.Background(), `SELECT COALESCE(worker, '') FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`, a0Hash).Scan(&origWorker); err != nil || origWorker == "" {
		t.Fatalf("expected deploy.worker to own a0 job before kill, got worker=%q err=%v", origWorker, err)
	}

	// Kill deploy.worker BEFORE removing segment 1 so it cannot rewrite it.
	deploy.worker.Kill()
	// Ensure segment 1 is not yet stored on disk and mark the job running with
	// an expired lease on origWorker so w2 must genuinely recover and produce it.
	_ = filepath.WalkDir(filepath.Join(deploy.madePath(), "segments"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(p, a0Hash) && strings.HasSuffix(p, "/1.mp4") {
			_ = os.Remove(p)
		}
		return nil
	})
	if _, err := conn.Exec(context.Background(), `UPDATE transcode_jobs SET next_segment = 1, state = 'running', worker = $2, lease_expires_at = now() - interval '1 second' WHERE spec_hash = $1`, a0Hash, origWorker); err != nil {
		t.Fatal(err)
	}
	w2 := deploy.anotherWorker()
	defer w2.Terminate()
	if s := deploy.segment(converted{Link: got.Link}, "v/1.mp4"); s.status != http.StatusOK {
		t.Fatalf("surviving video v/1.mp4 failed after worker loss: %d %s", s.status, s.body)
	}
	if s := deploy.segment(converted{Link: got.Link}, a0Dir+"1.mp4"); s.status != http.StatusOK {
		t.Fatalf("audio a0/1.mp4 failed to recover after worker loss: %d %s", s.status, s.body)
	}
	var newWorker string
	if err := conn.QueryRow(context.Background(), `SELECT COALESCE(worker, '') FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`, a0Hash).Scan(&newWorker); err != nil {
		t.Fatal(err)
	}
	if newWorker == "" || newWorker == origWorker {
		t.Fatalf("expected surviving worker to take over a0 job (orig=%q new=%q)", origWorker, newWorker)
	}
}

// Requesting two audio tracks of the same playback concurrently (brief
// two-audio overlap) returns 200 for both without ending the playback, and an
// on-demand prepared fallback at a full audio bound falls back to combined
// delivery (201) rather than returning 503 machines-busy.
func TestSeparateAudioConcurrentOverlapAndOnDemandFallback(t *testing.T) {
	t.Run("concurrent two-audio overlap succeeds", func(t *testing.T) {
		film := dualAudioMKV(t, 16, 0, "ac3", 6)
		deploy := started(t, map[string][]byte{"Overlap Film (2024).mkv": film})
		titleID := deploy.filmID("Overlap Film")
		ver := deploy.onlyVersion(titleID)
		t0, t1 := ver.Tracks[0].ID, ver.Tracks[1].ID
		var got struct {
			ID    string `json:"id"`
			Link  string `json:"link"`
			Audio []struct {
				TrackID       string `json:"trackId"`
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":      titleID,
			"audioTrackId": t0,
			"device":       separateDevice(true, forceReencodeVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		master := string(fetch(t, deploy.base, got.Link, nil).body)
		_, audioURIs := parseMediaURIs(master)
		var a0Dir, a1Dir string
		for _, a := range got.Audio {
			if a.TrackID == t0 {
				a0Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
			} else if a.TrackID == t1 {
				a1Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
			}
		}
		var wg sync.WaitGroup
		var s0, s1 answer
		wg.Add(2)
		go func() { defer wg.Done(); s0 = deploy.segment(converted{Link: got.Link}, a0Dir+"0.mp4") }()
		go func() { defer wg.Done(); s1 = deploy.segment(converted{Link: got.Link}, a1Dir+"0.mp4") }()
		wg.Wait()
		if s0.status != http.StatusOK || s1.status != http.StatusOK {
			t.Fatalf("concurrent overlap failed: a0=%d %s | a1=%d %s", s0.status, s0.body, s1.status, s1.body)
		}
		if sv := deploy.segment(converted{Link: got.Link}, "v/1.mp4"); sv.status != http.StatusOK {
			t.Fatalf("video v/1.mp4 after concurrent audio overlap: %d %s", sv.status, sv.body)
		}
	})

	t.Run("on-demand prepared fallback at full audio bound serves combined", func(t *testing.T) {
		film := dualAudioMKVSized(t, 3840, 2160, 4, 0, "ac3", 6)
		deploy := started(t, map[string][]byte{"Slow Prepared (2024).mkv": film}, preparing, func(r *rig) {
			for i, line := range r.lines {
				if strings.HasPrefix(line, "worker.cores =") {
					r.lines[i] = "worker.cores = 1.8"
				}
			}
		})
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		var workerID string
		if err := conn.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE cores > 0 LIMIT 1`).Scan(&workerID); err != nil {
			t.Fatal(err)
		}
		// Fill all 8 audio slots using copied-audio cost (0.02 each, 0.16 total)
		// so the 1.6-core live combined fallback fits on the 1.8-core worker
		// while the separate audio reservation is refused by audioBound.
		for i := range 8 {
			specJSON := fmt.Sprintf(`{"Item":"fill","Source":"f%d","ETag":"e","AudioIndex":1,"AudioBitrate":128000,"AudioCopy":"aac","AudioOnly":true}`, i)
			if _, err := conn.Exec(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
				VALUES ($1, $2::jsonb, $3, 0, 0, $5, 'running', $4, now() + interval '1 hour', 0.02, 104857600, 1440000, 'audio')`,
				fmt.Sprintf("fillhash-%d", i), specJSON, fmt.Sprintf("ps-fill-%d", i), workerID, spec.OutputVersion); err != nil {
				t.Fatal(err)
			}
		}
		titleID := deploy.filmID("Slow Prepared")
		var got struct {
			ID    string           `json:"id"`
			Audio []map[string]any `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device": separateDevice(true, []map[string]any{{
				"codec": "h264", "profiles": []string{"high"}, "maxLevel": 41,
				"maxWidth": 1920, "maxHeight": 1080, "maxFrameRate": 60, "ranges": []string{"sdr"},
			}}, []map[string]any{{"codec": "aac", "maxChannels": 2}}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		if len(got.Audio) == 0 || got.Audio[0]["delivery"] != "in-stream" {
			t.Fatalf("expected combined fallback at full audio bound, got audio=%+v", got.Audio)
		}
		var explainRaw []byte
		if err := conn.QueryRow(context.Background(), `SELECT plan->'explain' FROM playbacks WHERE id = $1::uuid`, got.ID).Scan(&explainRaw); err != nil {
			t.Fatal(err)
		}
		var ex playbacks.Explanation
		if err := json.Unmarshal(explainRaw, &ex); err != nil || ex.Delivery == nil {
			t.Fatalf("decode explain failed: %v raw=%s", err, explainRaw)
		}
		if ex.Delivery.AudioLayout != "combined" || ex.Delivery.CombinedReason != "separate-admission-refused" {
			t.Fatalf("explain = (%q, %q), want (combined, separate-admission-refused)", ex.Delivery.AudioLayout, ex.Delivery.CombinedReason)
		}
	})
}

// Verifies two guarantees for separate audio:
//  1. A waiting selected audio stream never answers 409 stream-moved (only
//     retired picture streams do).
//  2. A reported in-session audio switch at a full audioBound (8/8) frees the
//     old track's slot and serves the new track within one hold (<= 8 running).
func TestSeparateAudioInSessionSwitchAtBoundAndNoStreamMoved(t *testing.T) {
	t.Run("waiting audio stream returns 503 never 409 stream-moved", func(t *testing.T) {
		film := dualAudioMKV(t, 16, 0, "ac3", 6)
		deploy := started(t, map[string][]byte{"Wait Audio (2024).mkv": film})
		titleID := deploy.filmID("Wait Audio")
		var got struct {
			ID    string `json:"id"`
			Link  string `json:"link"`
			Audio []struct {
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  separateDevice(true, forceReencodeVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		master := string(fetch(t, deploy.base, got.Link, nil).body)
		_, audioURIs := parseMediaURIs(master)
		a0Dir := strings.TrimSuffix(audioURIs[got.Audio[0].HLSRenditions[0].HLSRenditionID], "index.m3u8")
		if s := deploy.segment(converted{Link: got.Link}, "v/0.mp4"); s.status != http.StatusOK {
			t.Fatalf("v/0.mp4: %d %s", s.status, s.body)
		}
		if s := deploy.segment(converted{Link: got.Link}, a0Dir+"0.mp4"); s.status != http.StatusOK {
			t.Fatalf("a0/0.mp4: %d %s", s.status, s.body)
		}
		deploy.worker.Kill()
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		a0Name := strings.TrimSuffix(a0Dir, "/")
		var a0Hash string
		if err := conn.QueryRow(context.Background(), `SELECT plan->'streams'->$2->>'hash' FROM playbacks WHERE id = $1::uuid`, got.ID, a0Name).Scan(&a0Hash); err != nil {
			t.Fatal(err)
		}
		_ = filepath.WalkDir(filepath.Join(deploy.madePath(), "segments"), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.Contains(p, a0Hash) && strings.HasSuffix(p, "/1.mp4") {
				_ = os.Remove(p)
			}
			return nil
		})
		if _, err := conn.Exec(context.Background(), `UPDATE transcode_jobs SET next_segment = 1, state = 'running', lease_expires_at = now() - interval '1 second' WHERE spec_hash = $1`, a0Hash); err != nil {
			t.Fatal(err)
		}
		s := fetch(t, deploy.base, (converted{Link: got.Link}).in(a0Dir+"1.mp4"), nil)
		if s.status == http.StatusConflict {
			t.Fatalf("waiting audio stream returned 409 stream-moved: %s", s.body)
		}
		if s.status != http.StatusServiceUnavailable {
			t.Fatalf("waiting audio stream = %d %s, want 503 unavailable", s.status, s.body)
		}
	})

	t.Run("reported in-session switch at full audio bound serves within one hold", func(t *testing.T) {
		// Use a 600 s source so the old audio job stays running until the
		// report cancels it rather than finishing on its own before the switch.
		longDir := t.TempDir()
		longPath := filepath.Join(longDir, "bound.mkv")
		if out, err := exec.Command("ffmpeg",
			"-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=600",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=600",
			"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=600",
			"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
			"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
			"-c:a:0", "eac3", "-ac:a:0", "6",
			"-c:a:1", "eac3", "-ac:a:1", "6",
			"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
			"-metadata:s:a:1", "language=fra", "-disposition:a:1", "0",
			longPath,
		).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg long bound fixture: %v\n%s", err, out)
		}
		film, err := os.ReadFile(longPath)
		if err != nil {
			t.Fatal(err)
		}
		deploy := started(t, map[string][]byte{"Bound Switch (2024).mkv": film})
		titleID := deploy.filmID("Bound Switch")
		ver := deploy.onlyVersion(titleID)
		t0, t1 := ver.Tracks[0].ID, ver.Tracks[1].ID
		var got struct {
			ID    string `json:"id"`
			Link  string `json:"link"`
			Audio []struct {
				TrackID       string `json:"trackId"`
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":      titleID,
			"audioTrackId": t0,
			"device":       separateDevice(true, h264TinyVideo(), []map[string]any{{"codec": "eac3", "maxChannels": 6}}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		master := string(fetch(t, deploy.base, got.Link, nil).body)
		_, audioURIs := parseMediaURIs(master)
		var a0Dir, a1Dir, r0, r1 string
		for _, a := range got.Audio {
			if a.TrackID == t0 {
				a0Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
				r0 = a.HLSRenditions[0].HLSRenditionID
			} else if a.TrackID == t1 {
				a1Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
				r1 = a.HLSRenditions[0].HLSRenditionID
			}
		}
		if s := deploy.segment(converted{Link: got.Link}, "v/0.mp4"); s.status != http.StatusOK {
			t.Fatalf("v/0.mp4: %d %s", s.status, s.body)
		}
		if s := deploy.segment(converted{Link: got.Link}, a0Dir+"0.mp4"); s.status != http.StatusOK {
			t.Fatalf("a0/0.mp4: %d %s", s.status, s.body)
		}
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		var workerID string
		if err := conn.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE cores > 0 LIMIT 1`).Scan(&workerID); err != nil {
			t.Fatal(err)
		}
		a0Name := strings.TrimSuffix(a0Dir, "/")
		var a0Hash string
		if err := conn.QueryRow(context.Background(), `SELECT plan->'streams'->$2->>'hash' FROM playbacks WHERE id = $1::uuid`, got.ID, a0Name).Scan(&a0Hash); err != nil {
			t.Fatal(err)
		}
		// Keep a0 in running state (with live viewer row) and occupy the
		// remaining 7 audio slots so the worker sits at exactly 8/8 audioBound.
		if _, err := conn.Exec(context.Background(), `UPDATE transcode_jobs SET state = 'running', worker = $2, lease_expires_at = now() + interval '1 hour', next_segment = 1 WHERE spec_hash = $1`, a0Hash, workerID); err != nil {
			t.Fatal(err)
		}
		for i := range 7 {
			specJSON := fmt.Sprintf(`{"Item":"fill","Source":"b%d","ETag":"e","AudioIndex":1,"AudioBitrate":128000,"AudioCopy":"eac3","AudioOnly":true}`, i)
			if _, err := conn.Exec(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
				VALUES ($1, $2::jsonb, $3, 0, 0, $5, 'running', $4, now() + interval '1 hour', 0.02, 104857600, 1440000, 'audio')`,
				fmt.Sprintf("boundfill-%d", i), specJSON, fmt.Sprintf("ps-boundfill-%d", i), workerID, spec.OutputVersion); err != nil {
				t.Fatal(err)
			}
		}
		rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+got.ID+"/reports", deploy.credential, map[string]any{
			"positionMs":     0,
			"paused":         false,
			"hlsRenditionId": r1,
		})
		if rep.status != http.StatusNoContent {
			t.Fatalf("report switch: %d %s", rep.status, rep.body)
		}
		s := fetch(t, deploy.base, (converted{Link: got.Link}).in(a1Dir+"0.mp4"), nil)
		if s.status != http.StatusOK {
			t.Fatalf("in-session switch at full audio bound returned %d %s, want 200 on first ask", s.status, s.body)
		}
		var runningAudio int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND kind = 'audio' AND worker = $1`, workerID).Scan(&runningAudio); err != nil {
			t.Fatal(err)
		}
		if runningAudio > 8 {
			t.Fatalf("running audio jobs = %d, exceeds audioBound 8", runningAudio)
		}
		var oldState string
		if err := conn.QueryRow(context.Background(), `SELECT state FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`, a0Hash).Scan(&oldState); err != nil {
			t.Fatal(err)
		}
		if oldState != "cancelled" {
			t.Fatalf("abandoned audio job state = %q, want cancelled", oldState)
		}
		// Switching back (a0 -> a1 -> a0) while the playback is live must NOT
		// answer 410 playback-ended; both stored and newly requested segments
		// of the previously left track must return 200.
		repBack := deploy.send(http.MethodPost, "/api/v1/playbacks/"+got.ID+"/reports", deploy.credential, map[string]any{
			"positionMs":     0,
			"paused":         false,
			"hlsRenditionId": r0,
		})
		if repBack.status != http.StatusNoContent {
			t.Fatalf("report switch back: %d %s", repBack.status, repBack.body)
		}
		if sBack := fetch(t, deploy.base, (converted{Link: got.Link}).in(a0Dir+"0.mp4"), nil); sBack.status != http.StatusOK {
			t.Fatalf("switch back to a0/0.mp4 returned %d %s, want 200", sBack.status, sBack.body)
		}
		if sBack1 := deploy.segment(converted{Link: got.Link}, a0Dir+"1.mp4"); sBack1.status != http.StatusOK {
			t.Fatalf("switch back to a0/1.mp4 returned %d %s, want 200", sBack1.status, sBack1.body)
		}
		// Also verify switching away never leaves an already-ended playback usable.
		deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil)
		if sEnded := fetch(t, deploy.base, (converted{Link: got.Link}).in(a0Dir+"0.mp4"), nil); sEnded.status != http.StatusGone {
			t.Fatalf("ended playback a0/0.mp4 returned %d %s, want 410 playback-ended", sEnded.status, sEnded.body)
		}
	})

	t.Run("leftover old-track request at full audio bound cannot starve reported switch", func(t *testing.T) {
		longDir := t.TempDir()
		longPath := filepath.Join(longDir, "leftover.mkv")
		if out, err := exec.Command("ffmpeg",
			"-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=navy:size=320x180:rate=24:duration=600",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=600",
			"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=600",
			"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
			"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
			"-c:a:0", "eac3", "-ac:a:0", "6",
			"-c:a:1", "eac3", "-ac:a:1", "6",
			"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
			"-metadata:s:a:1", "language=fra", "-disposition:a:1", "0",
			longPath,
		).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg long leftover fixture: %v\n%s", err, out)
		}
		film, err := os.ReadFile(longPath)
		if err != nil {
			t.Fatal(err)
		}
		deploy := started(t, map[string][]byte{"Leftover Switch (2024).mkv": film})
		titleID := deploy.filmID("Leftover Switch")
		ver := deploy.onlyVersion(titleID)
		t0, t1 := ver.Tracks[0].ID, ver.Tracks[1].ID
		var got struct {
			ID    string `json:"id"`
			Link  string `json:"link"`
			Audio []struct {
				TrackID       string `json:"trackId"`
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":      titleID,
			"audioTrackId": t0,
			"device":       separateDevice(true, h264TinyVideo(), []map[string]any{{"codec": "eac3", "maxChannels": 6}}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		master := string(fetch(t, deploy.base, got.Link, nil).body)
		_, audioURIs := parseMediaURIs(master)
		var a0Dir, a1Dir, r1 string
		for _, a := range got.Audio {
			if a.TrackID == t0 {
				a0Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
			} else if a.TrackID == t1 {
				a1Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
				r1 = a.HLSRenditions[0].HLSRenditionID
			}
		}
		if s := deploy.segment(converted{Link: got.Link}, "v/0.mp4"); s.status != http.StatusOK {
			t.Fatalf("v/0.mp4: %d %s", s.status, s.body)
		}
		if s := deploy.segment(converted{Link: got.Link}, a0Dir+"0.mp4"); s.status != http.StatusOK {
			t.Fatalf("a0/0.mp4: %d %s", s.status, s.body)
		}
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		var workerID string
		if err := conn.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE cores > 0 LIMIT 1`).Scan(&workerID); err != nil {
			t.Fatal(err)
		}
		a0Name := strings.TrimSuffix(a0Dir, "/")
		var a0Hash string
		if err := conn.QueryRow(context.Background(), `SELECT plan->'streams'->$2->>'hash' FROM playbacks WHERE id = $1::uuid`, got.ID, a0Name).Scan(&a0Hash); err != nil {
			t.Fatal(err)
		}
		var origJobID int64
		if err := conn.QueryRow(context.Background(), `SELECT id FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`, a0Hash).Scan(&origJobID); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(context.Background(), `UPDATE transcode_jobs SET state = 'running', worker = $2, lease_expires_at = now() + interval '1 hour', next_segment = 1 WHERE id = $1`, origJobID, workerID); err != nil {
			t.Fatal(err)
		}
		for i := range 7 {
			specJSON := fmt.Sprintf(`{"Item":"fill","Source":"l%d","ETag":"e","AudioIndex":1,"AudioBitrate":128000,"AudioCopy":"eac3","AudioOnly":true}`, i)
			if _, err := conn.Exec(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
				VALUES ($1, $2::jsonb, $3, 0, 0, $5, 'running', $4, now() + interval '1 hour', 0.02, 104857600, 1440000, 'audio')`,
				fmt.Sprintf("leftoverfill-%d", i), specJSON, fmt.Sprintf("ps-leftoverfill-%d", i), workerID, spec.OutputVersion); err != nil {
				t.Fatal(err)
			}
		}

		// Hold an unmade old-track request open across the reported switch.
		oldDone := make(chan answer, 1)
		go func() {
			oldDone <- fetch(t, deploy.base, (converted{Link: got.Link}).in(a0Dir+"50.mp4"), nil)
		}()
		waitFor(t, "waiting old-track request to enter WatchFirst for segment 50", func() bool {
			var seg int
			err := conn.QueryRow(context.Background(), `SELECT segment FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2 AND NOT stopped`, strings.ToLower(got.ID), a0Hash).Scan(&seg)
			return err == nil && seg == 50
		})

		rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+got.ID+"/reports", deploy.credential, map[string]any{
			"positionMs":     0,
			"paused":         false,
			"hlsRenditionId": r1,
		})
		if rep.status != http.StatusNoContent {
			t.Fatalf("report switch: %d %s", rep.status, rep.body)
		}

		// Wait until the waiting old-track request sees the report-time
		// cancellation and restarts a0 into the freed 8th slot.
		waitFor(t, "waiting old-track request to restart a0 after cancellation", func() bool {
			var count int
			err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND id > $2 AND state IN ('queued', 'running')`, a0Hash, origJobID).Scan(&count)
			return err == nil && count > 0
		})

		// Asking for the reported active track must reclaim the freed slot from
		// the restarted abandoned track and succeed on the first ask.
		sNew := fetch(t, deploy.base, (converted{Link: got.Link}).in(a1Dir+"0.mp4"), nil)
		if sNew.status != http.StatusOK {
			t.Fatalf("reported active track a1/0.mp4 returned %d %s, want 200 on first ask", sNew.status, sNew.body)
		}
		var runningAudio int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND kind = 'audio' AND worker = $1`, workerID).Scan(&runningAudio); err != nil {
			t.Fatal(err)
		}
		if runningAudio > 8 {
			t.Fatalf("running audio jobs = %d, exceeds audioBound 8", runningAudio)
		}
		var endedAt *time.Time
		if err := conn.QueryRow(context.Background(), `SELECT ended_at FROM playbacks WHERE id = $1::uuid`, got.ID).Scan(&endedAt); err != nil {
			t.Fatal(err)
		}
		if endedAt != nil {
			t.Fatalf("playback ended unexpectedly at %v", *endedAt)
		}
		oldAns := <-oldDone
		if oldAns.status == http.StatusGone {
			t.Fatalf("old-track request returned 410 %s on a live playback", oldAns.body)
		}
	})

	t.Run("outgoing asks and reports after switch never cancel incoming track", func(t *testing.T) {
		film := dualAudioMKV(t, 16, 0, "ac3", 6)
		realFFmpeg, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Fatal(err)
		}
		gateDir := t.TempDir()
		gateFile := filepath.Join(gateDir, "release")
		binDir := t.TempDir()
		// Hold only the incoming track's audio encode (stream index 1) until
		// the test releases it so every outgoing ask and report lands while an
		// incoming job is genuinely queued or running.
		shim := fmt.Sprintf("#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"0:1\" ]; then\n    i=0\n    while [ ! -f %q ] && [ $i -lt 300 ]; do\n      sleep 0.05\n      i=$((i+1))\n    done\n    break\n  fi\ndone\nexec %q \"$@\"\n", gateFile, realFFmpeg)
		if err := os.WriteFile(filepath.Join(binDir, "ffmpeg"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		deploy := started(t, map[string][]byte{"Incoming Overlap (2024).mkv": film})
		titleID := deploy.filmID("Incoming Overlap")
		ver := deploy.onlyVersion(titleID)
		t0, t1 := ver.Tracks[0].ID, ver.Tracks[1].ID
		var got struct {
			ID    string `json:"id"`
			Link  string `json:"link"`
			Audio []struct {
				TrackID       string `json:"trackId"`
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":      titleID,
			"audioTrackId": t0,
			"device":       separateDevice(true, forceReencodeVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() {
			_ = os.WriteFile(gateFile, nil, 0o644)
			deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil)
		})
		master := string(fetch(t, deploy.base, got.Link, nil).body)
		_, audioURIs := parseMediaURIs(master)
		var a0Dir, a1Dir, r1 string
		for _, a := range got.Audio {
			if a.TrackID == t0 {
				a0Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
			} else if a.TrackID == t1 {
				a1Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
				r1 = a.HLSRenditions[0].HLSRenditionID
			}
		}
		// Report switch to a1 and confirm a1/0.mp4 is served cleanly.
		if rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+got.ID+"/reports", deploy.credential, map[string]any{
			"positionMs":     0,
			"paused":         false,
			"hlsRenditionId": r1,
		}); rep.status != http.StatusNoContent {
			t.Fatalf("report switch to a1: %d %s", rep.status, rep.body)
		}
		if s := deploy.segment(converted{Link: got.Link}, a1Dir+"0.mp4"); s.status != http.StatusOK {
			t.Fatalf("a1/0.mp4: %d %s", s.status, s.body)
		}
		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())
		a0Name := strings.TrimSuffix(a0Dir, "/")
		var a0Hash string
		if err := conn.QueryRow(context.Background(), `SELECT plan->'streams'->$2->>'hash' FROM playbacks WHERE id = $1::uuid`, got.ID, a0Name).Scan(&a0Hash); err != nil {
			t.Fatal(err)
		}
		var beforeJobs int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, a0Hash).Scan(&beforeJobs); err != nil {
			t.Fatal(err)
		}

		// Start fetching the incoming track a0 while its encoder is held.
		a0Done := make(chan answer, 1)
		go func() {
			a0Done <- fetch(t, deploy.base, (converted{Link: got.Link}).in(a0Dir+"0.mp4"), nil)
		}()

		// Four times, wait until an a0 job is queued or running, then fetch the
		// outgoing track and send a periodic report naming a1. If either path
		// cancels the incoming track, it restarts until failing with 404.
		for i := range 4 {
			waitFor(t, fmt.Sprintf("a0 job queued or running (round %d)", i+1), func() bool {
				var count int
				err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state IN ('queued', 'running')`, a0Hash).Scan(&count)
				return err == nil && count > 0
			})
			if s := fetch(t, deploy.base, (converted{Link: got.Link}).in(a1Dir+"0.mp4"), nil); s.status != http.StatusOK {
				t.Fatalf("outgoing a1/0.mp4 (round %d): %d %s", i+1, s.status, s.body)
			}
			if rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+got.ID+"/reports", deploy.credential, map[string]any{
				"positionMs":     0,
				"paused":         false,
				"audioTrackId":   t1,
				"hlsRenditionId": r1,
			}); rep.status != http.StatusNoContent {
				t.Fatalf("periodic report naming a1 (round %d): %d %s", i+1, rep.status, rep.body)
			}
		}

		// Release the incoming encoder; a0 must complete cleanly on its single job.
		if err := os.WriteFile(gateFile, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		a0Ans := <-a0Done
		if a0Ans.status != http.StatusOK {
			t.Fatalf("incoming a0/0.mp4 returned %d %s, want 200", a0Ans.status, a0Ans.body)
		}
		var afterJobs int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, a0Hash).Scan(&afterJobs); err != nil {
			t.Fatal(err)
		}
		if created := afterJobs - beforeJobs; created != 1 {
			t.Fatalf("incoming a0 created %d jobs, want 1 (must not be cancelled by outgoing asks or reports)", created)
		}
	})

	t.Run("queued old-track restart after seek and switch does not starve new track", func(t *testing.T) {
		longDir := t.TempDir()
		longPath := filepath.Join(longDir, "seekswitch.mkv")
		if out, err := exec.Command("ffmpeg",
			"-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=navy:size=320x180:rate=24:duration=600",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=600",
			"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=600",
			"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
			"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0",
			"-c:a:0", "ac3", "-ac:a:0", "6",
			"-c:a:1", "ac3", "-ac:a:1", "6",
			"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
			"-metadata:s:a:1", "language=fra", "-disposition:a:1", "0",
			longPath,
		).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg long seekswitch fixture: %v\n%s", err, out)
		}
		film, err := os.ReadFile(longPath)
		if err != nil {
			t.Fatal(err)
		}
		realFFmpeg, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Fatal(err)
		}
		gateDir := t.TempDir()
		fillGate := filepath.Join(gateDir, "fill-release")
		seekGate := filepath.Join(gateDir, "seek-release")
		seekStarted := filepath.Join(gateDir, "seek-started")
		binDir := t.TempDir()
		// Keep the 7 fill audio encodes running on the worker and hold only the
		// target film's seek audio encode (stream 0:1 with a non-zero -ss) so
		// all 8 audio slots are real ffmpeg processes when the switch arrives.
		shim := fmt.Sprintf(`#!/bin/sh
is_fill=0
is_audio=0
is_track0=0
has_nonzero_ss=0
prev=""
for arg in "$@"; do
  case "$arg" in
    *Fill\ Audio*) is_fill=1 ;;
  esac
  if [ "$arg" = "-vn" ]; then is_audio=1; fi
  if [ "$prev" = "-map" ] && [ "$arg" = "0:1" ]; then is_track0=1; fi
  if [ "$prev" = "-ss" ] && [ "$arg" != "0" ] && [ "$arg" != "0.000" ] && [ "$arg" != "0.000000" ]; then has_nonzero_ss=1; fi
  prev="$arg"
done
if [ "$is_fill" = "1" ] && [ "$is_audio" = "1" ]; then
  i=0
  while [ ! -f %q ] && [ $i -lt 600 ]; do
    sleep 0.05
    i=$((i+1))
  done
elif [ "$is_fill" = "0" ] && [ "$is_audio" = "1" ] && [ "$is_track0" = "1" ] && [ "$has_nonzero_ss" = "1" ]; then
  : > %q
  i=0
  while [ ! -f %q ] && [ $i -lt 600 ]; do
    sleep 0.05
    i=$((i+1))
  done
fi
exec %q "$@"
`, fillGate, seekStarted, seekGate, realFFmpeg)
		if err := os.WriteFile(filepath.Join(binDir, "ffmpeg"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		files := map[string][]byte{"Seek Switch Target (2024).mkv": film}
		for i := range 7 {
			files[fmt.Sprintf("Fill Audio %d (2024).mkv", i+1)] = film
		}
		deploy := started(t, files, func(r *rig) {
			for i, line := range r.lines {
				if strings.HasPrefix(line, "worker.cores =") {
					r.lines[i] = "worker.cores = 4"
				}
			}
		})
		t.Cleanup(func() {
			_ = os.WriteFile(seekGate, nil, 0o644)
			_ = os.WriteFile(fillGate, nil, 0o644)
		})

		conn := servertest.Connect(t, deploy.db.Name)
		defer conn.Close(context.Background())

		// Start 7 real audio encodes to occupy 7 of the worker's 8 audio slots.
		var fillWG sync.WaitGroup
		for i := range 7 {
			fillTitle := deploy.filmID(fmt.Sprintf("Fill Audio %d", i+1))
			var fg struct {
				ID    string `json:"id"`
				Link  string `json:"link"`
				Audio []struct {
					HLSRenditions []struct {
						HLSRenditionID string `json:"hlsRenditionId"`
					} `json:"hlsRenditions"`
				} `json:"audio"`
			}
			deploy.decode(deploy.play(deploy.credential, map[string]any{
				"titleId": fillTitle,
				"device":  separateDevice(true, h264TinyVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}}),
			}), http.StatusCreated, &fg)
			t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+fg.ID, deploy.credential, nil) })
			master := string(fetch(t, deploy.base, fg.Link, nil).body)
			_, aURIs := parseMediaURIs(master)
			aDir := strings.TrimSuffix(aURIs[fg.Audio[0].HLSRenditions[0].HLSRenditionID], "index.m3u8")
			fillWG.Add(1)
			go func(link, dir string) {
				defer fillWG.Done()
				_ = fetch(t, deploy.base, (converted{Link: link}).in(dir+"0.mp4"), nil)
			}(fg.Link, aDir)
		}
		waitFor(t, "7 fill audio jobs running", func() bool {
			var n int
			err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND kind = 'audio'`).Scan(&n)
			return err == nil && n == 7
		})

		// Start the target playback on t0 and seek to an unmade segment so a0's
		// seek encode occupies the 8th and final audio slot.
		titleID := deploy.filmID("Seek Switch Target")
		ver := deploy.onlyVersion(titleID)
		t0, t1 := ver.Tracks[0].ID, ver.Tracks[1].ID
		var got struct {
			ID    string `json:"id"`
			Link  string `json:"link"`
			Audio []struct {
				TrackID       string `json:"trackId"`
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
			} `json:"audio"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":      titleID,
			"audioTrackId": t0,
			"device":       separateDevice(true, h264TinyVideo(), []map[string]any{{"codec": "aac", "maxChannels": 2}}),
		}), http.StatusCreated, &got)
		t.Cleanup(func() { deploy.send(http.MethodDelete, "/api/v1/playbacks/"+got.ID, deploy.credential, nil) })
		master := string(fetch(t, deploy.base, got.Link, nil).body)
		_, audioURIs := parseMediaURIs(master)
		var a0Dir, a1Dir, r1 string
		for _, a := range got.Audio {
			if a.TrackID == t0 {
				a0Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
			} else if a.TrackID == t1 {
				a1Dir = strings.TrimSuffix(audioURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
				r1 = a.HLSRenditions[0].HLSRenditionID
			}
		}
		a0Name := strings.TrimSuffix(a0Dir, "/")
		a1Name := strings.TrimSuffix(a1Dir, "/")
		var a0Hash, a1Hash string
		if err := conn.QueryRow(context.Background(), `SELECT plan->'streams'->$2->>'hash', plan->'streams'->$3->>'hash' FROM playbacks WHERE id = $1::uuid`, got.ID, a0Name, a1Name).Scan(&a0Hash, &a1Hash); err != nil {
			t.Fatal(err)
		}

		oldDone := make(chan answer, 1)
		go func() {
			oldDone <- fetch(t, deploy.base, (converted{Link: got.Link}).in(a0Dir+"20.mp4"), nil)
		}()
		waitFor(t, "seek encoder process running and held", func() bool {
			_, err := os.Stat(seekStarted)
			return err == nil
		})
		var seekJobID int64
		waitFor(t, "8 running audio jobs including a0 seek job", func() bool {
			var n int
			err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND kind = 'audio'`).Scan(&n)
			if err != nil || n != 8 {
				return false
			}
			return conn.QueryRow(context.Background(), `SELECT id FROM transcode_jobs WHERE spec_hash = $1 AND state = 'running' ORDER BY id DESC LIMIT 1`, a0Hash).Scan(&seekJobID) == nil
		})

		// Report switch to a1; the waiting seek request will see cancellation
		// and place a queued restart while the worker finishes stopping it.
		if rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+got.ID+"/reports", deploy.credential, map[string]any{
			"positionMs":     0,
			"paused":         false,
			"hlsRenditionId": r1,
		}); rep.status != http.StatusNoContent {
			t.Fatalf("report switch to a1: %d %s", rep.status, rep.body)
		}
		waitFor(t, "old track restart queued after switch report", func() bool {
			var n int
			err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND id > $2 AND state = 'queued' AND NOT reserved`, a0Hash, seekJobID).Scan(&n)
			return err == nil && n > 0
		})

		// Request the reported new track while the old restart is queued.
		newAns := fetch(t, deploy.base, (converted{Link: got.Link}).in(a1Dir+"0.mp4"), nil)
		if newAns.status != http.StatusOK {
			t.Fatalf("new track a1/0.mp4 returned %d %s, want 200", newAns.status, newAns.body)
		}
		var newJobs int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, a1Hash).Scan(&newJobs); err != nil {
			t.Fatal(err)
		}
		if newJobs != 1 {
			t.Fatalf("new track a1 job count = %d, want 1", newJobs)
		}
		var expiredJobs int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_jobs WHERE error = 'no worker took the job'`).Scan(&expiredJobs); err != nil {
			t.Fatal(err)
		}
		if expiredJobs != 0 {
			t.Fatalf("%d jobs ended with 'no worker took the job', want 0", expiredJobs)
		}

		_ = os.WriteFile(seekGate, nil, 0o644)
		_ = os.WriteFile(fillGate, nil, 0o644)
		<-oldDone
		fillWG.Wait()
	})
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
				TrackID       string `json:"trackId"`
				HLSRenditions []struct {
					HLSRenditionID string `json:"hlsRenditionId"`
				} `json:"hlsRenditions"`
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
			TrackID       string `json:"trackId"`
			HLSRenditions []struct {
				HLSRenditionID string `json:"hlsRenditionId"`
			} `json:"hlsRenditions"`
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
						aDir := strings.TrimSuffix(aURIs[a.HLSRenditions[0].HLSRenditionID], "index.m3u8")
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
