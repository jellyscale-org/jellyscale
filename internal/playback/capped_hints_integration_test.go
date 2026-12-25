//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/transcode"
)

// A bitmap-cue subtitle hint must never erase an audio track-unavailable
// refusal on capped re-encode, capped explicit rendition, or capped HLS copy.
func TestBitmapCueHintPreservesAudioTrackUnavailableRefusal(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	engDefault := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	fraAlt := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "fra"}
	fraPGS := media.Track{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "fra"}
	title, versions := seedFilm(t, pool, uhd, engDefault, fraAlt, fraPGS)
	if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`); err != nil {
		t.Fatal(err)
	}
	// Device supports bitmap cues over HLS and AC-3 only (no stereo AAC).
	device := Device{
		Delivery:  []string{"file", "hls"},
		File:      FileCapability{Containers: []string{"mp4"}},
		Video:     []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "ac3", MaxChannels: 6}},
		Subtitles: LinkedSubtitles{ExternalBitmap: []string{bitmapCuesPNG}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)

	t.Run("capped re-encode refuses undeclared AAC despite bitmap hint", func(t *testing.T) {
		_, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			Device:                    device,
			MaxBitrate:                16_000_000,
			PreferredAudioLanguage:    "fra",
			PreferredSubtitleLanguage: "fra",
		})
		if !errors.Is(err, TrackUnavailable) {
			t.Fatalf("err = %v, want TrackUnavailable", err)
		}
	})

	t.Run("capped explicit re-encoded rendition refuses undeclared AAC despite bitmap hint", func(t *testing.T) {
		rendID := "re-encoded-1920x1080"
		_, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			VersionID:                 versions[0].ID,
			RenditionID:               &rendID,
			Device:                    device,
			MaxBitrate:                16_000_000,
			PreferredAudioLanguage:    "fra",
			PreferredSubtitleLanguage: "fra",
		})
		if !errors.Is(err, TrackUnavailable) {
			t.Fatalf("err = %v, want TrackUnavailable", err)
		}
	})

	t.Run("capped HLS copy refuses explicit unplayable audio despite bitmap hint", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 9000000, video_peak_bps = 8000000, init_bytes = 100, peak_exact = true`); err != nil {
			t.Fatal(err)
		}
		var fraID string
		for _, tr := range versions[0].Tracks {
			if tr.Kind == "audio" && tr.Language == "fra" {
				fraID = tr.ID
			}
		}
		_, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			Device:                    device,
			MaxBitrate:                12_000_000,
			AudioTrackID:              &fraID,
			PreferredSubtitleLanguage: "fra",
		})
		if !errors.Is(err, TrackUnavailable) {
			t.Fatalf("err = %v, want TrackUnavailable", err)
		}
	})
}

// When the unhinted track has a ready whole prepared rendition under a cap and
// the hinted alternate language does not, capped Play leaves the audio hint
// unmet and serves the ready prepared rendition (with no worker or a 1-core
// worker, never returning 503/422 or launching a live encode).
func TestCappedPlayServesReadyPreparedRenditionWhenHintedTrackNotReady(t *testing.T) {
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	engDefault := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	fraAlt := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "fra"}
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}

	for _, tc := range []struct {
		name     string
		worker   bool
		explicit bool
	}{
		{"no worker automatic capped play", false, false},
		{"slow 1-core worker automatic capped play", true, false},
		{"no worker capped explicit rendition", false, true},
		{"slow 1-core worker capped explicit rendition", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			if tc.worker {
				seedWorker(t, pool)
				if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET cores = 1`); err != nil {
					t.Fatal(err)
				}
			}
			title, versions := seedFilm(t, pool, uhd, engDefault, fraAlt)
			if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`); err != nil {
				t.Fatal(err)
			}
			copies, _, err := collection.Copies(ctx, pool, title)
			if err != nil || len(copies) != 1 {
				t.Fatalf("copies = %v (%v)", copies, err)
			}
			_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
			if err != nil {
				t.Fatal(err)
			}
			// Only default English (stream 1) has a ready whole prepared rendition.
			rendition, ok := transcode.PreparedSpecForAudio(versions[0].ID, copies[0], length, measured, 1)
			if !ok {
				t.Fatal("PreparedSpecForAudio returned false for default track")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
				VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
				t.Fatal(err)
			}
			service := explainService(pool)
			who := seedViewer(t, pool)
			req := Request{
				TitleID:                title,
				Versions:               versions,
				Device:                 device,
				MaxBitrate:             16_000_000,
				PreferredAudioLanguage: "fra",
			}
			if tc.explicit {
				rendID := "re-encoded-1920x1080"
				req.VersionID = versions[0].ID
				req.RenditionID = &rendID
			}
			started, err := service.Start(ctx, who, req)
			if err != nil {
				t.Fatalf("Start failed (should serve ready eng prepared rendition): %v", err)
			}
			if started.Delivery != "hls" || started.SelectedAudioTrackID != "" {
				t.Fatalf("started = {delivery:%q selectedAudio:%q}, want hls with unmet audio hint", started.Delivery, started.SelectedAudioTrackID)
			}
			var rawPlan []byte
			if err := pool.QueryRow(ctx, `SELECT plan FROM playbacks WHERE id = $1::uuid`, started.ID).Scan(&rawPlan); err != nil {
				t.Fatal(err)
			}
			var stored Plan
			if err := json.Unmarshal(rawPlan, &stored); err != nil {
				t.Fatal(err)
			}
			if !stored.Streams[pictureStream].Spec.Prepared {
				t.Fatalf("expected ready prepared spec, got %+v", stored.Streams[pictureStream].Spec)
			}
			var jobs int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs`).Scan(&jobs); err != nil {
				t.Fatal(err)
			}
			if jobs != 0 {
				t.Fatalf("expected 0 transcode_jobs, got %d", jobs)
			}
		})
	}
}

// Under a cap with a ready prepared rendition and no live worker, a WebVTT
// subtitle hint is left unmet instead of refusing capped re-encode or capped
// explicit rendition with cannot-convert-now (503).
func TestCappedWebVTTHintWithoutWorkerLeavesHintUnmetOnPreparedReencode(t *testing.T) {
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	engDefault := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	engSub := media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	for _, tc := range []struct {
		name     string
		explicit bool
	}{
		{"capped re-encode", false},
		{"capped explicit re-encoded rendition", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			title, versions := seedFilm(t, pool, uhd, engDefault, engSub)
			if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`); err != nil {
				t.Fatal(err)
			}
			copies, _, err := collection.Copies(ctx, pool, title)
			if err != nil || len(copies) != 1 {
				t.Fatalf("copies = %v (%v)", copies, err)
			}
			_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
			if err != nil {
				t.Fatal(err)
			}
			rendition, ok := transcode.PreparedSpecForAudio(versions[0].ID, copies[0], length, measured, 1)
			if !ok {
				t.Fatal("PreparedSpecForAudio returned false")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
				VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
				t.Fatal(err)
			}
			service := explainService(pool)
			service.WorkerAlive = func(context.Context) (bool, error) { return false, nil }
			who := seedViewer(t, pool)
			req := Request{
				TitleID:                   title,
				Versions:                  versions,
				Device:                    device,
				MaxBitrate:                16_000_000,
				PreferredSubtitleLanguage: "eng",
			}
			if tc.explicit {
				rendID := "re-encoded-1920x1080"
				req.VersionID = versions[0].ID
				req.RenditionID = &rendID
			}
			started, err := service.Start(ctx, who, req)
			if err != nil {
				t.Fatalf("Start failed with no worker on subtitle hint: %v", err)
			}
			if started.SelectedSubtitleTrackID != "" {
				t.Fatalf("SelectedSubtitleTrackID = %q, want empty", started.SelectedSubtitleTrackID)
			}
			for _, sub := range started.Subtitles {
				if sub.Delivery == "webvtt" {
					t.Fatalf("unexpected webvtt delivery with no worker: %+v", started.Subtitles)
				}
			}
		})
	}
}

