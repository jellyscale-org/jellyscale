//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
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

// Under a data cap where a 1080p SDR HLS copy steps its 5.1/TrueHD audio down
// to stereo AAC, hinting the film's own default or alternate language must not
// make degradesAudio think the copy kept 5.1/TrueHD and drop a higher-quality
// HDR re-encode.
func TestCappedSteppedDownCopyWithHintStillUpgradesToHDRReencode(t *testing.T) {
	for _, lang := range []string{"eng", "jpn"} {
		t.Run("hint_"+lang, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			seedWorker(t, pool)
			ctx := context.Background()
			sdr1080 := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
				FrameRate: 24, LengthMs: seededLengthMs}
			hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
				BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
			eng51 := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, BitRate: 640_000, SampleRate: 48000, Language: "eng", Default: true}
			jpn51 := media.Track{Index: 2, Kind: "audio", Codec: "ac3", Channels: 6, BitRate: 640_000, SampleRate: 48000, Language: "jpn"}
			title, _ := seedFilm(t, pool, sdr1080, eng51, jpn51)
			sdrID := mustVersions(t, pool, title)[0]
			hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, eng51, jpn51)
			// (15_500_000 + 640_000) * 1.25 = 20_175_000 > 20M (steps down to stereo AAC),
			// (15_500_000 + 192_000) * 1.25 = 19_615_000 <= 20M (fits as HLS copy).
			if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 16500000, video_peak_bps = 15500000, init_bytes = 100, peak_exact = true WHERE id = $1::uuid`, sdrID); err != nil {
				t.Fatal(err)
			}
			versions := versionsOf(t, pool, title, 2)
			device := Device{
				Delivery: []string{"file", "hls"},
				File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
				Video: []VideoCapability{
					{Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153, MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"hdr10", "sdr"}},
					{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}},
				},
				Audio: []AudioCapability{{Codec: "ac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}},
			}
			service := explainService(pool)
			who := seedViewer(t, pool)
			started, err := service.Start(ctx, who, Request{
				TitleID:                title,
				Versions:               versions,
				Device:                 device,
				MaxBitrate:             20_000_000,
				PreferredAudioLanguage: lang,
			})
			if err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			if started.VersionID != hdrID || started.Picture.Shown != "hdr10" {
				t.Fatalf("hint %q chose version %s (shown=%q), want HDR re-encode %s", lang, started.VersionID, started.Picture.Shown, hdrID)
			}
		})
	}
}

// On an uncapped title with a 480p file carrying TrueHD or DTS 5.1 default
// and a 4K re-encode delivering stereo AAC, hinting the default language keeps
// the 480p file instead of swapping to the re-encode.
func TestUncappedHintMatchingLosslessOrSurroundDefaultKeeps480pFile(t *testing.T) {
	for _, tc := range []struct {
		name     string
		codec    string
		channels int
	}{
		{"truehd default", "truehd", 8},
		{"dts 5.1 default", "dts", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			seedWorker(t, pool)
			ctx := context.Background()
			sdr480 := media.Picture{Codec: "h264", Profile: "High", Level: 31, Width: 854, Height: 480,
				FrameRate: 24, LengthMs: seededLengthMs}
			uhd4k := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160,
				FrameRate: 24, LengthMs: seededLengthMs}
			engRich := media.Track{Index: 1, Kind: "audio", Codec: tc.codec, Channels: tc.channels, SampleRate: 48000, Language: "eng", Default: true}
			title, _ := seedFilm(t, pool, sdr480, engRich)
			v480 := mustVersions(t, pool, title)[0]
			seedReencodeOnlyVersion(t, pool, title, uhd4k, engRich)
			versions := versionsOf(t, pool, title, 2)
			device := Device{
				Delivery: []string{"file", "hls"},
				File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
				Video: []VideoCapability{
					{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}},
				},
				Audio: []AudioCapability{
					{Codec: tc.codec, MaxChannels: tc.channels},
					{Codec: "aac", MaxChannels: 2},
				},
			}
			service := explainService(pool)
			who := seedViewer(t, pool)
			started, err := service.Start(ctx, who, Request{
				TitleID:                title,
				Versions:               versions,
				Device:                 device,
				PreferredAudioLanguage: "eng",
			})
			if err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			if started.VersionID != v480 || started.Delivery != "file" {
				t.Fatalf("got version %s (%s), want 480p file %s", started.VersionID, started.Delivery, v480)
			}
			if started.SelectedAudioTrackID == "" {
				t.Fatalf("expected SelectedAudioTrackID to name matched default track")
			}
		})
	}
}

// On the keeps() HLS copy path itself (measured peak fitting under the cap),
// an explicit unplayable audio pick with a bitmap-cue subtitle hint still
// refuses track-unavailable (422).
func TestKeepsPathExplicitAudioRefusalPreservedWithBitmapHint(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAAC := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	fraAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "fra"}
	fraPGS := media.Track{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "fra"}
	title, versions := seedFilm(t, pool, pic, engAAC, fraAAC, fraPGS)
	if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 9000000, video_peak_bps = 8000000, init_bytes = 100, peak_exact = true`); err != nil {
		t.Fatal(err)
	}
	var fraID string
	for _, tr := range versions[0].Tracks {
		if tr.Kind == "audio" && tr.Language == "fra" {
			fraID = tr.ID
		}
	}
	device := Device{
		Delivery:  []string{"hls"},
		Video:     []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "ac3", MaxChannels: 6}},
		Subtitles: LinkedSubtitles{ExternalBitmap: []string{bitmapCuesPNG}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)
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
}

