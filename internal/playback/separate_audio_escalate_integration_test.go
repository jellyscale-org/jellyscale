//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"errors"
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
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}},
		"video":    video,
		"audio":    audio,
		"hls": map[string]any{
			"video": video,
			"audio": audio,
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

func fetchSegmentUntilOK(t *testing.T, deploy *rig, playing converted, stream, seg string) answer {
	t.Helper()
	deadline := time.Now().Add(hangBound)
	for {
		resp := fetch(t, deploy.base, streamURL(playing, stream, seg), nil)
		if resp.status == http.StatusOK {
			return resp
		}
		if resp.status != http.StatusServiceUnavailable || time.Now().After(deadline) {
			t.Fatalf("%s/%s: %d %s", stream, seg, resp.status, resp.body)
		}
	}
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
			fetchSegmentUntilOK(t, deploy, playing, "v", vSegs[0])
			// Keep slow setup encodes on small runners from pre-charging the
			// deliberate starvation incident sequence below.
			deploy.sql(`UPDATE playbacks SET incident_used_ms = NULL, incident_at = NULL, incident_count = 0,
				healthy_since = NULL, healthy_from_ms = NULL WHERE id = $1::uuid`, playing.ID)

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

			// Retired separate streams must have no active viewer rows or live jobs left.
			for _, name := range []string{"v", "a0", "a1"} {
				st, exists := planAfter.Streams[name]
				if !exists {
					continue
				}
				if active := deploy.count(`SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2 AND NOT stopped`,
					strings.ToLower(playing.ID), st.Hash); active != 0 {
					t.Fatalf("retired stream %s still has %d active viewer rows", name, active)
				}
				if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state IN ('queued', 'running') AND NOT prepare`,
					st.Hash); jobs != 0 {
					t.Fatalf("retired stream %s still has %d live jobs", name, jobs)
				}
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
			fetchSegmentUntilOK(t, deploy, playing, "p1", "init.mp4")
			fetchSegmentUntilOK(t, deploy, playing, "p1", p1Segs[0])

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

func startSeparatePlayback(t *testing.T, deploy *rig, titleID string, extra map[string]any) (converted, []struct {
	TrackID       string `json:"trackId"`
	Delivery      string `json:"delivery"`
	HLSRenditions []struct {
		HLSRenditionID string `json:"hlsRenditionId"`
		GroupID        string `json:"groupId"`
	} `json:"hlsRenditions"`
}) {
	t.Helper()
	body := map[string]any{
		"titleId": titleID,
		"device":  separateStreamMoveDevice(),
	}
	for k, v := range extra {
		body[k] = v
	}
	startResp := deploy.send(http.MethodPost, "/api/v1/playbacks", deploy.credential, body)
	if startResp.status != http.StatusCreated {
		t.Fatalf("startPlayback: %d %s", startResp.status, startResp.body)
	}
	var startedBody struct {
		ID    string `json:"id"`
		Link  string `json:"link"`
		Audio []struct {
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
	return converted{ID: startedBody.ID, Link: startedBody.Link}, startedBody.Audio
}

func audioIndexForTrack(plan playbacks.Plan, trackID string) int {
	for _, g := range plan.AudioGroups {
		for _, m := range g.Members {
			if m.TrackID == trackID {
				return plan.Streams[m.Stream].Spec.AudioIndex
			}
		}
	}
	return -1
}

// A listener who switched audio during separate-audio playback keeps that exact
// track on a second stream move (p1 -> p2) for both untagged and tagged tracks.
func TestSeparateAudioSecondMoveKeepsSwitchedTrack(t *testing.T) {
	untaggedFilm := dualAudioHDRFixture(t, 24, false)
	taggedFilm := dualAudioHDRFixture(t, 24, true)

	cases := []struct {
		name      string
		fileName  string
		filmTitle string
		fixture   []byte
	}{
		{name: "untagged", fileName: "Second Untagged (2024).mkv", filmTitle: "Second Untagged", fixture: untaggedFilm},
		{name: "tagged", fileName: "Second Tagged (2024).mkv", filmTitle: "Second Tagged", fixture: taggedFilm},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deploy := started(t, map[string][]byte{tc.fileName: tc.fixture}, withOptions(rigOptions{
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
			playing, audio := startSeparatePlayback(t, deploy, titleID, nil)
			vSegs := readStreamPlaylistSegments(t, deploy, playing, "v")
			fetchSegmentUntilOK(t, deploy, playing, "v", vSegs[0])
			deploy.sql(`UPDATE playbacks SET incident_used_ms = NULL, incident_at = NULL, incident_count = 0,
				healthy_since = NULL, healthy_from_ms = NULL WHERE id = $1::uuid`, playing.ID)

			planBefore := readStoredPlan(t, pool, playing.ID)
			track1ID := audio[1].TrackID
			track1RendID := audio[1].HLSRenditions[0].HLSRenditionID
			track1AudioIdx := audioIndexForTrack(planBefore, track1ID)
			if rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+playing.ID+"/reports", deploy.credential, map[string]any{
				"positionMs": 4_000, "paused": false, "hlsRenditionId": track1RendID,
			}); rep.status != http.StatusNoContent {
				t.Fatalf("audio switch report: %d %s", rep.status, rep.body)
			}

			// Move 1: separate-audio v -> prepared SDR p1 on track 1.
			prepSpec := seedPreparedForAudioIndex(t, pool, deploy, titleID, versionID, planBefore, track1AudioIdx)
			var workerID string
			if err := pool.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE roles = 'worker' LIMIT 1`).Scan(&workerID); err != nil {
				t.Fatal(err)
			}
			deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, state, worker, start_segment, next_segment, output_version, cost, memory, scratch, lease_expires_at, kind)
				VALUES ('blocker-spec', '{}'::jsonb, 'blocker', 'running', $1, 0, 0, $2, 100, 0, 0, now() + interval '10 minutes', 'muxed')`,
				workerID, spec.OutputVersion)

			lastSeg := vSegs[len(vSegs)-1]
			wantRefused(t, "move 1 incident 1", fetch(t, deploy.base, streamURL(playing, "v", lastSeg), nil), http.StatusServiceUnavailable, "unavailable", "retry")
			deploy.sql(`UPDATE playbacks SET incident_at = clock_timestamp() - interval '25 seconds' WHERE id = $1::uuid`, playing.ID)
			wantRefused(t, "move 1 commits p1", fetch(t, deploy.base, streamURL(playing, "v", lastSeg), nil), http.StatusConflict, "stream-moved", "reload-playlist")

			plan1 := readStoredPlan(t, pool, playing.ID)
			if plan1.ActiveStream != "p1" || plan1.Streams["p1"].Spec.AudioIndex != track1AudioIdx {
				t.Fatalf("after move 1: active=%q audioIndex=%d, want p1 %d", plan1.ActiveStream, plan1.Streams["p1"].Spec.AudioIndex, track1AudioIdx)
			}

			// Unblock worker and switch p1 to a live encode so move 2 moves to live SDR p2.
			deploy.sql(`DELETE FROM transcode_jobs WHERE spec_hash = 'blocker-spec'`)
			deploy.sql(`UPDATE prepared_renditions SET ready_at = NULL, evicted_at = now() WHERE spec_hash = $1`, prepSpec.Hash())
			p1Segs := readStreamPlaylistSegments(t, deploy, playing, "p1")
			fetchSegmentUntilOK(t, deploy, playing, "p1", p1Segs[0])

			// Stop any in-flight p1 encode before forcing ErrOtherVersion so move 2
			// never races with p1's job completing or handing off its lock.
			deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE spec_hash = $1 AND state IN ('queued', 'running')`, plan1.Streams["p1"].Hash)
			// Force ErrOtherVersion on p1 while the worker stays live on spec.OutputVersion so p2 is admitted immediately.
			deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,p1,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
				playing.ID, spec.OutputVersion+50)
			deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
				ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, plan1.Streams["p1"].Hash)
			wantRefused(t, "move 2 commits p2", fetch(t, deploy.base, streamURL(playing, "p1", p1Segs[len(p1Segs)-1]), nil), http.StatusConflict, "stream-moved", "reload-playlist")

			plan2 := readStoredPlan(t, pool, playing.ID)
			if plan2.ActiveStream != "p2" {
				t.Fatalf("after move 2: activeStream = %q, want p2", plan2.ActiveStream)
			}
			if gotIdx := plan2.Streams["p2"].Spec.AudioIndex; gotIdx != track1AudioIdx {
				t.Fatalf("after move 2: p2 AudioIndex = %d, want track 1 index %d", gotIdx, track1AudioIdx)
			}
			p2Segs := readStreamPlaylistSegments(t, deploy, playing, "p2")
			fetchSegmentUntilOK(t, deploy, playing, "p2", p2Segs[0])

			delivResp := deploy.send(http.MethodGet, "/api/v1/playbacks/"+playing.ID+"/delivery", deploy.credential, nil)
			if delivResp.status != http.StatusOK {
				t.Fatalf("GET delivery: %d %s", delivResp.status, delivResp.body)
			}
			var deliv playbacks.PlaybackDelivery
			if err := json.Unmarshal([]byte(delivResp.body), &deliv); err != nil {
				t.Fatal(err)
			}
			if deliv.SelectedAudioTrackID == nil || *deliv.SelectedAudioTrackID != track1ID {
				t.Fatalf("after move 2 delivery selectedAudioTrackId = %v, want %q", deliv.SelectedAudioTrackID, track1ID)
			}
		})
	}
}