// When a soft audio hint on a capped HLS copy would exceed the cap (unrated
// alternate track falling back to peak.Bps) while the unhinted rated track fits,
// keeps() falls back to the unhinted track rather than forcing a re-encode.
func TestKeepsFallsBackToUnhintedTrackWhenHintedTrackExceedsCap(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engRated := media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, BitRate: 192_000, SampleRate: 48000, Language: "eng", Default: true}
	fraUnrated := media.Track{Index: 2, Kind: "audio", Codec: "eac3", Channels: 6, BitRate: 0, SampleRate: 48000, Language: "fra"}
	title, versions := seedFilm(t, pool, pic, engRated, fraUnrated)
	if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 20000000, video_peak_bps = 8000000, init_bytes = 100, peak_exact = true`); err != nil {
		t.Fatal(err)
	}
	device := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mp4"}},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "eac3", MaxChannels: 6}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)
	started, err := service.Start(ctx, who, Request{
		TitleID:                title,
		Versions:               versions,
		Device:                 device,
		MaxBitrate:             10_240_000,
		PreferredAudioLanguage: "fra",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if started.Delivery != "hls" || started.Picture.FilmCodec != "" {
		t.Fatalf("got delivery=%q picture=%+v, want hls copy (as-it-is)", started.Delivery, started.Picture)
	}
	if started.SelectedAudioTrackID != "" {
		t.Fatalf("SelectedAudioTrackID = %q, want empty (unhinted fallback)", started.SelectedAudioTrackID)
	}
	if len(started.Audio) < 2 || started.Audio[0].Delivery != "in-stream" {
		t.Fatalf("audio = %+v, want default eng track 0 in-stream", started.Audio)
	}
}

// On uncapped renditionId=original, an unmet audio hint whose converted sound
// the device cannot play over HLS restores the marked original track instead of
// swapping to the file's dub default.
func TestUncappedOriginalRenditionKeepsMarkedOriginalWhenHintAudioUnplayable(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	isDub, isOrig := false, true
	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engDub := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub}
	jpnOrig := media.Track{Index: 2, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "jpn", Original: &isOrig}
	fraFLAC := media.Track{Index: 3, Kind: "audio", Codec: "flac", Channels: 2, SampleRate: 48000, Language: "fra", Original: &isDub}
	title, versions := seedFilm(t, pool, pic, engDub, jpnOrig, fraFLAC)
	var jpnID string
	for _, tr := range versions[0].Tracks {
		if tr.Language == "jpn" {
			jpnID = tr.ID
		}
	}
	if jpnID == "" {
		t.Fatalf("missing jpn original track: %+v", versions[0].Tracks)
	}
	// Device plays AC-3 5.1 over HLS, not stereo AAC.
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "ac3", MaxChannels: 6}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)
	rendID := "original"
	started, err := service.Start(ctx, who, Request{
		TitleID:                title,
		Versions:               versions,
		VersionID:              versions[0].ID,
		RenditionID:            &rendID,
		Device:                 device,
		PreferredAudioLanguage: "fra",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if started.Delivery != "hls" || started.SelectedAudioTrackID != jpnID {
		t.Fatalf("got delivery=%q selectedAudio=%q, want hls with marked original %q", started.Delivery, started.SelectedAudioTrackID, jpnID)
	}
}