// On the keeps() HLS copy path, when neither the default track nor the hinted
// alternate track is declared playable over HLS, a soft audio hint must still
// start playback (201) rather than refusing TrackUnavailable (422).
func TestKeepsPathHintDoesNotRefuseWhenNeitherSoundPlayable(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAC3 := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, BitRate: 640_000, SampleRate: 48000, Language: "eng", Default: true}
	fraFLAC := media.Track{Index: 2, Kind: "audio", Codec: "flac", Channels: 2, SampleRate: 48000, Language: "fra"}
	title, versions := seedFilm(t, pool, pic, engAC3, fraFLAC)
	if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 9000000, video_peak_bps = 8000000, init_bytes = 100, peak_exact = true`); err != nil {
		t.Fatal(err)
	}
	device := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mp4"}},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "opus", MaxChannels: 2}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)
	started, err := service.Start(ctx, who, Request{
		TitleID:                title,
		Versions:               versions,
		Device:                 device,
		MaxBitrate:             20_000_000,
		PreferredAudioLanguage: "fra",
	})
	if err != nil {
		t.Fatalf("Start failed when neither sound playable with soft hint: %v", err)
	}
	if started.Delivery != "hls" || started.Picture.FilmCodec != "" {
		t.Fatalf("got delivery=%q picture=%+v, want hls copy", started.Delivery, started.Picture)
	}
}

// On an uncapped 4K film with a ready prepared 1080p rendition for one audio
// track, a soft audio hint serves that ready rendition (setting
// selectedAudioTrackId when it matches the hinted language) instead of starting
// a new encode or returning 503 cannot-convert-now.
func TestUncappedPlayServesReadyPreparedRenditionWithAudioHint(t *testing.T) {
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAC3 := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true}
	engAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng"}
	jpnAAC := media.Track{Index: 3, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn"}
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	for _, tc := range []struct {
		name        string
		preparedIdx int
		hint        string
		explicit    bool
		worker      bool
		wantLang    string
	}{
		{"auto matching eng default no worker", 1, "eng", false, false, "eng"},
		{"auto matching eng default with worker", 1, "eng", false, true, "eng"},
		{"auto unmet jpn no worker", 1, "jpn", false, false, ""},
		{"auto unmet jpn with worker", 1, "jpn", false, true, ""},
		{"explicit matching eng default no worker", 1, "eng", true, false, "eng"},
		{"explicit unmet jpn no worker", 1, "jpn", true, false, ""},
		{"mirror only hinted jpn prepared", 3, "jpn", false, false, "jpn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			if tc.worker {
				seedWorker(t, pool)
			}
			title, versions := seedFilm(t, pool, uhd, engAC3, engAAC, jpnAAC)
			copies, _, err := collection.Copies(ctx, pool, title)
			if err != nil || len(copies) != 1 {
				t.Fatalf("copies = %v (%v)", copies, err)
			}
			_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
			if err != nil {
				t.Fatal(err)
			}
			rendition, ok := transcode.PreparedSpecForAudio(versions[0].ID, copies[0], length, measured, tc.preparedIdx)
			if !ok {
				t.Fatalf("PreparedSpecForAudio returned false for stream %d", tc.preparedIdx)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
				VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
				t.Fatal(err)
			}
			wantSelected := ""
			if tc.wantLang != "" {
				for _, tr := range versions[0].Tracks {
					if tr.Kind == "audio" && tr.Language == tc.wantLang {
						if tc.preparedIdx == 1 && tr.Default {
							wantSelected = tr.ID
						} else if tc.preparedIdx == 3 && tr.Language == "jpn" {
							wantSelected = tr.ID
						}
					}
				}
			}
			service := explainService(pool)
			who := seedViewer(t, pool)
			req := Request{
				TitleID:                title,
				Versions:               versions,
				Device:                 device,
				PreferredAudioLanguage: tc.hint,
			}
			if tc.explicit {
				rendID := "re-encoded-1920x1080"
				req.VersionID = versions[0].ID
				req.RenditionID = &rendID
			}
			started, err := service.Start(ctx, who, req)
			if err != nil {
				t.Fatalf("Start failed (expected ready prepared rendition): %v", err)
			}
			if started.SelectedAudioTrackID != wantSelected {
				t.Fatalf("SelectedAudioTrackID = %q, want %q", started.SelectedAudioTrackID, wantSelected)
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

// Under a data cap with an uncounted Cues-bound peak, a soft audio hint falls
// back to unhinted Direct Play when the bound holds the cap, and never serves
// the file as-is when the peak exceeds the cap.
func TestCappedCuesBoundPeakHintFallbackAndCapEnforcement(t *testing.T) {
	isDub, isOrig := false, true
	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAC3 := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub}
	jpnAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Original: &isOrig}
	device := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	setup := func(t *testing.T, peakBps int64, exact bool) (*Service, Who, string, []collection.Version, string) {
		t.Helper()
		pool := ownPlaybackPool(t)
		ctx := context.Background()
		title, versions := seedFilm(t, pool, pic, engAC3, jpnAAC)
		if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = $1, video_peak_bps = $1, init_bytes = 100, peak_exact = $2`, peakBps, exact); err != nil {
			t.Fatal(err)
		}
		var jpnID string
		for _, tr := range versions[0].Tracks {
			if tr.Language == "jpn" {
				jpnID = tr.ID
			}
		}
		return explainService(pool), seedViewer(t, pool), title, versions, jpnID
	}

	t.Run("bound within cap falls back to Direct Play on auto and original rendition", func(t *testing.T) {
		// With peak_exact=false, peak_bps=4M, video_peak_bps=4M, and maxBitrate=5M,
		// unhinted Direct Play fits the cap (4M*1.25 <= 5M), while hinted HLS copy
		// converting AC3 to AAC exceeds it ((4M+192k)*1.25 > 5M) and exits keeps()
		// with capCounting.
		service, who, title, versions, jpnID := setup(t, 4_000_000, false)
		ctx := context.Background()
		started, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			Device:                 device,
			MaxBitrate:             5_000_000,
			PreferredAudioLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("auto capped cues-bound Start failed: %v", err)
		}
		if started.Delivery != "file" || started.SelectedAudioTrackID != jpnID {
			t.Fatalf("auto got delivery=%q selected=%q, want file with %q", started.Delivery, started.SelectedAudioTrackID, jpnID)
		}
		rendID := "original"
		origStarted, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			VersionID:              versions[0].ID,
			RenditionID:            &rendID,
			Device:                 device,
			MaxBitrate:             5_000_000,
			PreferredAudioLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("rendition=original capped cues-bound Start failed: %v", err)
		}
		if origStarted.Delivery != "file" || origStarted.SelectedAudioTrackID != jpnID {
			t.Fatalf("original got delivery=%q selected=%q, want file with %q", origStarted.Delivery, origStarted.SelectedAudioTrackID, jpnID)
		}
	})

	t.Run("peak over cap never falls back to Direct Play", func(t *testing.T) {
		service, who, title, versions, _ := setup(t, 8_000_000, false)
		if _, err := service.Pool.Exec(context.Background(), `INSERT INTO copy_failures (copy_id, token, failure, attempts, failed_at)
			SELECT id, checked_token, 'failed', 10, now() FROM media_sources`); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		started, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			Device:                 device,
			MaxBitrate:             5_000_000,
			PreferredAudioLanguage: "eng",
		})
		if err == nil && started.Delivery == "file" {
			t.Fatalf("auto over-cap fallback served file directly under 5M cap: %+v", started)
		}
		rendID := "original"
		origStarted, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			VersionID:              versions[0].ID,
			RenditionID:            &rendID,
			Device:                 device,
			MaxBitrate:             5_000_000,
			PreferredAudioLanguage: "eng",
		})
		if !errors.Is(err, DataCapNotMet) {
			t.Fatalf("original over-cap got started=%+v err=%v, want DataCapNotMet", origStarted, err)
		}
	})

	t.Run("unmeasured peak never falls back to Direct Play", func(t *testing.T) {
		service, who, title, versions, _ := setup(t, 1, false)
		ctx := context.Background()
		if _, err := service.Pool.Exec(ctx, `UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`); err != nil {
			t.Fatal(err)
		}
		started, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			Device:                 device,
			MaxBitrate:             5_000_000,
			PreferredAudioLanguage: "eng",
		})
		if err == nil && started.Delivery == "file" {
			t.Fatalf("auto unmeasured-peak fallback served file directly under 5M cap: %+v", started)
		}
		rendID := "original"
		origStarted, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			VersionID:              versions[0].ID,
			RenditionID:            &rendID,
			Device:                 device,
			MaxBitrate:             5_000_000,
			PreferredAudioLanguage: "eng",
		})
		if !errors.Is(err, DataCapNotMet) {
			t.Fatalf("original unmeasured-peak got started=%+v err=%v, want DataCapNotMet", origStarted, err)
		}
	})
}

