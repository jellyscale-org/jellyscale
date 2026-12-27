//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"testing"

	"jellyscale/internal/media"
)

func trackIDByTitleAndKind(t *testing.T, tracks []collectionTrackView, kind, title string) string {
	t.Helper()
	for _, tr := range tracks {
		if tr.kind == kind && tr.title == title {
			return tr.id
		}
	}
	t.Fatalf("missing %s track titled %q in %+v", kind, title, tracks)
	return ""
}

type collectionTrackView struct {
	id, kind, title string
}

func subtitleDelivery(started Started, id string) string {
	for _, tr := range started.Subtitles {
		if tr.TrackID == id {
			return tr.Delivery
		}
	}
	return ""
}

// Play ranks automatic subtitle hints so unflagged signs-and-songs loses to
// full dialogue, compound/negated full titles stay full, title-word forced or
// signs-and-songs beats disposition-flagged forced, text beats picture within
// the same language and kind in both orders, commentary subtitles are excluded,
// and explicit picks always win.
func TestSubtitleRankingAndSignsAndSongsOnPlay(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	service := explainService(pool)
	who := seedViewer(t, pool)

	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAudio := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	device := Device{
		Delivery:  []string{"file", "hls"},
		File:      FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mp4": {"subrip"}}},
		Video:     []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}, ExternalBitmap: []string{bitmapCuesPNG}},
	}

	t.Run("signs-and-songs before full picks full and explicit pick wins", func(t *testing.T) {
		title, versions := seedFilm(t, pool, pic, engAudio,
			media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "Director Commentary", Commentary: true},
			media.Track{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "Signs & Songs"},
			media.Track{Index: 4, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English"},
		)
		var view []collectionTrackView
		for _, tr := range versions[0].Tracks {
			view = append(view, collectionTrackView{tr.ID, tr.Kind, tr.Title})
		}
		commentaryID := trackIDByTitleAndKind(t, view, "subtitle", "Director Commentary")
		signsID := trackIDByTitleAndKind(t, view, "subtitle", "Signs & Songs")
		fullID := trackIDByTitleAndKind(t, view, "subtitle", "English")

		started, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			Device:                    device,
			PreferredSubtitleLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if started.SelectedSubtitleTrackID != fullID {
			t.Fatalf("selected = %q, want full %q (not commentary %q or signs %q)", started.SelectedSubtitleTrackID, fullID, commentaryID, signsID)
		}

		for _, explicit := range []string{signsID, commentaryID} {
			got, err := service.Start(ctx, who, Request{
				TitleID:                   title,
				Versions:                  versions,
				Device:                    device,
				SubtitleTrackID:           &explicit,
				PreferredSubtitleLanguage: "eng",
			})
			if err != nil {
				t.Fatalf("explicit Start(%s) failed: %v", explicit, err)
			}
			if got.SelectedSubtitleTrackID != explicit {
				t.Errorf("explicit pick got %q, want %q", got.SelectedSubtitleTrackID, explicit)
			}
		}
	})

	t.Run("compound full titles beat plain full listed later", func(t *testing.T) {
		for _, compound := range []string{"Dialogue & Signs", "English (Non-Forced)"} {
			title, versions := seedFilm(t, pool, pic, engAudio,
				media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: compound},
				media.Track{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English"},
			)
			firstID := versions[0].Tracks[1].ID
			started, err := service.Start(ctx, who, Request{
				TitleID:                   title,
				Versions:                  versions,
				Device:                    device,
				PreferredSubtitleLanguage: "eng",
			})
			if err != nil {
				t.Fatalf("%s: Start failed: %v", compound, err)
			}
			if started.SelectedSubtitleTrackID != firstID {
				t.Errorf("%s: selected %q, want compound full track %q", compound, started.SelectedSubtitleTrackID, firstID)
			}
		}
	})

	t.Run("title-word signs beats disposition-flagged forced", func(t *testing.T) {
		title, versions := seedFilm(t, pool, pic, engAudio,
			media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English", Forced: true},
			media.Track{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "Signs & Songs"},
		)
		signsID := versions[0].Tracks[2].ID
		started, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			Device:                    device,
			PreferredSubtitleLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if started.SelectedSubtitleTrackID != signsID {
			t.Errorf("selected %q, want title-word signs %q over flagged forced", started.SelectedSubtitleTrackID, signsID)
		}
	})

	t.Run("text beats picture in both orders with bitmap-cue support", func(t *testing.T) {
		for _, picFirst := range []bool{true, false} {
			var subs []media.Track
			wantIndex := 1
			if picFirst {
				subs = []media.Track{
					{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"},
					{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
				}
				wantIndex = 2
			} else {
				subs = []media.Track{
					{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
					{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"},
				}
			}
			title, versions := seedFilm(t, pool, pic, append([]media.Track{engAudio}, subs...)...)
			wantID := versions[0].Tracks[wantIndex].ID
			started, err := service.Start(ctx, who, Request{
				TitleID:                   title,
				Versions:                  versions,
				Device:                    device,
				PreferredSubtitleLanguage: "eng",
			})
			if err != nil {
				t.Fatalf("picFirst=%v: Start failed: %v", picFirst, err)
			}
			if started.SelectedSubtitleTrackID != wantID {
				t.Errorf("picFirst=%v: selected %q, want text track %q", picFirst, started.SelectedSubtitleTrackID, wantID)
			}
		}
	})

	t.Run("commentary subtitle alone is not selected", func(t *testing.T) {
		title, versions := seedFilm(t, pool, pic, engAudio,
			media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "Director Commentary"},
		)
		started, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			Device:                    device,
			PreferredSubtitleLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if started.SelectedSubtitleTrackID != "" {
			t.Errorf("selected commentary subtitle %q, want none", started.SelectedSubtitleTrackID)
		}
	})

	t.Run("plain full picture beats text SDH on direct and converted playback", func(t *testing.T) {
		title, versions := seedFilm(t, pool, pic, engAudio,
			media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English (SDH)", HearingImpaired: true},
			media.Track{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng", Title: "English"},
		)
		fullPicID := versions[0].Tracks[2].ID
		for _, tc := range []struct {
			name   string
			device Device
		}{
			{"direct play", device},
			{"converted hls", Device{
				Delivery:  []string{"hls"},
				Video:     device.Video,
				Audio:     device.Audio,
				Subtitles: device.Subtitles,
			}},
		} {
			started, err := service.Start(ctx, who, Request{
				TitleID:                   title,
				Versions:                  versions,
				Device:                    tc.device,
				PreferredSubtitleLanguage: "eng",
			})
			if err != nil {
				t.Fatalf("%s: Start failed: %v", tc.name, err)
			}
			if started.SelectedSubtitleTrackID != fullPicID || subtitleDelivery(started, fullPicID) != "bitmap-cues" {
				t.Errorf("%s: selected %q (%s), want plain full picture %q (bitmap-cues)",
					tc.name, started.SelectedSubtitleTrackID, subtitleDelivery(started, fullPicID), fullPicID)
			}
		}
	})

	t.Run("unreadable text subtitle falls back to drawable picture subtitle", func(t *testing.T) {
		title, versions := seedFilm(t, pool, pic, engAudio,
			media.Track{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"},
			media.Track{Index: 3, Kind: "subtitle", Codec: "ass", Text: true, Language: "eng", Unreadable: true},
		)
		pgsID := versions[0].Tracks[1].ID
		for _, tc := range []struct {
			name         string
			device       Device
			wantDelivery string
		}{
			{"direct play", device, "bitmap-cues"},
			{"direct play supporting both SRT and PGS", Device{
				Delivery:  []string{"file", "hls"},
				File:      FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mp4": {"ass", "hdmv_pgs_subtitle"}}},
				Video:     device.Video,
				Audio:     device.Audio,
				Subtitles: device.Subtitles,
			}, "in-file"},
			{"converted hls", Device{
				Delivery:  []string{"hls"},
				Video:     device.Video,
				Audio:     device.Audio,
				Subtitles: device.Subtitles,
			}, "bitmap-cues"},
		} {
			started, err := service.Start(ctx, who, Request{
				TitleID:                   title,
				Versions:                  versions,
				Device:                    tc.device,
				PreferredSubtitleLanguage: "eng",
			})
			if err != nil {
				t.Fatalf("%s: Start failed: %v", tc.name, err)
			}
			if started.SelectedSubtitleTrackID != pgsID || subtitleDelivery(started, pgsID) != tc.wantDelivery {
				t.Errorf("%s: selected %q (%s), want fallback picture %q (%s)",
					tc.name, started.SelectedSubtitleTrackID, subtitleDelivery(started, pgsID), pgsID, tc.wantDelivery)
			}
		}
	})
}

// When WebVTT worker liveness fails on a readable text track that needs WebVTT,
// Play falls back to a drawable picture subtitle on the same version instead of
// clearing the hint and leaving the viewer without subtitles.
func TestWebVTTWorkerDownFallsBackToDrawablePictureSubtitle(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	service := explainService(pool)
	service.WorkerAlive = func(context.Context) (bool, error) { return false, nil }
	who := seedViewer(t, pool)

	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAudio := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	title, versions := seedFilm(t, pool, pic, engAudio,
		media.Track{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"},
		media.Track{Index: 3, Kind: "subtitle", Codec: "ass", Text: true, Language: "eng"},
	)
	pgsID := versions[0].Tracks[1].ID
	device := Device{
		Delivery:  []string{"file", "hls"},
		File:      FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{}},
		Video:     []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}, ExternalBitmap: []string{bitmapCuesPNG}},
	}
	started, err := service.Start(ctx, who, Request{
		TitleID:                   title,
		Versions:                  versions,
		Device:                    device,
		PreferredSubtitleLanguage: "eng",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if started.Delivery != "file" || started.SelectedSubtitleTrackID != pgsID || subtitleDelivery(started, pgsID) != "bitmap-cues" {
		t.Fatalf("got delivery=%q selected=%q subDelivery=%q, want file, %q, bitmap-cues",
			started.Delivery, started.SelectedSubtitleTrackID, subtitleDelivery(started, pgsID), pgsID)
	}
}

// preferredSubtitleLanguage turns on a drawable picture (bitmap-cue) subtitle
// on both Direct Play and capped slow-start HLS copies when the app declares
// bitmap-cues-png, reporting it in selectedSubtitleTrackId, and leaves it off
// when the app does not declare bitmap-cues-png.
func TestPreferredSubtitleLanguageTurnsOnBitmapCuesOnDirectPlayAndCappedSlowStartCopy(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	service := explainService(pool)
	who := seedViewer(t, pool)

	pic := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 24, LengthMs: seededLengthMs}
	engAudio := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	pgsSub := media.Track{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"}
	title, versions := seedFilm(t, pool, pic, engAudio, pgsSub)
	pgsID := versions[0].Tracks[1].ID

	cuesDevice := Device{
		Delivery:  []string{"file", "hls"},
		File:      FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mp4": {"subrip"}}},
		Video:     []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}, ExternalBitmap: []string{bitmapCuesPNG}},
	}
	noCuesDevice := cuesDevice
	noCuesDevice.Subtitles = LinkedSubtitles{ExternalText: []string{"webvtt"}}

	t.Run("direct play turns on bitmap cues when declared", func(t *testing.T) {
		started, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			Device:                    cuesDevice,
			PreferredSubtitleLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if started.Delivery != "file" || started.SelectedSubtitleTrackID != pgsID || subtitleDelivery(started, pgsID) != "bitmap-cues" {
			t.Fatalf("got delivery=%q selected=%q subDelivery=%q, want file, %q, bitmap-cues",
				started.Delivery, started.SelectedSubtitleTrackID, subtitleDelivery(started, pgsID), pgsID)
		}
	})

	t.Run("direct play leaves picture off when bitmap cues not declared", func(t *testing.T) {
		started, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			Device:                    noCuesDevice,
			PreferredSubtitleLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if started.SelectedSubtitleTrackID != "" {
			t.Fatalf("selected %q without bitmap-cue support, want empty", started.SelectedSubtitleTrackID)
		}
	})

	t.Run("capped slow-start HLS copy turns on bitmap cues when declared", func(t *testing.T) {
		// Huge init_bytes forces !startsPromptly while peak fits under MaxBitrate,
		// so keeps() switches the Direct Play file to an HLS copy.
		if _, err := pool.Exec(ctx, `UPDATE readings SET peak_bps = 8000000, video_peak_bps = 7000000, init_bytes = 20000000, peak_exact = true`); err != nil {
			t.Fatal(err)
		}
		started, err := service.Start(ctx, who, Request{
			TitleID:                   title,
			Versions:                  versions,
			Device:                    cuesDevice,
			MaxBitrate:                12_000_000,
			PreferredSubtitleLanguage: "eng",
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if started.Delivery != "hls" || started.Picture.FilmCodec != "" {
			t.Fatalf("got delivery=%q picture=%+v, want capped slow-start hls copy", started.Delivery, started.Picture)
		}
		if started.SelectedSubtitleTrackID != pgsID || subtitleDelivery(started, pgsID) != "bitmap-cues" {
			t.Fatalf("got selected=%q subDelivery=%q, want %q and bitmap-cues",
				started.SelectedSubtitleTrackID, subtitleDelivery(started, pgsID), pgsID)
		}
		var rawPlan []byte
		if err := pool.QueryRow(ctx, `SELECT plan FROM playbacks WHERE id = $1::uuid`, started.ID).Scan(&rawPlan); err != nil {
			t.Fatal(err)
		}
		var stored Plan
		if err := json.Unmarshal(rawPlan, &stored); err != nil {
			t.Fatal(err)
		}
		if stored.WebVTT != nil || stored.Bitmap[pgsID] != 2 {
			t.Fatalf("stored plan has webVTT=%v bitmap=%v, want nil and %s:2", stored.WebVTT, stored.Bitmap, pgsID)
		}
	})
}