// An explicit audioTrackId at Play followed by an in-session switch supersedes
// the Play pick on a subsequent stream move (both untagged and tagged).
func TestSeparateAudioExplicitPickThenSwitchMovesOnSwitchedTrack(t *testing.T) {
	untaggedFilm := dualAudioHDRFixture(t, 24, false)
	taggedFilm := dualAudioHDRFixture(t, 24, true)

	cases := []struct {
		name      string
		fileName  string
		filmTitle string
		fixture   []byte
	}{
		{name: "untagged", fileName: "Explicit Untagged (2024).mkv", filmTitle: "Explicit Untagged", fixture: untaggedFilm},
		{name: "tagged", fileName: "Explicit Tagged (2024).mkv", filmTitle: "Explicit Tagged", fixture: taggedFilm},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deploy := started(t, map[string][]byte{tc.fileName: tc.fixture}, withOptions(rigOptions{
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
			// Probe track IDs first, then start the real playback with explicit track 0 picked.
			probe, probeAudio := startSeparatePlayback(t, deploy, titleID, nil)
			track0ID, track1ID := probeAudio[0].TrackID, probeAudio[1].TrackID
			track1RendID := probeAudio[1].HLSRenditions[0].HLSRenditionID
			deploy.sql(`UPDATE playbacks SET ended_at = now(), ended_because = 'ended' WHERE id = $1::uuid`, probe.ID)

			playing, _ := startSeparatePlayback(t, deploy, titleID, map[string]any{"audioTrackId": track0ID})
			vSegs := readStreamPlaylistSegments(t, deploy, playing, "v")
			fetchSegmentUntilOK(t, deploy, playing, "v", vSegs[0])
			deploy.sql(`UPDATE playbacks SET incident_used_ms = NULL, incident_at = NULL, incident_count = 0,
				healthy_since = NULL, healthy_from_ms = NULL WHERE id = $1::uuid`, playing.ID)

			planBefore := readStoredPlan(t, pool, playing.ID)
			track0AudioIdx := audioIndexForTrack(planBefore, track0ID)
			track1AudioIdx := audioIndexForTrack(planBefore, track1ID)
			if rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+playing.ID+"/reports", deploy.credential, map[string]any{
				"positionMs": 4_000, "paused": false, "hlsRenditionId": track1RendID,
			}); rep.status != http.StatusNoContent {
				t.Fatalf("audio switch report: %d %s", rep.status, rep.body)
			}

			seedPreparedForAudioIndex(t, pool, deploy, titleID, versionID, planBefore, track0AudioIdx)
			seedPreparedForAudioIndex(t, pool, deploy, titleID, versionID, planBefore, track1AudioIdx)

			// Cancel any in-flight video encode from setup so the last segment deterministically hits ErrBusy.
			deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running') AND NOT prepare`)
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
			wantRefused(t, "incident 2 moves to switched track", fetch(t, deploy.base, streamURL(playing, "v", lastSeg), nil), http.StatusConflict, "stream-moved", "reload-playlist")

			planAfter := readStoredPlan(t, pool, playing.ID)
			if planAfter.ActiveStream != "p1" || planAfter.Streams["p1"].Spec.AudioIndex != track1AudioIdx {
				t.Fatalf("after move: active=%q audioIndex=%d, want p1 %d", planAfter.ActiveStream, planAfter.Streams["p1"].Spec.AudioIndex, track1AudioIdx)
			}
			delivResp := deploy.send(http.MethodGet, "/api/v1/playbacks/"+playing.ID+"/delivery", deploy.credential, nil)
			if delivResp.status != http.StatusOK {
				t.Fatalf("GET delivery: %d %s", delivResp.status, delivResp.body)
			}
			var deliv playbacks.PlaybackDelivery
			if err := json.Unmarshal([]byte(delivResp.body), &deliv); err != nil {
				t.Fatal(err)
			}
			if deliv.SelectedAudioTrackID == nil || *deliv.SelectedAudioTrackID != track1ID {
				t.Fatalf("delivery selectedAudioTrackId = %v, want %q", deliv.SelectedAudioTrackID, track1ID)
			}
		})
	}
}