// When admission refuses a hinted HLS audio copy (no worker or busy worker),
// Play falls back to unhinted Direct Play instead of returning 503 — unless
// doing so would violate the viewer's data cap.
func TestHintedHLSCopyAdmissionRefusalFallsBackToDirectPlay(t *testing.T) {
	isDub, isOrig := false, true
	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAC3 := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub}
	jpnAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Original: &isOrig}
	device := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}

	t.Run("no worker uncapped falls back to Direct Play", func(t *testing.T) {
		pool := ownPlaybackPool(t)
		ctx := context.Background()
		title, versions := seedFilm(t, pool, pic, engAC3, jpnAAC)
		var jpnID string
		for _, tr := range versions[0].Tracks {
			if tr.Language == "jpn" {
				jpnID = tr.ID
			}
		}
		service := explainService(pool)
		who := seedViewer(t, pool)
		started, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			Device:                 device,
			PreferredAudioLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("Start failed with no worker on hinted HLS copy: %v", err)
		}
		if started.Delivery != "file" || started.SelectedAudioTrackID != jpnID {
			t.Fatalf("got delivery=%q selected=%q, want file with %q", started.Delivery, started.SelectedAudioTrackID, jpnID)
		}
	})

	t.Run("busy worker uncapped falls back to Direct Play", func(t *testing.T) {
		pool := ownPlaybackPool(t)
		seedWorker(t, pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET slots = 0, cores = 0, locked = false`); err != nil {
			t.Fatal(err)
		}
		title, versions := seedFilm(t, pool, pic, engAC3, jpnAAC)
		var jpnID string
		for _, tr := range versions[0].Tracks {
			if tr.Language == "jpn" {
				jpnID = tr.ID
			}
		}
		service := explainService(pool)
		who := seedViewer(t, pool)
		started, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			Device:                 device,
			PreferredAudioLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("Start failed with busy worker on hinted HLS copy: %v", err)
		}
		if started.Delivery != "file" || started.SelectedAudioTrackID != jpnID {
			t.Fatalf("got delivery=%q selected=%q, want file with %q", started.Delivery, started.SelectedAudioTrackID, jpnID)
		}
	})

	t.Run("capped over-cap film without worker does not bypass cap", func(t *testing.T) {
		pool := ownPlaybackPool(t)
		ctx := context.Background()
		title, versions := seedFilm(t, pool, pic, engAC3, jpnAAC)
		if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 8000000, video_peak_bps = 4000000, init_bytes = 100, peak_exact = true`); err != nil {
			t.Fatal(err)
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
			MaxBitrate:             6_000_000,
			PreferredAudioLanguage: "eng",
		})
		if err == nil && started.Delivery == "file" {
			t.Fatalf("over-cap no-worker fallback served file directly: %+v", started)
		}
		if !errors.Is(err, CannotConvertNow) {
			t.Fatalf("got started=%+v err=%v, want CannotConvertNow", started, err)
		}
	})
}

