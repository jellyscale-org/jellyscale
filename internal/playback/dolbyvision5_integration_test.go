//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"testing"

	"jellyscale/internal/media"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv"
)

func dv5Player(delivery, ranges []string, profiles []int) map[string]any {
	return map[string]any{
		"delivery": delivery,
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}},
		"video": []map[string]any{
			{
				"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153,
				"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
				"ranges": ranges, "dolbyVisionProfiles": profiles,
			},
			{
				"codec": "h264", "profiles": []string{"high"}, "maxLevel": 52,
				"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
				"ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{},
			},
		},
		"audio": []map[string]any{{"codec": "aac", "maxChannels": 2}},
	}
}

func TestDolbyVisionProfile5StartAndFallbacks(t *testing.T) {
	out := t.TempDir() + "/dv5.mp4"
	if err := testenv.MakeHDRFilm(out, testenv.HDRFilm{Base: "pq", DVProfile: 5, DVCompat: 0, Seconds: 2}); err != nil {
		t.Fatal(err)
	}
	dv5Bytes, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	deploy := started(t, map[string][]byte{"Amber Reef (2024).mp4": dv5Bytes})
	titleID := deploy.filmID("Amber Reef")
	version := deploy.onlyVersion(titleID)
	audioTrackID := version.Tracks[0].ID

	t.Run("dv5 capable file and hls direct plays", func(t *testing.T) {
		got := deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  dv5Player([]string{"file", "hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{5}),
		})
		if got.status != http.StatusCreated {
			t.Fatalf("Play: %d %s", got.status, got.body)
		}
		var played struct {
			ID       string `json:"id"`
			Delivery string `json:"delivery"`
			How      struct {
				Picture struct {
					Sent              string `json:"sent"`
					Shown             string `json:"shown"`
					RangePreservation string `json:"rangePreservation"`
				} `json:"picture"`
			} `json:"how"`
		}
		if err := json.Unmarshal(got.body, &played); err != nil {
			t.Fatal(err)
		}
		if played.Delivery != "file" || played.How.Picture.Sent != "as-it-is" ||
			played.How.Picture.Shown != "dolby-vision" || played.How.Picture.RangePreservation != "full-preservation" {
			t.Fatalf("unexpected direct play result: %+v", played)
		}
		if ended := deploy.end(deploy.credential, played.ID); ended.status != http.StatusNoContent {
			t.Fatalf("end: %d %s", ended.status, ended.body)
		}
	})

	for _, tc := range []struct {
		name       string
		req        map[string]any
		wantReason string
	}{
		{
			name: "dv5 capable hls only refused",
			req: map[string]any{
				"titleId": titleID,
				"device":  dv5Player([]string{"hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{5}),
			},
			wantReason: "device-cannot-play",
		},
		{
			name: "non-dv5 client with hdr10 and dv8 refused",
			req: map[string]any{
				"titleId": titleID,
				"device":  dv5Player([]string{"file", "hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{8}),
			},
			wantReason: "device-cannot-play",
		},
		{
			name: "dv5 client cannotPlay as-it-is refused",
			req: map[string]any{
				"titleId": titleID,
				"device": with(dv5Player([]string{"file", "hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{5}),
					"cannotPlay", []map[string]any{{"versionId": version.ID, "trackId": nil, "picture": "as-it-is"}}),
			},
			wantReason: "device-cannot-play",
		},
		{
			name: "dv5 client cannotPlay re-encoded refused",
			req: map[string]any{
				"titleId": titleID,
				"device": with(dv5Player([]string{"file", "hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{5}),
					"cannotPlay", []map[string]any{{"versionId": version.ID, "trackId": nil, "picture": "re-encoded"}}),
			},
			wantReason: "device-cannot-play",
		},
		{
			name: "dv5 client sound-did-not-start on default audio refused",
			req: map[string]any{
				"titleId": titleID,
				"device": with(dv5Player([]string{"file", "hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{5}),
					"cannotPlay", []map[string]any{{"versionId": version.ID, "trackId": audioTrackID, "reason": "sound-did-not-start"}}),
			},
			wantReason: "device-cannot-play",
		},
		{
			name: "dv5 client explicit re-encoded rendition refused",
			req: map[string]any{
				"titleId":     titleID,
				"renditionId": "re-encoded-640x360",
				"device":      dv5Player([]string{"file", "hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{5}),
			},
			wantReason: "rendition-unavailable",
		},
		{
			name: "dv5 client data cap above floor and below file peak refused",
			req: map[string]any{
				"titleId":    titleID,
				"maxBitrate": playbacks.MaxBitrateFloor + 1_000_000,
				"device":     dv5Player([]string{"file", "hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{5}),
			},
			wantReason: "data-cap-not-met",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantReason == "data-cap-not-met" {
				maxCap := playbacks.MaxBitrateFloor + 1_000_000
				peakBps := maxCap + 5_000_000
				deploy.sql(`UPDATE readings SET peak_bps = $1, video_peak_bps = $2, peak_exact = true WHERE id = $3::uuid`,
					peakBps, peakBps-500_000, version.ID)
				if maxCap <= playbacks.MaxBitrateFloor || maxCap >= peakBps {
					t.Fatalf("expected cap %d strictly between floor %d and peak %d", maxCap, playbacks.MaxBitrateFloor, peakBps)
				}
			}
			got := deploy.play(deploy.credential, tc.req)
			wantRefused(t, tc.name, got, http.StatusUnprocessableEntity, tc.wantReason, "choose-another")
		})
	}

	if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Fatalf("expected 0 transcode jobs for DV profile 5 across all paths, got %d", jobs)
	}
}

func TestDolbyVisionProfile5WithNonZeroCompatibilityIsRefused(t *testing.T) {
	out := t.TempDir() + "/dv51.mp4"
	if err := testenv.MakeHDRFilm(out, testenv.HDRFilm{Base: "pq", DVProfile: 5, DVCompat: 1, Seconds: 2}); err != nil {
		t.Fatal(err)
	}
	dv51Bytes, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	deploy := started(t, map[string][]byte{"Ochre Reef (2024).mp4": dv51Bytes})
	titleID := deploy.filmID("Ochre Reef")
	version := deploy.onlyVersion(titleID)
	nonDV5 := dv5Player([]string{"file", "hls"}, []string{"sdr", "hdr10", "dolby-vision"}, []int{8})

	entry := deploy.playability(titleID, nonDV5).entry(t, version.ID)
	if entry["playable"] != false {
		t.Fatalf("expected non-DV5 playability false for DV 5.1, got %+v", entry)
	}
	got := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": nonDV5})
	wantRefused(t, "DV 5.1 on non-DV5 client", got, http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Fatalf("expected 0 transcode jobs for DV 5.1, got %d", jobs)
	}
}

func TestNoBaseLayerDolbyVisionMidPlayCopyFallbackEndsCleanly(t *testing.T) {
	ctx := context.Background()
	t.Run("dv8.0 copy plan omits fallback and ends cleanly on withdrawn index", func(t *testing.T) {
		env := newDisclosureEnv(t)
		dv80 := media.Picture{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			BitDepth: 10, FrameRate: 24, Transfer: spec.PQ, LengthMs: 600_000,
			DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 0},
		}
		playbackID, secret, _ := env.startCopyPlayback(t, "Silver Inlet", dv80, []string{"hdr10", "dolby-vision"}, []int{8})
		link, err := env.playback.OpenLink(ctx, secret)
		if err != nil {
			t.Fatalf("OpenLink: %v", err)
		}
		stream := link.Plan.Streams["p"]
		if stream.Fallback != nil {
			t.Fatalf("DV 8.0 copy stream must not carry a fallback spec, got %+v", stream.Fallback)
		}
		if _, err := env.pool.Exec(ctx, `UPDATE readings SET keyframe_state = 'none', dropped_keyframes = keyframes, keyframes = '{}' WHERE id = $1::uuid`, stream.ReadingID); err != nil {
			t.Fatal(err)
		}
		if _, err := env.playback.StreamPlaylist(ctx, link, "p"); !errors.Is(err, playbacks.Ended) {
			t.Fatalf("StreamPlaylist after withdrawn index = %v, want Ended", err)
		}
		var endedBecause string
		var rev int
		if err := env.pool.QueryRow(ctx, `SELECT COALESCE(ended_because, ''), delivery_revision FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&endedBecause, &rev); err != nil {
			t.Fatal(err)
		}
		if endedBecause != string(playbacks.ConversionStopped) || rev != 0 {
			t.Fatalf("playback state after withdrawn index = (ended_because=%q, delivery_revision=%d), want (%q, 0)", endedBecause, rev, playbacks.ConversionStopped)
		}
		var nonCopyJobs int
		if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Copy')::boolean, false) = false`).Scan(&nonCopyJobs); err != nil {
			t.Fatal(err)
		}
		if nonCopyJobs != 0 {
			t.Fatalf("expected 0 fallback/non-copy transcode jobs, got %d", nonCopyJobs)
		}
	})

	for _, tc := range []struct {
		name      string
		dv        *media.DolbyVision
		withSrc   bool
		titleName string
	}{
		{name: "older plan with dv8.0 fallback source", dv: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 0}, withSrc: true, titleName: "Copper Channel"},
		{name: "older plan with dv5.1 fallback source", dv: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 1}, withSrc: true, titleName: "Amber Channel"},
		{name: "older plan with nil fallback source and dv8.0 reading", dv: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 0}, withSrc: false, titleName: "Slate Channel"},
		{name: "older plan with nil fallback source and dv5 reading", dv: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0}, withSrc: false, titleName: "Cobalt Channel"},
		{name: "older plan with nil fallback source and dv5.1 reading", dv: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 1}, withSrc: false, titleName: "Ochre Channel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDisclosureEnv(t)
			// Start with a valid DV 8.1 copy so the stored plan carries a non-nil
			// Fallback, then simulate a pre-upgrade plan pointing at a compat=0 source.
			dv81 := media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
				BitDepth: 10, FrameRate: 24, Transfer: spec.PQ, LengthMs: 600_000,
				DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1},
			}
			playbackID, secret, _ := env.startCopyPlayback(t, tc.titleName, dv81, []string{"hdr10", "dolby-vision"}, []int{8})
			link, err := env.playback.OpenLink(ctx, secret)
			if err != nil {
				t.Fatalf("OpenLink: %v", err)
			}
			stream := link.Plan.Streams["p"]
			if stream.Fallback == nil {
				t.Fatal("expected seeded DV 8.1 plan to carry a fallback")
			}
			compatZero := dv81
			compatZero.DolbyVision = tc.dv
			if tc.withSrc {
				stream.Fallback.Source = &compatZero
			} else {
				stream.Fallback.Source = nil
				readingRaw, err := json.Marshal(media.Reading{Picture: &compatZero})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := env.pool.Exec(ctx, `UPDATE readings SET tracks = $2::jsonb WHERE id = $1::uuid`, stream.ReadingID, readingRaw); err != nil {
					t.Fatal(err)
				}
			}
			link.Plan.Streams["p"] = stream
			planRaw, err := json.Marshal(link.Plan)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.pool.Exec(ctx, `UPDATE playbacks SET plan = $2::jsonb WHERE id = $1::uuid`, playbackID, planRaw); err != nil {
				t.Fatal(err)
			}
			if _, err := env.pool.Exec(ctx, `UPDATE readings SET keyframe_state = 'none', dropped_keyframes = keyframes, keyframes = '{}' WHERE id = $1::uuid`, stream.ReadingID); err != nil {
				t.Fatal(err)
			}
			refreshed, err := env.playback.OpenLink(ctx, secret)
			if err != nil {
				t.Fatalf("OpenLink refreshed: %v", err)
			}
			if _, err := env.playback.StreamPlaylist(ctx, refreshed, "p"); !errors.Is(err, playbacks.Ended) {
				t.Fatalf("StreamPlaylist = %v, want Ended", err)
			}
			var endedBecause string
			var rev int
			if err := env.pool.QueryRow(ctx, `SELECT COALESCE(ended_because, ''), delivery_revision FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&endedBecause, &rev); err != nil {
				t.Fatal(err)
			}
			if endedBecause != string(playbacks.ConversionStopped) || rev != 0 {
				t.Fatalf("playback state = (ended_because=%q, delivery_revision=%d), want (%q, 0)", endedBecause, rev, playbacks.ConversionStopped)
			}
			var nonCopyJobs int
			if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Copy')::boolean, false) = false`).Scan(&nonCopyJobs); err != nil {
				t.Fatal(err)
			}
			if nonCopyJobs != 0 {
				t.Fatalf("expected 0 fallback/non-copy transcode jobs, got %d", nonCopyJobs)
			}
		})
	}
}