// A switch report committing while escalate() is parked judging a move causes a
// clean re-judge onto the newly selected track instead of ending the playback.
func TestSeparateAudioSwitchReportDuringMoveDoesNotEndPlayback(t *testing.T) {
	taggedFilm := dualAudioHDRFixture(t, 24, true)
	deploy := started(t, map[string][]byte{"Race Tagged (2024).mkv": taggedFilm}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	titleID := deploy.filmID("Race Tagged")
	versionID := deploy.onlyVersion(titleID).ID
	playing, audio := startSeparatePlayback(t, deploy, titleID, nil)
	vSegs := readStreamPlaylistSegments(t, deploy, playing, "v")
	fetchSegmentUntilOK(t, deploy, playing, "v", vSegs[0])

	planBefore := readStoredPlan(t, pool, playing.ID)
	track0ID, track1ID := audio[0].TrackID, audio[1].TrackID
	track1RendID := audio[1].HLSRenditions[0].HLSRenditionID
	track0AudioIdx := audioIndexForTrack(planBefore, track0ID)
	track1AudioIdx := audioIndexForTrack(planBefore, track1ID)

	prep0 := seedPreparedForAudioIndex(t, pool, deploy, titleID, versionID, planBefore, track0AudioIdx)
	seedPreparedForAudioIndex(t, pool, deploy, titleID, versionID, planBefore, track1AudioIdx)

	// Spend the recovery budget so failing to re-judge would end the playback 410 conversion-stopped.
	deploy.sql(`UPDATE playbacks SET incident_used_ms = 120000, incident_at = clock_timestamp() - interval '25 seconds', incident_count = 1 WHERE id = $1::uuid`, playing.ID)
	deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running') AND NOT prepare`)
	var workerID string
	if err := pool.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE roles = 'worker' LIMIT 1`).Scan(&workerID); err != nil {
		t.Fatal(err)
	}
	deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, state, worker, start_segment, next_segment, output_version, cost, memory, scratch, lease_expires_at, kind)
		VALUES ('blocker-spec', '{}'::jsonb, 'blocker', 'running', $1, 0, 0, $2, 100, 0, 0, now() + interval '10 minutes', 'muxed')`,
		workerID, spec.OutputVersion)

	ctx := context.Background()
	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockTx.Rollback(ctx)
	if _, err := lockTx.Exec(ctx, `SELECT 1 FROM prepared_renditions WHERE spec_hash = $1 FOR UPDATE`, prep0.Hash()); err != nil {
		t.Fatal(err)
	}
	var lockPID int
	if err := lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&lockPID); err != nil {
		t.Fatal(err)
	}

	lastSeg := vSegs[len(vSegs)-1]
	done := make(chan answer, 1)
	go func() {
		done <- fetch(t, deploy.base, streamURL(playing, "v", lastSeg), nil)
	}()

	// Wait until escalate() is parked waiting on our prepared_renditions row lock.
	deadline := time.Now().Add(hangBound)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND $1 = ANY(pg_blocking_pids(pid))`, lockPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for escalate() to block on prepared_renditions lock")
		}
	}

	// Switch to track 1 while escalate() is parked judging track 0.
	if rep := deploy.send(http.MethodPost, "/api/v1/playbacks/"+playing.ID+"/reports", deploy.credential, map[string]any{
		"positionMs": 4_000, "paused": false, "hlsRenditionId": track1RendID,
	}); rep.status != http.StatusNoContent {
		t.Fatalf("concurrent audio switch report: %d %s", rep.status, rep.body)
	}

	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	resp := <-done
	wantRefused(t, "re-judged move succeeds after concurrent switch", resp, http.StatusConflict, "stream-moved", "reload-playlist")

	planAfter := readStoredPlan(t, pool, playing.ID)
	if planAfter.ActiveStream != "p1" || planAfter.Streams["p1"].Spec.AudioIndex != track1AudioIdx {
		t.Fatalf("after concurrent switch move: active=%q audioIndex=%d, want p1 %d", planAfter.ActiveStream, planAfter.Streams["p1"].Spec.AudioIndex, track1AudioIdx)
	}
	delivResp := deploy.send(http.MethodGet, "/api/v1/playbacks/"+playing.ID+"/delivery", deploy.credential, nil)
	if delivResp.status != http.StatusOK {
		t.Fatalf("GET delivery: %d %s", delivResp.status, delivResp.body)
	}
	var deliv playbacks.PlaybackDelivery
	if err := json.Unmarshal([]byte(delivResp.body), &deliv); err != nil {
		t.Fatal(err)
	}
	if deliv.SelectedAudioTrackID == nil || *deliv.SelectedAudioTrackID != track1ID {
		t.Fatalf("delivery selectedAudioTrackId = %v, want %q", deliv.SelectedAudioTrackID, track1ID)
	}
}

// Retiring a separate-audio playback tombstones never-watched alternate audio
// streams so an in-flight WatchFirst/segment ask gets 409 stream-moved and
// leaves no live viewer row or running audio job.
func TestSeparateAudioRetiredAlternateAskReturns409AndLeavesNoJob(t *testing.T) {
	taggedFilm := dualAudioHDRFixture(t, 24, true)
	deploy := started(t, map[string][]byte{"Retire Alt (2024).mkv": taggedFilm}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	titleID := deploy.filmID("Retire Alt")
	versionID := deploy.onlyVersion(titleID).ID
	playing, audio := startSeparatePlayback(t, deploy, titleID, nil)
	vSegs := readStreamPlaylistSegments(t, deploy, playing, "v")
	fetchSegmentUntilOK(t, deploy, playing, "v", vSegs[0])
	deploy.sql(`UPDATE playbacks SET incident_used_ms = NULL, incident_at = NULL, incident_count = 0,
		healthy_since = NULL, healthy_from_ms = NULL WHERE id = $1::uuid`, playing.ID)

	planBefore := readStoredPlan(t, pool, playing.ID)
	track0AudioIdx := audioIndexForTrack(planBefore, audio[0].TrackID)
	var altStreamName string
	for _, g := range planBefore.AudioGroups {
		for _, m := range g.Members {
			if m.TrackID == audio[1].TrackID {
				altStreamName = m.Stream
				break
			}
		}
		if altStreamName != "" {
			break
		}
	}
	if altStreamName == "" {
		t.Fatal("missing alternate audio stream in plan")
	}
	altStream := planBefore.Streams[altStreamName]
	// Confirm the alternate stream was never watched before the move.
	if n := deploy.count(`SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2`,
		strings.ToLower(playing.ID), altStream.Hash); n != 0 {
		t.Fatalf("expected alternate %s unwatched before move, got %d viewer rows", altStreamName, n)
	}

	seedPreparedForAudioIndex(t, pool, deploy, titleID, versionID, planBefore, track0AudioIdx)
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
	wantRefused(t, "incident 2 moves stream", fetch(t, deploy.base, streamURL(playing, "v", lastSeg), nil), http.StatusConflict, "stream-moved", "reload-playlist")

	// Retired never-watched alternate stream must have a stopped tombstone blocking late WatchFirst.
	if stopped := deploy.count(`SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2 AND stopped`,
		strings.ToLower(playing.ID), altStream.Hash); stopped != 1 {
		t.Fatalf("expected 1 stopped tombstone row for retired %s, got %d", altStreamName, stopped)
	}
	var profileID string
	if err := pool.QueryRow(context.Background(), `SELECT profile_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	jobs := &transcode.Jobs{Pool: pool}
	_, _, wErr := jobs.WatchFirst(context.Background(), transcode.Viewer{
		PlaySessionID: strings.ToLower(playing.ID),
		UserID:        profileID,
		DeviceID:      strings.ToLower(playing.ID),
		Item:          strings.ReplaceAll(strings.ToLower(altStream.ReadingID), "-", ""),
	}, altStream.Hash, 0)
	if !errors.Is(wErr, transcode.ErrStopped) {
		t.Fatalf("late WatchFirst on retired %s = %v, want ErrStopped", altStreamName, wErr)
	}
	wantRefused(t, "late HTTP ask on retired "+altStreamName, fetch(t, deploy.base, streamURL(playing, altStreamName, "0.mp4"), nil), http.StatusConflict, "stream-moved", "reload-playlist")
	if live := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state IN ('queued', 'running') AND NOT prepare`, altStream.Hash); live != 0 {
		t.Fatalf("retired %s left %d live jobs, want 0", altStreamName, live)
	}
}

func singleUntaggedHDRFixture(t *testing.T, seconds int, width, height int, codec string) []byte {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "single.mkv")
	args := []string{
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=" + intStr(width) + "x" + intStr(height) + ":rate=24:duration=" + intStr(seconds),
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=" + intStr(seconds),
		"-map", "0:v:0", "-map", "1:a:0",
	}
	if codec == "hevc" {
		args = append(args, "-pix_fmt", "yuv420p10le", "-c:v", "libx265", "-preset", "veryfast", "-x265-params", "keyint=48:log-level=error:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc")
	} else {
		args = append(args, "-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
	}
	args = append(args, "-c:a", "aac", "-ac", "2", "-disposition:a:0", "default", out)
	if combined, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg singleUntaggedHDRFixture failed: %v\n%s", err, combined)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A playback of a single-audio untagged version first moves to one combined
// stream of that version, and from there across versions to another
// equal-length single-audio untagged version.
func TestStreamMoveSingleUntaggedAudioMovesAcrossVersionsOnWorkerLoss(t *testing.T) {
	v1Fixture := singleUntaggedHDRFixture(t, 20, 640, 360, "h264")
	v2Fixture := singleUntaggedHDRFixture(t, 20, 640, 360, "h264")
	// Add a distinct stream/container detail so the scanner keeps both as separate versions.
	deploy := started(t, map[string][]byte{
		"Untagged Cross (2024)/Untagged Cross (2024) - Copy A.mkv": v1Fixture,
		"Untagged Cross (2024)/Untagged Cross (2024) - Copy B.mkv": v2Fixture,
	}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  5 * time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	titleID := deploy.filmID("Untagged Cross")
	versions, err := collection.Versions(context.Background(), pool, titleID)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 2 {
		t.Fatalf("expected 2 versions, got %d", len(versions))
	}
	// Accept only H.264 up to 512x288 so both 640x360 H.264 versions re-encode live at the same size.
	device := hlsStreamMoveDevice(
		capVideo("h264", []string{"high"}, 52, 512, 288, "sdr"),
	)
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
	pSegs := readStreamPlaylistSegments(t, deploy, playing, "v")
	fetchSegmentUntilOK(t, deploy, playing, "v", pSegs[0])

	var startVersionID string
	if err := pool.QueryRow(context.Background(), `SELECT version_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&startVersionID); err != nil {
		t.Fatal(err)
	}
	var otherVersionID string
	for _, v := range versions {
		if v.ID != startVersionID {
			otherVersionID = v.ID
		}
	}
	planBefore := readStoredPlan(t, pool, playing.ID)

	// Cancel any in-flight encode before forcing ErrOtherVersion so the last segment
	// deterministically hits ErrOtherVersion without racing setup completion.
	deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running') AND NOT prepare`)
	// Force ErrOtherVersion on the playing version's stream while keeping startVersionID
	// in media_sources so activeStreamLanguages sees its single untagged audio track.
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
		ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, planBefore.Streams["v"].Hash)

	resp := fetch(t, deploy.base, streamURL(playing, "v", pSegs[len(pSegs)-1]), nil)
	if resp.status != http.StatusConflict {
		t.Logf("diagnostic: incident_count=%d jobs=%s viewers=%s",
			deploy.count(`SELECT incident_count FROM playbacks WHERE id = $1::uuid`, playing.ID),
			deploy.text(`SELECT COALESCE(string_agg(id::text || ':' || state || ':' || output_version::text || ':' || COALESCE(error, ''), ','), '') FROM transcode_jobs`),
			deploy.text(`SELECT COALESCE(string_agg(spec_hash || ':' || segment::text || ':' || stopped::text, ','), '') FROM transcode_viewers WHERE play_session_id = $1`, strings.ToLower(playing.ID)))
	}
	wantRefused(t, "worker loss moves to one combined stream",
		resp, http.StatusConflict, "stream-moved", "reload-playlist")
	combinedSegs := readStreamPlaylistSegments(t, deploy, playing, "p1")
	fetchSegmentUntilOK(t, deploy, playing, "p1", combinedSegs[0])

	combined := readStoredPlan(t, pool, playing.ID).Streams["p1"]
	deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running') AND NOT prepare`)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,p1,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, combined.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
		ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, combined.Hash)
	wantRefused(t, "a second loss moves to the other single-audio untagged version",
		fetch(t, deploy.base, streamURL(playing, "p1", combinedSegs[len(combinedSegs)-1]), nil),
		http.StatusConflict, "stream-moved", "reload-playlist")

	var movedVersionID string
	if err := pool.QueryRow(context.Background(), `SELECT version_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&movedVersionID); err != nil {
		t.Fatal(err)
	}
	if movedVersionID != otherVersionID {
		t.Fatalf("moved version = %s, want other version %s", movedVersionID, otherVersionID)
	}
	p2Segs := readStreamPlaylistSegments(t, deploy, playing, "p2")
	fetchSegmentUntilOK(t, deploy, playing, "p2", p2Segs[0])
}

// When the playing file is removed from collection.Copies during a separate-audio
// playback and a move is needed, escalate must not loop 503 forever: it either
// moves cleanly to another compatible version or ends conversion-stopped once
// the recovery budget is spent.
func TestSeparateAudioMoveWhenPlayingFileRemovedDoesNotLoop503(t *testing.T) {
	t.Run("no other version ends cleanly", func(t *testing.T) {
		taggedFilm := dualAudioHDRFixture(t, 24, true)
		deploy := started(t, map[string][]byte{"Gone File (2024).mkv": taggedFilm}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		titleID := deploy.filmID("Gone File")
		playing, _ := startSeparatePlayback(t, deploy, titleID, nil)
		vSegs := readStreamPlaylistSegments(t, deploy, playing, "v")
		fetchSegmentUntilOK(t, deploy, playing, "v", vSegs[0])

		planBefore := readStoredPlan(t, pool, playing.ID)
		// Remove the playing copy from collection.Copies and force ErrOtherVersion with no compatible alternative.
		deploy.sql(`DELETE FROM media_sources WHERE id = $1::uuid`, planBefore.CopyID)
		deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running') AND NOT prepare`)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)),
			incident_used_ms = 120000, incident_at = clock_timestamp() - interval '25 seconds', incident_count = 1
			WHERE id = $1::uuid`, playing.ID, spec.OutputVersion+50)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
			ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, planBefore.Streams["v"].Hash)

		wantRefused(t, "removed file ends playback instead of looping 503",
			fetch(t, deploy.base, streamURL(playing, "v", vSegs[len(vSegs)-1]), nil),
			http.StatusGone, "playback-ended", "play-again")

		var endedBecause string
		if err := pool.QueryRow(context.Background(), `SELECT COALESCE(ended_because, '') FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&endedBecause); err != nil {
			t.Fatal(err)
		}
		if endedBecause != "conversion-stopped" {
			t.Fatalf("ended_because = %q, want conversion-stopped", endedBecause)
		}
	})

	t.Run("compatible other version moves cleanly", func(t *testing.T) {
		v1Film := dualAudioHDRFixture(t, 24, true)
		v2Film := dualAudioHDRFixture(t, 24, true)
		deploy := started(t, map[string][]byte{
			"Gone Move (2024)/Gone Move (2024) - Copy A.mkv": v1Film,
			"Gone Move (2024)/Gone Move (2024) - Copy B.mkv": v2Film,
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		titleID := deploy.filmID("Gone Move")
		playing, _ := startSeparatePlayback(t, deploy, titleID, nil)
		vSegs := readStreamPlaylistSegments(t, deploy, playing, "v")
		fetchSegmentUntilOK(t, deploy, playing, "v", vSegs[0])

		planBefore := readStoredPlan(t, pool, playing.ID)
		var startVersionID string
		if err := pool.QueryRow(context.Background(), `SELECT version_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&startVersionID); err != nil {
			t.Fatal(err)
		}
		// Remove the playing file so activeStreamLanguages returns empty, while the second version remains ready.
		deploy.sql(`DELETE FROM media_sources WHERE id = $1::uuid`, planBefore.CopyID)
		deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running') AND NOT prepare`)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
			playing.ID, spec.OutputVersion+50)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
			ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, planBefore.Streams["v"].Hash)

		wantRefused(t, "removed file moves to surviving version instead of looping 503",
			fetch(t, deploy.base, streamURL(playing, "v", vSegs[len(vSegs)-1]), nil),
			http.StatusConflict, "stream-moved", "reload-playlist")

		var movedVersionID string
		if err := pool.QueryRow(context.Background(), `SELECT version_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&movedVersionID); err != nil {
			t.Fatal(err)
		}
		if movedVersionID == startVersionID {
			t.Fatalf("expected move off removed version %s, stayed on %s", startVersionID, movedVersionID)
		}
		p1Segs := readStreamPlaylistSegments(t, deploy, playing, "p1")
		fetchSegmentUntilOK(t, deploy, playing, "p1", p1Segs[0])
	})
}