// A hinted explicit rendition under maxBitrate never falls back to a ready
// prepared rendition whose own rate ceiling exceeds the viewer's data cap.
func TestCappedExplicitRenditionHintNeverServesOverCapPreparedRendition(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	// Unrated stereo AAC is copied into the prepared 1080p rendition, so its
	// SoundBitrate() uses unknownAudioBitrate and exceeds maxBitrate (16M) while
	// renditionFitsCap(re-encoded-1920x1080, 16M) passes (15.792M <= 16M).
	engAAC := media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, BitRate: 0, SampleRate: 48000, Language: "eng", Default: true}
	fraAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, BitRate: 192_000, SampleRate: 48000, Language: "fra"}
	title, versions := seedFilm(t, pool, uhd, engAAC, fraAAC)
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
	if spec.CapHolds(16_000_000, rendition.VideoBitrate+rendition.SoundBitrate()) {
		t.Fatalf("test fixture precondition failed: prepared spec fits 16M cap (video=%d sound=%d)",
			rendition.VideoBitrate, rendition.SoundBitrate())
	}
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
		t.Fatal(err)
	}
	// Make the prepared rendition's rate ceiling exceed maxBitrate (16M) while
	// renditionFitsCap(re-encoded-1920x1080, 16M) remains true (15.792M <= 16M).
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}, {Codec: "ac3", MaxChannels: 6}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)
	rendID := "re-encoded-1920x1080"
	started, err := service.Start(ctx, who, Request{
		TitleID:                title,
		Versions:               versions,
		VersionID:              versions[0].ID,
		RenditionID:            &rendID,
		Device:                 device,
		MaxBitrate:             16_000_000,
		PreferredAudioLanguage: "fra",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	var rawPlan []byte
	if err := pool.QueryRow(ctx, `SELECT plan FROM playbacks WHERE id = $1::uuid`, started.ID).Scan(&rawPlan); err != nil {
		t.Fatal(err)
	}
	var stored Plan
	if err := json.Unmarshal(rawPlan, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Streams[pictureStream].Spec.Prepared {
		t.Fatalf("capped explicit rendition bypassed cap with prepared spec: %+v", stored.Streams[pictureStream].Spec)
	}
}

// Clearing a soft audio hint restores skipOriginal so a ready prepared
// rendition for a marked original is still used when the hint matches the
// default track.
func TestPreparedRenditionFallbackResetsSkipOriginal(t *testing.T) {
	isDub, isOrig := false, true
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAAC := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub}
	jpnAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Original: &isOrig}
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	for _, tc := range []struct {
		name     string
		capRate  int64
		explicit bool
	}{
		{"uncapped auto", 0, false},
		{"uncapped explicit", 0, true},
		{"capped auto", 16_000_000, false},
		{"capped explicit", 16_000_000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			title, versions := seedFilm(t, pool, uhd, engAAC, jpnAAC)
			if tc.capRate > 0 {
				if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`); err != nil {
					t.Fatal(err)
				}
			}
			copies, _, err := collection.Copies(ctx, pool, title)
			if err != nil || len(copies) != 1 {
				t.Fatalf("copies = %v (%v)", copies, err)
			}
			_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
			if err != nil {
				t.Fatal(err)
			}
			rendition, ok := transcode.PreparedSpecForAudio(versions[0].ID, copies[0], length, measured, 2)
			if !ok {
				t.Fatal("PreparedSpecForAudio returned false for jpn original")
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
				MaxBitrate:             tc.capRate,
				PreferredAudioLanguage: "eng",
			}
			if tc.explicit {
				rendID := "re-encoded-1920x1080"
				req.VersionID = versions[0].ID
				req.RenditionID = &rendID
			}
			var jpnID string
			for _, tr := range versions[0].Tracks {
				if tr.Kind == "audio" && tr.Language == "jpn" {
					jpnID = tr.ID
				}
			}
			started, err := service.Start(ctx, who, req)
			if err != nil {
				t.Fatalf("Start failed (expected ready jpn prepared rendition): %v", err)
			}
			if started.SelectedAudioTrackID != jpnID {
				t.Fatalf("SelectedAudioTrackID = %q, want marked original %q", started.SelectedAudioTrackID, jpnID)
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
		})
	}
}

// When the default track matches the hinted language and has a ready prepared
// rendition while a marked same-language AAC original does not, Play uses the
// ready default rendition instead of returning 503 or starting a new encode.
func TestUncappedPlayUsesReadyDefaultRenditionWhenEngOriginalNotReady(t *testing.T) {
	isDub, isOrig := false, true
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAC3 := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub}
	engAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Original: &isOrig}
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	for _, tc := range []struct {
		name     string
		explicit bool
	}{
		{"auto", false},
		{"explicit rendition", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			title, versions := seedFilm(t, pool, uhd, engAC3, engAAC)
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
				t.Fatal("PreparedSpecForAudio returned false for default AC3 track")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
				VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
				t.Fatal(err)
			}
			var engAC3ID string
			for _, tr := range versions[0].Tracks {
				if tr.Kind == "audio" && tr.Default {
					engAC3ID = tr.ID
				}
			}
			service := explainService(pool)
			who := seedViewer(t, pool)
			req := Request{
				TitleID:                title,
				Versions:               versions,
				Device:                 device,
				PreferredAudioLanguage: "eng",
			}
			if tc.explicit {
				rendID := "re-encoded-1920x1080"
				req.VersionID = versions[0].ID
				req.RenditionID = &rendID
			}
			started, err := service.Start(ctx, who, req)
			if err != nil {
				t.Fatalf("Start failed (expected ready eng default rendition): %v", err)
			}
			if started.SelectedAudioTrackID != engAC3ID {
				t.Fatalf("SelectedAudioTrackID = %q, want default %q", started.SelectedAudioTrackID, engAC3ID)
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

// When no worker can serve WebVTT and an explicit in-file subtitle pick is
// paired with a soft audio hint on a film that Direct Plays unhinted, Play
// falls back to Direct Play instead of returning 503.
func TestExplicitInFileSubtitleWithAudioHintWithoutWorkerDirectPlays(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	isDub, isOrig := false, true
	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAC3 := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub}
	jpnAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Original: &isOrig}
	engSub := media.Track{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}
	title, versions := seedFilm(t, pool, pic, engAC3, jpnAAC, engSub)
	var jpnID, subID string
	for _, tr := range versions[0].Tracks {
		if tr.Kind == "audio" && tr.Language == "jpn" {
			jpnID = tr.ID
		}
		if tr.Kind == "subtitle" {
			subID = tr.ID
		}
	}
	device := Device{
		Delivery:  []string{"file", "hls"},
		File:      FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mp4": {"subrip"}}},
		Video:     []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}},
	}
	service := explainService(pool)
	service.WorkerAlive = func(context.Context) (bool, error) { return false, nil }
	who := seedViewer(t, pool)
	started, err := service.Start(ctx, who, Request{
		TitleID:                title,
		Versions:               versions,
		Device:                 device,
		SubtitleTrackID:        &subID,
		PreferredAudioLanguage: "eng",
	})
	if err != nil {
		t.Fatalf("Start failed with explicit in-file subtitle and soft audio hint: %v", err)
	}
	if started.Delivery != "file" || started.SelectedAudioTrackID != jpnID || started.SelectedSubtitleTrackID != subID {
		t.Fatalf("got delivery=%q audio=%q subtitle=%q, want file with %q and %q",
			started.Delivery, started.SelectedAudioTrackID, started.SelectedSubtitleTrackID, jpnID, subID)
	}
}

// When an HDR re-encode steps down to SDR with no worker and only the default
// audio's SDR prepared rendition is ready, an unmet soft audio hint still uses
// that ready SDR prepared rendition instead of refusing.
func TestHDRStepDownWithAudioHintUsesReadySDRPreparedRendition(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	engAC3 := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true}
	jpnAAC := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn"}
	title, versions := seedFilm(t, pool, hdr4k, engAC3, jpnAAC)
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
		t.Fatal("PreparedSpecForAudio returned false for default track")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
		t.Fatal(err)
	}
	device := Device{
		Delivery: []string{"hls"},
		Video: []VideoCapability{
			{Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"hdr10", "sdr"}},
			{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}},
		},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)
	started, err := service.Start(ctx, who, Request{
		TitleID:                title,
		Versions:               versions,
		Device:                 device,
		PreferredAudioLanguage: "jpn",
	})
	if err != nil {
		t.Fatalf("Start failed (expected ready eng SDR prepared rendition on HDR step-down): %v", err)
	}
	if started.SelectedAudioTrackID != "" {
		t.Fatalf("SelectedAudioTrackID = %q, want empty (unmet jpn hint)", started.SelectedAudioTrackID)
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
		t.Fatalf("expected ready prepared SDR spec, got %+v", stored.Streams[pictureStream].Spec)
	}
}

// On three-track files where both the default and marked original have ready
// prepared renditions or servable capped copies, a better-matching default
// track wins over a non-matching (or base-language) marked original, while an
// exact-language marked original still beats a base-language default.
func TestThreeTrackHintPrefersBetterMatchingDefaultOverOriginal(t *testing.T) {
	isDub, isOrig := false, true
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	hd := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}

	t.Run("ready renditions", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			tracks   []media.Track
			hint     string
			wantLang string
			capRate  int64
		}{
			{
				name: "por default beats jpn original for por-BR hint",
				tracks: []media.Track{
					{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "por", Default: true, Original: &isDub},
					{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "por-BR", Original: &isDub},
					{Index: 3, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Original: &isOrig},
				},
				hint: "por-BR", wantLang: "por", capRate: 16_000_000,
			},
			{
				name: "eng AC3 default beats jpn original for eng hint",
				tracks: []media.Track{
					{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub},
					{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Original: &isDub},
					{Index: 3, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Original: &isOrig},
				},
				hint: "eng", wantLang: "eng", capRate: 0,
			},
			{
				name: "exact por-BR original beats base por default for por-BR hint",
				tracks: []media.Track{
					{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "por", Default: true, Original: &isDub},
					{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "por-BR", Original: &isDub},
					{Index: 3, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "por-BR", Original: &isOrig},
				},
				hint: "por-BR", wantLang: "por-BR", capRate: 16_000_000,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pool := ownPlaybackPool(t)
				ctx := context.Background()
				title, versions := seedFilm(t, pool, uhd, tc.tracks...)
				if tc.capRate > 0 {
					if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`); err != nil {
						t.Fatal(err)
					}
				}
				copies, _, err := collection.Copies(ctx, pool, title)
				if err != nil || len(copies) != 1 {
					t.Fatalf("copies = %v (%v)", copies, err)
				}
				_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
				if err != nil {
					t.Fatal(err)
				}
				for _, idx := range []int{1, 3} {
					rendition, ok := transcode.PreparedSpecForAudio(versions[0].ID, copies[0], length, measured, idx)
					if !ok {
						t.Fatalf("PreparedSpecForAudio returned false for stream %d", idx)
					}
					if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
						VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
						t.Fatal(err)
					}
				}
				var wantID string
				for _, tr := range versions[0].Tracks {
					if tr.Kind == "audio" && tr.Language == tc.wantLang && (tr.Default || tr.Original != nil && *tr.Original) {
						wantID = tr.ID
						break
					}
				}
				service := explainService(pool)
				who := seedViewer(t, pool)
				started, err := service.Start(ctx, who, Request{
					TitleID:                title,
					Versions:               versions,
					Device:                 device,
					MaxBitrate:             tc.capRate,
					PreferredAudioLanguage: tc.hint,
				})
				if err != nil {
					t.Fatalf("Start failed: %v", err)
				}
				if started.SelectedAudioTrackID != wantID {
					t.Fatalf("SelectedAudioTrackID = %q, want %q (%s)", started.SelectedAudioTrackID, wantID, tc.wantLang)
				}
			})
		}
	})

	t.Run("capped HLS copy picks por default over jpn original for por-BR hint", func(t *testing.T) {
		pool := ownPlaybackPool(t)
		seedWorker(t, pool)
		ctx := context.Background()
		porRated := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, BitRate: 192_000, SampleRate: 48000, Language: "por", Default: true, Original: &isDub}
		porBRUnrated := media.Track{Index: 2, Kind: "audio", Codec: "ac3", Channels: 6, BitRate: 0, SampleRate: 48000, Language: "por-BR", Original: &isDub}
		jpnRated := media.Track{Index: 3, Kind: "audio", Codec: "ac3", Channels: 6, BitRate: 192_000, SampleRate: 48000, Language: "jpn", Original: &isOrig}
		title, versions := seedFilm(t, pool, hd, porRated, porBRUnrated, jpnRated)
		if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 7500000, video_peak_bps = 6968000, init_bytes = 100, peak_exact = true`); err != nil {
			t.Fatal(err)
		}
		var porID string
		for _, tr := range versions[0].Tracks {
			if tr.Kind == "audio" && tr.Default {
				porID = tr.ID
			}
		}
		// No stereo AAC step-down: unrated por-BR falls back to peak.Bps (7.5M*1.25 =
		// 9.375M > 8.95M), while rated por default and jpn original fit ((6.968M+192k)*1.25 = 8.95M).
		copyDevice := Device{
			Delivery: []string{"hls"},
			Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
			Audio:    []AudioCapability{{Codec: "ac3", MaxChannels: 6}},
		}
		service := explainService(pool)
		who := seedViewer(t, pool)
		started, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			Device:                 copyDevice,
			MaxBitrate:             8_950_000,
			PreferredAudioLanguage: "por-BR",
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if started.Delivery != "hls" || started.SelectedAudioTrackID != porID {
			t.Fatalf("got delivery=%q selected=%q, want hls with default por %q", started.Delivery, started.SelectedAudioTrackID, porID)
		}
		if len(started.Audio) < 1 || started.Audio[0].Delivery != "in-stream" {
			t.Fatalf("audio = %+v, want default por track 0 in-stream", started.Audio)
		}
	})

	t.Run("capped HLS copy skips unplayable default and keeps playable jpn original", func(t *testing.T) {
		pool := ownPlaybackPool(t)
		seedWorker(t, pool)
		ctx := context.Background()
		porAAC := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, BitRate: 192_000, SampleRate: 48000, Language: "por", Default: true, Original: &isDub}
		porBRUnrated := media.Track{Index: 2, Kind: "audio", Codec: "ac3", Channels: 6, BitRate: 0, SampleRate: 48000, Language: "por-BR", Original: &isDub}
		jpnAC3 := media.Track{Index: 3, Kind: "audio", Codec: "ac3", Channels: 6, BitRate: 192_000, SampleRate: 48000, Language: "jpn", Original: &isOrig}
		title, versions := seedFilm(t, pool, hd, porAAC, porBRUnrated, jpnAC3)
		if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 7500000, video_peak_bps = 6968000, init_bytes = 100, peak_exact = true`); err != nil {
			t.Fatal(err)
		}
		var jpnID string
		for _, tr := range versions[0].Tracks {
			if tr.Kind == "audio" && tr.Language == "jpn" {
				jpnID = tr.ID
			}
		}
		// AC3-only HLS player: unrated por-BR exceeds the cap (copied == nil),
		// por AAC converts to undeclared AAC (soundPlays == false), so Play must
		// keep the playable rated Japanese AC3 original.
		copyDevice := Device{
			Delivery: []string{"hls"},
			Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
			Audio:    []AudioCapability{{Codec: "ac3", MaxChannels: 6}},
		}
		service := explainService(pool)
		who := seedViewer(t, pool)
		started, err := service.Start(ctx, who, Request{
			TitleID:                title,
			Versions:               versions,
			Device:                 copyDevice,
			MaxBitrate:             8_950_000,
			PreferredAudioLanguage: "por-BR",
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if started.Delivery != "hls" || started.SelectedAudioTrackID != jpnID {
			t.Fatalf("got delivery=%q selected=%q, want hls with original jpn %q", started.Delivery, started.SelectedAudioTrackID, jpnID)
		}
		if len(started.Audio) < 3 || started.Audio[2].Delivery != "in-stream" {
			t.Fatalf("audio = %+v, want original jpn track 2 in-stream", started.Audio)
		}
	})
}
