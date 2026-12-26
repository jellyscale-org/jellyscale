//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv"
	"jellyscale/internal/transcode"
)

func dualAudioHDRFixture(t *testing.T, seconds int, tagged bool) []byte {
	t.Helper()
	dir := t.TempDir()
	base := filepath.Join(dir, "base.mp4")
	if err := testenv.MakeHDRFilm(base, testenv.HDRFilm{Base: "pq", Seconds: seconds}); err != nil {
		t.Fatalf("MakeHDRFilm: %v", err)
	}
	out := filepath.Join(dir, "dual.mkv")
	args := []string{
		"-nostdin", "-v", "error", "-y",
		"-i", base,
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=" + intStr(seconds),
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=" + intStr(seconds),
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
		"-c:v", "copy",
		"-c:a:0", "eac3", "-ac:a:0", "6",
		"-c:a:1", "eac3", "-ac:a:1", "6",
		"-disposition:a:0", "default",
		"-disposition:a:1", "0",
	}
	if tagged {
		args = append(args,
			"-metadata:s:a:0", "language=eng",
			"-metadata:s:a:1", "language=fra",
		)
	}
	args = append(args, out)
	if combined, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg dualAudioHDRFixture failed: %v\n%s", err, combined)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func intStr(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func separateStreamMoveDevice() map[string]any {
	video := []map[string]any{
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	}
	audio := []map[string]any{
		{"codec": "eac3", "maxChannels": 6},
		{"codec": "aac", "maxChannels": 2},
	}
	return map[string]any{
		"delivery": []string{"hls"},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": false, "subtitles": []string{}},
		"video":    video,
		"audio":    audio,
		"hls": map[string]any{
			"video":         video,
			"audio":         audio,
			"separateAudio": true,
			"streamMove":    true,
		},
	}
}

func seedPreparedForAudioIndex(t *testing.T, pool *pgxpool.Pool, deploy *rig, titleID, versionID string, plan playbacks.Plan, audioIndex int) spec.Spec {
	t.Helper()
	copies, _, err := collection.Copies(context.Background(), pool, titleID)
	if err != nil {
		t.Fatal(err)
	}
	var found *collection.Copy
	for i := range copies {
		if copies[i].VersionID == versionID && !copies[i].Held {
			found = &copies[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no present copy found for version %s", versionID)
	}
	vStream := plan.Streams["v"]
	prepSpec, ok := transcode.PreparedSpecForAudio(versionID, *found, vStream.LengthMs*10_000, !vStream.Estimated, audioIndex)
	if !ok {
		t.Fatalf("PreparedSpecForAudio returned !ok for version %s audioIndex %d", versionID, audioIndex)
	}
	seedWholePrepared(t, deploy, prepSpec.Hash(), prepSpec, max(2, int((vStream.LengthMs+3999)/4000)))
	return prepSpec
}

func readStreamPlaylistSegments(t *testing.T, deploy *rig, playing converted, stream string) []string {
	t.Helper()
	resp := fetch(t, deploy.base, streamURL(playing, stream, "index.m3u8"), nil)
	if resp.status != http.StatusOK {
		t.Fatalf("%s/index.m3u8: %d %s", stream, resp.status, resp.body)
	}
	var segs []string
	for _, line := range strings.Split(string(resp.body), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			segs = append(segs, line)
		}
	}
	if len(segs) == 0 {
		t.Fatalf("%s/index.m3u8 listed no segments:\n%s", stream, resp.body)
	}
	return segs
}

func TestSeparateAudioStreamMoveUntaggedAndTagged(t *testing.T) {
	untaggedFilm := dualAudioHDRFixture(t, 24, false)
	taggedFilm := dualAudioHDRFixture(t, 24, true)

	cases := []struct {
		name           string
		fileName       string
		filmTitle      string
		fixture        []byte
		switchToSecond bool
		seedDefault    bool
		seedActive     bool
		expectBlocked  bool
	}{
		{
			name:        "untagged default audio",
			fileName:    "Untagged Default (2024).mkv",
			filmTitle:   "Untagged Default",
			fixture:     untaggedFilm,
			seedDefault: true,
		},
		{
			name:           "untagged switched audio does not fall back to default prepared",
			fileName:       "Untagged Switch (2024).mkv",
			filmTitle:      "Untagged Switch",
			fixture:        untaggedFilm,
			switchToSecond: true,
			seedDefault:    true,
			expectBlocked:  true,
		},
		{
			name:           "untagged switched audio uses track 1 prepared rendition",
			fileName:       "Untagged Switch Prep (2024).mkv",
			filmTitle:      "Untagged Switch Prep",
			fixture:        untaggedFilm,
			switchToSecond: true,
			seedActive:     true,
		},
		{
			name:        "tagged default audio",
			fileName:    "Tagged Default (2024).mkv",
			filmTitle:   "Tagged Default",
			fixture:     taggedFilm,
			seedDefault: true,
		},
		{
			name:           "tagged switched audio does not fall back to eng prepared",
			fileName:       "Tagged Switch (2024).mkv",
			filmTitle:      "Tagged Switch",
			fixture:        taggedFilm,
			switchToSecond: true,
			seedDefault:    true,
			expectBlocked:  true,
		},
		{
			name:           "tagged switched audio uses fra prepared rendition",
			fileName:       "Tagged Switch Prep (2024).mkv",
			filmTitle:      "Tagged Switch Prep",
			fixture:        taggedFilm,
			switchToSecond: true,
			seedActive:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deploy := started(t, map[string][]byte{
				tc.fileName: tc.fixture,
			}, withOptions(rigOptions{
				workerCores:  16,
				maxProcs:     16,
				segmentHold:  time.Second,
				queueTimeout: 200 * time.Millisecond,
				recovery:     2 * time.Minute,
			}))
			pool := openRigPool(t, deploy)
			deploy.sql("UPDATE readings SET keyframes = NULL")

			titleID := deploy.filmID(tc.filmTitle)
			versionID := deploy.onlyVersion(titleID).ID
			device := separateStreamMoveDevice()

			startResp := deploy.send(http.MethodPost, "/api/v1/playbacks", deploy.credential, map[string]any{
				"titleId": titleID,
				"device":  device,
			})
			if startResp.status != http.StatusCreated {
				t.Fatalf("startPlayback: %d %s", startResp.status, startResp.body)
			}
			var startedBody struct {
				ID                   string `json:"id"`
				Link                 string `json:"link"`
				SelectedAudioTrackID string `json:"selectedAudioTrackId"`
				Audio                []struct {
					TrackID       string `json:"trackId"`
					Delivery      string `json:"delivery"`
					HLSRenditions []struct {
						HLSRenditionID string `json:"hlsRenditionId"`
						GroupID        string `json:"groupId"`
					} `json:"hlsRenditions"`
				} `json:"audio"`
			}
			if err := json.Unmarshal([]byte(startResp.body), &startedBody); err != nil {
				t.Fatal(err)
			}
			if len(startedBody.Audio) < 2 {
				t.Fatalf("expected 2 audio tracks, got %+v", startedBody.Audio)
			}
			for i, a := range startedBody.Audio {
				if a.Delivery != "separate-stream" || len(a.HLSRenditions) == 0 {
					t.Fatalf("audio[%d] not separate-stream: %+v", i, a)
				}
			}

			playing := converted{ID: startedBody.ID, Link: startedBody.Link}
			masterBefore := fetch(t, deploy.base, playing.Link, nil)
			if masterBefore.status != http.StatusOK {
				t.Fatalf("initial main.m3u8: %d %s", masterBefore.status, masterBefore.body)
			}
			if !strings.Contains(string(masterBefore.body), "#EXT-X-MEDIA:TYPE=AUDIO") || !strings.Contains(string(masterBefore.body), "v/index.m3u8") {
				t.Fatalf("expected separate-audio main.m3u8 before move, got:\n%s", masterBefore.body)
			}

			vSegs := readStreamPlaylistSegments(t, deploy, playing, "v")
			if got := fetch(t, deploy.base, streamURL(playing, "v", vSegs[0]), nil); got.status != http.StatusOK {
				t.Fatalf("initial v/%s: %d %s", vSegs[0], got.status, got.body)
			}

			planBefore := readStoredPlan(t, pool, playing.ID)
			if !planBefore.SeparateAudio {
				t.Fatalf("expected SeparateAudio=true before move, got plan=%+v", planBefore)
			}
			oldVideoHash := planBefore.Streams["v"].Hash

			wantTrackID := startedBody.Audio[0].TrackID
			staleRendID := startedBody.Audio[0].HLSRenditions[0].HLSRenditionID
			if tc.switchToSecond {
				wantTrackID = startedBody.Audio[1].TrackID
				staleRendID = startedBody.Audio[1].HLSRenditions[0].HLSRenditionID
				rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+playing.ID+"/reports", deploy.credential, map[string]any{
					"positionMs":     4_000,
					"paused":         false,
					"hlsRenditionId": staleRendID,
				})
				if rep.status != http.StatusNoContent {
					t.Fatalf("audio switch report: %d %s", rep.status, rep.body)
				}
			}

			var defaultAudioIdx, activeAudioIdx int
			for _, g := range planBefore.AudioGroups {
				for _, m := range g.Members {
					if m.TrackID == startedBody.Audio[0].TrackID {
						defaultAudioIdx = planBefore.Streams[m.Stream].Spec.AudioIndex
					}
					if m.TrackID == wantTrackID {
						activeAudioIdx = planBefore.Streams[m.Stream].Spec.AudioIndex
					}
				}
			}
			var seededSpec *spec.Spec
			if tc.seedDefault {
				s := seedPreparedForAudioIndex(t, pool, deploy, titleID, versionID, planBefore, defaultAudioIdx)
				seededSpec = &s
			}
			if tc.seedActive {
				s := seedPreparedForAudioIndex(t, pool, deploy, titleID, versionID, planBefore, activeAudioIdx)
				seededSpec = &s
			}

			// Saturate the worker so unmade video segments hit ErrBusy and trigger a stream move.
			var workerID string
			if err := pool.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE roles = 'worker' LIMIT 1`).Scan(&workerID); err != nil {
				t.Fatal(err)
			}
			deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, state, worker, start_segment, next_segment, output_version, cost, memory, scratch, lease_expires_at, kind)
				VALUES ('blocker-spec', '{}'::jsonb, 'blocker', 'running', $1, 0, 0, $2, 100, 0, 0, now() + interval '10 minutes', 'muxed')`,
				workerID, spec.OutputVersion)

			lastSeg := vSegs[len(vSegs)-1]
			wantRefused(t, "incident 1 waits", fetch(t, deploy.base, streamURL(playing, "v", lastSeg), nil), http.StatusServiceUnavailable, "unavailable", "retry")
			deploy.sql(`UPDATE playbacks SET incident_at = clock_timestamp() - interval '25 seconds' WHERE id = $1::uuid`, playing.ID)
			if tc.expectBlocked {
				wantRefused(t, "incident 2 does not switch audio track", fetch(t, deploy.base, streamURL(playing, "v", lastSeg), nil), http.StatusServiceUnavailable, "unavailable", "retry")
				planAfter := readStoredPlan(t, pool, playing.ID)
				if !planAfter.SeparateAudio || planAfter.ActiveStream != "" {
					t.Fatalf("expected separate-audio plan to remain intact instead of switching audio track, got separate=%v active=%q", planAfter.SeparateAudio, planAfter.ActiveStream)
				}
				delivResp := deploy.send(http.MethodGet, "/api/v1/playbacks/"+playing.ID+"/delivery", deploy.credential, nil)
				if delivResp.status != http.StatusOK {
					t.Fatalf("GET delivery: %d %s", delivResp.status, delivResp.body)
				}
				var deliv playbacks.PlaybackDelivery
				if err := json.Unmarshal([]byte(delivResp.body), &deliv); err != nil {
					t.Fatal(err)
				}
				if deliv.SelectedAudioTrackID == nil || *deliv.SelectedAudioTrackID != wantTrackID {
					t.Fatalf("delivery selectedAudioTrackId = %v, want %q", deliv.SelectedAudioTrackID, wantTrackID)
				}
				return
			}
			wantRefused(t, "incident 2 moves stream", fetch(t, deploy.base, streamURL(playing, "v", lastSeg), nil), http.StatusConflict, "stream-moved", "reload-playlist")

			// Inspect stored plan and DB columns immediately after the move.
			planAfter := readStoredPlan(t, pool, playing.ID)
			if planAfter.SeparateAudio {
				t.Fatalf("after move SeparateAudio stayed true while activeStream=%q", planAfter.ActiveStream)
			}
			if len(planAfter.AudioGroups) != 0 {
				t.Fatalf("after move AudioGroups = %+v, want empty", planAfter.AudioGroups)
			}
			if planAfter.ActiveStream != "p1" {
				t.Fatalf("after move ActiveStream = %q, want p1", planAfter.ActiveStream)
			}
			movedStream, ok := planAfter.Streams["p1"]
			if !ok {
				t.Fatalf("after move missing stream p1 in %+v", planAfter.Streams)
			}
			if movedStream.Spec.AudioIndex != activeAudioIdx {
				t.Fatalf("after move p1 AudioIndex = %d, want active audio index %d (default %d)", movedStream.Spec.AudioIndex, activeAudioIdx, defaultAudioIdx)
			}
			var deliveredTrack, deliveredRend *string
			var failedConfigs []string
			if err := pool.QueryRow(context.Background(),
				`SELECT delivered_audio_track_id, delivered_hls_rendition_id, failed_configs FROM playbacks WHERE id = $1::uuid`,
				playing.ID).Scan(&deliveredTrack, &deliveredRend, &failedConfigs); err != nil {
				t.Fatal(err)
			}
			if deliveredTrack != nil || deliveredRend != nil {
				t.Fatalf("after move stale delivered columns remain: track=%v rend=%v", deliveredTrack, deliveredRend)
			}
			foundBlocked := false
			for _, cfg := range failedConfigs {
				if cfg == "hls:"+oldVideoHash {
					foundBlocked = true
				}
			}
			if !foundBlocked {
				t.Fatalf("failed_configs = %v, want hls:%s", failedConfigs, oldVideoHash)
			}

			// Reloading main.m3u8 must point to p1/index.m3u8 and NOT list separate v/a streams.
			masterAfter := fetch(t, deploy.base, playing.Link, nil)
			if masterAfter.status != http.StatusOK {
				t.Fatalf("reloaded main.m3u8: %d %s", masterAfter.status, masterAfter.body)
			}
			masterText := string(masterAfter.body)
			if !strings.Contains(masterText, "p1/index.m3u8") || strings.Contains(masterText, "v/index.m3u8") || strings.Contains(masterText, "#EXT-X-MEDIA:") {
				t.Fatalf("reloaded main.m3u8 is inconsistent:\n%s", masterText)
			}

			// Retired separate streams all answer 409 stream-moved / reload-playlist.
			for _, retired := range []string{"v", "a0", "a1"} {
				if _, exists := planAfter.Streams[retired]; !exists {
					continue
				}
				wantRefused(t, "retired "+retired+" playlist", fetch(t, deploy.base, streamURL(playing, retired, "index.m3u8"), nil), http.StatusConflict, "stream-moved", "reload-playlist")
				wantRefused(t, "retired "+retired+" init", fetch(t, deploy.base, streamURL(playing, retired, "init.mp4"), nil), http.StatusConflict, "stream-moved", "reload-playlist")
			}

			// Unblock worker (and clear prepared readiness if seeded so live encoding serves p1 segments).
			deploy.sql(`DELETE FROM transcode_jobs WHERE spec_hash = 'blocker-spec'`)
			if seededSpec != nil {
				deploy.sql(`UPDATE prepared_renditions SET ready_at = NULL, evicted_at = NULL WHERE spec_hash = $1`, seededSpec.Hash())
			}

			p1Segs := readStreamPlaylistSegments(t, deploy, playing, "p1")
			if got := fetch(t, deploy.base, streamURL(playing, "p1", "init.mp4"), nil); got.status != http.StatusOK {
				// Retry transient 503 while worker starts the new p1 job.
				deadline := time.Now().Add(hangBound)
				for got.status == http.StatusServiceUnavailable && time.Now().Before(deadline) {
					got = fetch(t, deploy.base, streamURL(playing, "p1", "init.mp4"), nil)
				}
				if got.status != http.StatusOK {
					t.Fatalf("p1/init.mp4: %d %s", got.status, got.body)
				}
			}
			deadline := time.Now().Add(hangBound)
			var segResp answer
			for {
				segResp = fetch(t, deploy.base, streamURL(playing, "p1", p1Segs[0]), nil)
				if segResp.status != http.StatusServiceUnavailable || time.Now().After(deadline) {
					break
				}
			}
			if segResp.status != http.StatusOK {
				t.Fatalf("p1/%s: %d %s", p1Segs[0], segResp.status, segResp.body)
			}

			// A report carrying the stale pre-move hlsRenditionId must be ignored without corrupting delivery.
			repAfter := deploy.send(http.MethodPost, "/api/v1/playbacks/"+playing.ID+"/reports", deploy.credential, map[string]any{
				"positionMs":     4_000,
				"paused":         false,
				"hlsRenditionId": staleRendID,
			})
			if repAfter.status != http.StatusNoContent || repAfter.header.Get("Jellyscale-Delivery-Revision") == "" {
				t.Fatalf("report after move: %d rev=%q", repAfter.status, repAfter.header.Get("Jellyscale-Delivery-Revision"))
			}

			delivResp := deploy.send(http.MethodGet, "/api/v1/playbacks/"+playing.ID+"/delivery", deploy.credential, nil)
			if delivResp.status != http.StatusOK {
				t.Fatalf("GET delivery: %d %s", delivResp.status, delivResp.body)
			}
			var deliv playbacks.PlaybackDelivery
			if err := json.Unmarshal([]byte(delivResp.body), &deliv); err != nil {
				t.Fatal(err)
			}
			if deliv.Revision < 1 {
				t.Fatalf("delivery revision = %d, want >= 1", deliv.Revision)
			}
			if deliv.VersionID != versionID {
				t.Fatalf("delivery versionId = %q, want %q", deliv.VersionID, versionID)
			}
			if deliv.SelectedAudioTrackID == nil || *deliv.SelectedAudioTrackID != wantTrackID {
				t.Fatalf("delivery selectedAudioTrackId = %v, want %q", deliv.SelectedAudioTrackID, wantTrackID)
			}
		})
	}
}
