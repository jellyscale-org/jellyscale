//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// seedReencodeOnlyVersion seeds a copy in an MKV container with no keyframe
// index so a device that plays MP4 files and HLS cannot play or copy it
// directly, leaving re-encoding as its only delivery way.
func seedReencodeOnlyVersion(t *testing.T, pool *pgxpool.Pool, item string, picture media.Picture, tracks ...media.Track) string {
	t.Helper()
	before := map[string]bool{}
	for _, id := range mustVersions(t, pool, item) {
		before[id] = true
	}
	seedVersion(t, pool, item, picture, tracks...)
	var added string
	for _, id := range mustVersions(t, pool, item) {
		if !before[id] {
			added = id
		}
	}
	if added == "" {
		t.Fatal("failed to locate newly seeded version")
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE readings SET container = 'mkv', keyframe_state = 'none', keyframes = '{}' WHERE id = $1::uuid`, added); err != nil {
		t.Fatal(err)
	}
	return added
}

func mustVersions(t *testing.T, pool *pgxpool.Pool, item string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT r.id::text FROM readings r JOIN media_sources m ON m.reading_id = r.id WHERE m.item_id = $1::uuid`, item)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func hdr4KClient() Device {
	device := renditionDevice(
		renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"),
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	device.File.Containers = []string{"mp4"}
	device.File.SubtitlesByContainer = map[string][]string{"mp4": {"subrip"}}
	device.Subtitles = LinkedSubtitles{ExternalText: []string{"webvtt"}}
	return device
}

func findVersionExplained(explained Explanation, versionID string) (VersionExplained, bool) {
	for _, v := range explained.Versions {
		if v.VersionID == versionID {
			return v, true
		}
	}
	return VersionExplained{}, false
}

// When an untouched lower-fidelity SDR copy and a materially higher-fidelity
// 4K HDR10 re-encode coexist, automatic Play picks the re-encode when capacity
// is sustainable and records the reason in both Simulate and stored explain.
// Explicit version and original-rendition picks still return the untouched copy.
func TestAutomaticPickChoosesMateriallyHigherFidelityReencodeOverUntouchedCopy(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, stereo)
	keptID := mustVersions(t, pool, title)[0]
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, stereo)
	versions := versionsOf(t, pool, title, 2)
	service := explainService(pool)
	who := seedViewer(t, pool)
	ctx := context.Background()
	req := Request{TitleID: title, Versions: versions, Device: hdr4KClient()}

	dry, err := service.Simulate(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Delivery == nil || dry.Delivery.VersionID != hdrID || dry.Delivery.Way != "live" || dry.Delivery.Picture.Shown != "hdr10" {
		t.Fatalf("Simulate chose %+v (refused %q); want live HDR10 version %s", dry.Delivery, dry.Refused, hdrID)
	}
	if dry.Delivery.Ranked != "higher-fidelity-reencode" {
		t.Errorf("Simulate delivery.ranked = %q, want higher-fidelity-reencode", dry.Delivery.Ranked)
	}
	if kept, ok := findVersionExplained(dry, keptID); !ok || kept.Below != "higher-fidelity-reencode" {
		t.Errorf("kept version explained = %+v (found %v), want below=higher-fidelity-reencode", kept, ok)
	}

	started, err := service.Start(ctx, who, req)
	if err != nil {
		t.Fatal(err)
	}
	if started.VersionID != hdrID || started.Picture.Shown != "hdr10" {
		t.Fatalf("Start chose version %s shown %q; want %s hdr10", started.VersionID, started.Picture.Shown, hdrID)
	}
	explained, _ := keptExplanation(t, pool, started.ID)
	if explained.Delivery == nil || explained.Delivery.Ranked != "higher-fidelity-reencode" {
		t.Errorf("stored explain delivery = %+v, want ranked=higher-fidelity-reencode", explained.Delivery)
	}

	// Explicit original rendition still picks the untouched copy unchanged.
	orig := originalRenditionID
	explicitOrig, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: hdr4KClient(), RenditionID: &orig})
	if err != nil {
		t.Fatal(err)
	}
	if explicitOrig.VersionID != keptID || explicitOrig.Delivery != "file" {
		t.Errorf("explicit original picked %s (%s), want untouched %s (file)", explicitOrig.VersionID, explicitOrig.Delivery, keptID)
	}

	// Explicit version pick still picks the untouched copy unchanged.
	explicitVer, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: hdr4KClient(), VersionID: keptID})
	if err != nil {
		t.Fatal(err)
	}
	if explicitVer.VersionID != keptID || explicitVer.Delivery != "file" {
		t.Errorf("explicit version picked %s (%s), want untouched %s (file)", explicitVer.VersionID, explicitVer.Delivery, keptID)
	}
}

// On an H.264-only SDR client (the permanent compatibility floor), a 4K HDR10
// version tone-mapped to 1080p SDR loses to an untouched 720p SDR copy (2.25x
// marginal) but beats an untouched 480p SDR copy (5.06x material).
func TestAutomaticPickPreservesH264SDRFloorAndMarginalVsMaterial(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	sdr720 := media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1280, Height: 720,
		BitDepth: 8, FrameRate: 24, LengthMs: seededLengthMs}
	sdr480 := media.Picture{Codec: "h264", Profile: "High", Level: 31, Width: 852, Height: 480,
		BitDepth: 8, FrameRate: 24, LengthMs: seededLengthMs}
	service := explainService(pool)
	ctx := context.Background()

	// Marginal: untouched 720p SDR vs re-encoded 1080p SDR (2.25x pixels).
	margTitle, _ := seedFilm(t, pool, sdr720, stereo)
	margKept := mustVersions(t, pool, margTitle)[0]
	margReenc := seedReencodeOnlyVersion(t, pool, margTitle, hdr4k, stereo)
	margGot, err := service.Simulate(ctx, Request{TitleID: margTitle, Versions: versionsOf(t, pool, margTitle, 2), Device: mp4Browser()})
	if err != nil {
		t.Fatal(err)
	}
	if margGot.Delivery == nil || margGot.Delivery.VersionID != margKept || margGot.Delivery.Way != "file" {
		t.Fatalf("marginal: chose %+v (refused %q); want untouched %s", margGot.Delivery, margGot.Refused, margKept)
	}
	if margGot.Delivery.Ranked != "marginal-fidelity" {
		t.Errorf("marginal: delivery.ranked = %q, want marginal-fidelity", margGot.Delivery.Ranked)
	}
	if other, ok := findVersionExplained(margGot, margReenc); !ok || other.Below != "marginal-fidelity" {
		t.Errorf("marginal: re-encode explained = %+v, want below=marginal-fidelity", other)
	}

	// Material: untouched 480p SDR vs re-encoded 1080p SDR (5.06x pixels).
	matTitle, _ := seedFilm(t, pool, sdr480, stereo)
	matKept := mustVersions(t, pool, matTitle)[0]
	matReenc := seedReencodeOnlyVersion(t, pool, matTitle, hdr4k, stereo)
	matGot, err := service.Simulate(ctx, Request{TitleID: matTitle, Versions: versionsOf(t, pool, matTitle, 2), Device: mp4Browser()})
	if err != nil {
		t.Fatal(err)
	}
	if matGot.Delivery == nil || matGot.Delivery.VersionID != matReenc || matGot.Delivery.Way != "live" || matGot.Delivery.Picture.Codec != "h264" || matGot.Delivery.Picture.Shown != "sdr" {
		t.Fatalf("material: chose %+v (refused %q); want live H.264 SDR %s", matGot.Delivery, matGot.Refused, matReenc)
	}
	if matGot.Delivery.Ranked != "higher-fidelity-reencode" {
		t.Errorf("material: delivery.ranked = %q, want higher-fidelity-reencode", matGot.Delivery.Ranked)
	}
	if other, ok := findVersionExplained(matGot, matKept); !ok || other.Below != "higher-fidelity-reencode" {
		t.Errorf("material: kept explained = %+v, want below=higher-fidelity-reencode", other)
	}
}

// When source bitrate proves the higher-resolution version is starved relative
// to the untouched copy, fidelity gain is uncertain and Play keeps the untouched
// copy with uncertain-fidelity in the explanation.
func TestAutomaticPickDefersToUntouchedWhenSourceQualityIsUncertain(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	good1080 := seededPicture
	good1080.BitRate = 25_000_000
	starved4kHDR := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, BitRate: 4_000_000, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, good1080, stereo)
	keptID := mustVersions(t, pool, title)[0]
	reencID := seedReencodeOnlyVersion(t, pool, title, starved4kHDR, stereo)
	versions := versionsOf(t, pool, title, 2)
	service := explainService(pool)

	got, err := service.Simulate(context.Background(), Request{TitleID: title, Versions: versions, Device: hdr4KClient()})
	if err != nil {
		t.Fatal(err)
	}
	if got.Delivery == nil || got.Delivery.VersionID != keptID || got.Delivery.Way != "file" {
		t.Fatalf("uncertain: chose %+v (refused %q); want untouched %s", got.Delivery, got.Refused, keptID)
	}
	if got.Delivery.Ranked != "uncertain-fidelity" {
		t.Errorf("uncertain: delivery.ranked = %q, want uncertain-fidelity", got.Delivery.Ranked)
	}
	if other, ok := findVersionExplained(got, reencID); !ok || other.Below != "uncertain-fidelity" {
		t.Errorf("uncertain: re-encode explained = %+v, want below=uncertain-fidelity", other)
	}
}

// When workers are busy (holding an existing playback) or absent, Play falls
// back cleanly to the untouched copy without harming existing playbacks and
// explains the fallback as unsustainable-reencode with the refusing cause.
func TestAutomaticPickFallsBackToUntouchedWhenCapacityCannotSustainReencode(t *testing.T) {
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}

	t.Run("no worker running", func(t *testing.T) {
		pool := ownPlaybackPool(t)
		title, _ := seedFilm(t, pool, seededPicture, stereo)
		keptID := mustVersions(t, pool, title)[0]
		hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, stereo)
		versions := versionsOf(t, pool, title, 2)
		got, err := explainService(pool).Simulate(context.Background(), Request{TitleID: title, Versions: versions, Device: hdr4KClient()})
		if err != nil {
			t.Fatal(err)
		}
		if got.Delivery == nil || got.Delivery.VersionID != keptID || got.Delivery.Way != "file" {
			t.Fatalf("no worker: chose %+v (refused %q); want untouched %s", got.Delivery, got.Refused, keptID)
		}
		if got.Delivery.Ranked != "unsustainable-reencode" {
			t.Errorf("no worker: delivery.ranked = %q, want unsustainable-reencode", got.Delivery.Ranked)
		}
		if other, ok := findVersionExplained(got, hdrID); !ok || other.Refused != CannotConvertNow || other.Cause != "no_worker" {
			t.Errorf("no worker: HDR version explained = %+v, want refused cannot-convert-now cause no_worker", other)
		}
	})

	t.Run("worker busy with existing playback", func(t *testing.T) {
		pool := ownPlaybackPool(t)
		seedWorker(t, pool)
		ctx := context.Background()
		// Existing job consumes the worker's cores so a new 4K HDR re-encode would overcommit it.
		if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET cores = 64, slots = 1, memory_budget = 1099511627776, scratch_budget = 1099511627776`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, worker, lease_expires_at, start_segment, next_segment, output_version, state, cost, memory, scratch)
			VALUES ('existing-job', '{}', 'existing-owner', 'worker-1', now() + interval '1 minute', 0, 1, $1, 'running', 63, 1, 1)`, spec.OutputVersion); err != nil {
			t.Fatal(err)
		}
		title, _ := seedFilm(t, pool, seededPicture, stereo)
		keptID := mustVersions(t, pool, title)[0]
		hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, stereo)
		versions := versionsOf(t, pool, title, 2)
		service := explainService(pool)
		who := seedViewer(t, pool)

		started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: hdr4KClient()})
		if err != nil {
			t.Fatal(err)
		}
		if started.VersionID != keptID || started.Delivery != "file" {
			t.Fatalf("busy worker: started %s (%s), want untouched %s (file)", started.VersionID, started.Delivery, keptID)
		}
		explained, _ := keptExplanation(t, pool, started.ID)
		if explained.Delivery == nil || explained.Delivery.Ranked != "unsustainable-reencode" {
			t.Errorf("busy worker: delivery = %+v, want ranked=unsustainable-reencode", explained.Delivery)
		}
		if other, ok := findVersionExplained(explained, hdrID); !ok || other.Refused != MachinesBusy || other.Cause != "workers_busy" {
			t.Errorf("busy worker: HDR version explained = %+v, want refused machines-busy cause workers_busy", other)
		}
		// Existing playback job is untouched.
		var state string
		if err := pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE spec_hash = 'existing-job'`).Scan(&state); err != nil || state != "running" {
			t.Errorf("existing job state = %q (%v), want running", state, err)
		}
	})
}

// When workers cannot hold 4K/1440p HDR10 but can sustain 1080p HDR10,
// automatic Play steps down to 1080p HDR10 and still beats an untouched 1080p SDR copy.
func TestAutomaticPickStepsDownBeforeFallingBackToUntouched(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	if _, err := pool.Exec(context.Background(), "UPDATE transcode_nodes SET cores = 8"); err != nil {
		t.Fatal(err)
	}
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, stereo)
	keptID := mustVersions(t, pool, title)[0]
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, stereo)
	versions := versionsOf(t, pool, title, 2)
	got, err := explainService(pool).Simulate(context.Background(), Request{TitleID: title, Versions: versions, Device: hdr4KClient()})
	if err != nil {
		t.Fatal(err)
	}
	if got.Delivery == nil || got.Delivery.VersionID != hdrID || got.Delivery.Picture.Width != 1920 || got.Delivery.Picture.Shown != "hdr10" {
		t.Fatalf("step-down: chose %+v (refused %q); want 1080p HDR10 %s", got.Delivery, got.Refused, hdrID)
	}
	if got.Delivery.Ranked != "higher-fidelity-reencode" {
		t.Errorf("step-down: delivery.ranked = %q, want higher-fidelity-reencode", got.Delivery.Ranked)
	}
	if kept, ok := findVersionExplained(got, keptID); !ok || kept.Below != "higher-fidelity-reencode" {
		t.Errorf("step-down: kept explained = %+v, want below=higher-fidelity-reencode", kept)
	}
}

// When worker cores are too low to hold 4K/1440p/1080p HDR10 and
// advanceFallback steps down to 1080p SDR, the untouched 1080p SDR copy wins
// and the explanation still records unsustainable-reencode (never kept-picture).
func TestAutomaticPickPreservesUnsustainableReencodeAfterStepDown(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "UPDATE transcode_nodes SET cores = 3"); err != nil {
		t.Fatal(err)
	}
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, stereo)
	keptID := mustVersions(t, pool, title)[0]
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, stereo)
	versions := versionsOf(t, pool, title, 2)
	service := explainService(pool)
	who := seedViewer(t, pool)

	started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: hdr4KClient()})
	if err != nil {
		t.Fatal(err)
	}
	if started.VersionID != keptID || started.Delivery != "file" {
		t.Fatalf("step-down to SDR: started %s (%s), want untouched %s (file)", started.VersionID, started.Delivery, keptID)
	}
	explained, _ := keptExplanation(t, pool, started.ID)
	if explained.Delivery == nil || explained.Delivery.Ranked != "unsustainable-reencode" {
		t.Errorf("step-down to SDR: delivery = %+v, want ranked=unsustainable-reencode", explained.Delivery)
	}
	if other, ok := findVersionExplained(explained, hdrID); !ok || other.Below != "unsustainable-reencode" {
		t.Errorf("step-down to SDR: HDR version explained = %+v, want below=unsustainable-reencode", other)
	}
}

// preferredAudioLanguage and preferredSubtitleLanguage are honored when
// automatic Play upgrades an untouched file to a 4K HDR10 re-encode.
func TestAutomaticUpgradeHonorsPreferredLanguageHints(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	engAudio := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	jpnAudio := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn"}
	jpnSub := media.Track{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "jpn"}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, engAudio, jpnAudio)
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, engAudio, jpnAudio, jpnSub)
	versions := versionsOf(t, pool, title, 2)
	var wantAudio, wantSub string
	for _, v := range versions {
		if v.ID != hdrID {
			continue
		}
		for _, tr := range v.Tracks {
			if tr.Kind == "audio" && tr.Language == "jpn" {
				wantAudio = tr.ID
			}
			if tr.Kind == "subtitle" && tr.Language == "jpn" {
				wantSub = tr.ID
			}
		}
	}
	if wantAudio == "" || wantSub == "" {
		t.Fatalf("missing jpn tracks on HDR version: %+v", versions)
	}
	service := explainService(pool)
	service.WorkerAlive = func(context.Context) (bool, error) { return true, nil }
	who := seedViewer(t, pool)

	started, err := service.Start(ctx, who, Request{
		TitleID: title, Versions: versions, Device: hdr4KClient(),
		PreferredAudioLanguage: "jpn", PreferredSubtitleLanguage: "jpn",
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.VersionID != hdrID || started.Picture.Shown != "hdr10" {
		t.Fatalf("upgrade with hints: chose %s (%s), want HDR10 %s", started.VersionID, started.Picture.Shown, hdrID)
	}
	if started.SelectedAudioTrackID != wantAudio {
		t.Errorf("selected audio = %q, want jpn track %q", started.SelectedAudioTrackID, wantAudio)
	}
	if started.SelectedSubtitleTrackID != wantSub {
		t.Errorf("selected subtitle = %q, want jpn track %q", started.SelectedSubtitleTrackID, wantSub)
	}
	var gotWebVTT bool
	for _, sub := range started.Subtitles {
		if sub.TrackID == wantSub && sub.Delivery == "webvtt" {
			gotWebVTT = true
		}
	}
	if !gotWebVTT {
		t.Errorf("hinted subtitle %q was not offered as webvtt: %+v", wantSub, started.Subtitles)
	}
}

// Explicit renditionId with preferredAudioLanguage selects and muxes the same
// audio track in the stored plan (never reporting jpn while muxing eng).
func TestExplicitRenditionHonorsPreferredAudioLanguageInMuxedStream(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	engAudio := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	jpnAudio := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn"}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, versions := seedFilm(t, pool, hdr4k, engAudio, jpnAudio)
	var wantAudio string
	for _, tr := range versions[0].Tracks {
		if tr.Kind == "audio" && tr.Language == "jpn" {
			wantAudio = tr.ID
		}
	}
	if wantAudio == "" {
		t.Fatalf("missing jpn track: %+v", versions[0].Tracks)
	}
	rendID := "re-encoded-hevc-hdr10-1920x1080"
	service := explainService(pool)
	who := seedViewer(t, pool)

	started, err := service.Start(ctx, who, Request{
		TitleID: title, Versions: versions, VersionID: versions[0].ID,
		RenditionID: &rendID, Device: hdr4KClient(),
		PreferredAudioLanguage: "jpn",
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.SelectedAudioTrackID != wantAudio {
		t.Fatalf("selected audio = %q, want jpn track %q", started.SelectedAudioTrackID, wantAudio)
	}
	if got := plannedSoundIndex(t, pool, started.ID, wantAudio); got != jpnAudio.Index {
		t.Errorf("sound AudioIndex = %d, want jpn stream index %d", got, jpnAudio.Index)
	}
}

// Optional automatic upgrades are skipped with preserves-language when the
// untouched copy honors preferredAudioLanguage or preferredSubtitleLanguage and
// the re-encode candidate lacks a matching track; explicit versionId still wins.
func TestAutomaticUpgradePreservesPreferredLanguage(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	engAudio := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	jpnAudio := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn"}
	jpnSub := media.Track{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "jpn"}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, engAudio, jpnAudio, jpnSub)
	keptID := mustVersions(t, pool, title)[0]
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, engAudio)
	versions := versionsOf(t, pool, title, 2)
	service := explainService(pool)
	service.WorkerAlive = func(context.Context) (bool, error) { return true, nil }
	who := seedViewer(t, pool)
	device := hdr4KClient()
	device.File.SubtitlesByContainer = map[string][]string{"mp4": {"subrip"}}

	t.Run("audio hint kept on untouched copy", func(t *testing.T) {
		started, err := service.Start(ctx, who, Request{
			TitleID: title, Versions: versions, Device: device, PreferredAudioLanguage: "jpn",
		})
		if err != nil {
			t.Fatal(err)
		}
		if started.VersionID != keptID || started.Delivery != "file" {
			t.Fatalf("chose %s (%s), want untouched %s (file)", started.VersionID, started.Delivery, keptID)
		}
		explained, _ := keptExplanation(t, pool, started.ID)
		if explained.Delivery == nil || explained.Delivery.Ranked != "preserves-language" {
			t.Errorf("delivery = %+v, want ranked=preserves-language", explained.Delivery)
		}
		if other, ok := findVersionExplained(explained, hdrID); !ok || other.Below != "preserves-language" {
			t.Errorf("HDR explained = %+v, want below=preserves-language", other)
		}
	})

	t.Run("subtitle hint kept on untouched copy", func(t *testing.T) {
		started, err := service.Start(ctx, who, Request{
			TitleID: title, Versions: versions, Device: device, PreferredSubtitleLanguage: "jpn",
		})
		if err != nil {
			t.Fatal(err)
		}
		if started.VersionID != keptID || started.Delivery != "file" {
			t.Fatalf("chose %s (%s), want untouched %s (file)", started.VersionID, started.Delivery, keptID)
		}
		explained, _ := keptExplanation(t, pool, started.ID)
		if explained.Delivery == nil || explained.Delivery.Ranked != "preserves-language" {
			t.Errorf("delivery = %+v, want ranked=preserves-language", explained.Delivery)
		}
		if other, ok := findVersionExplained(explained, hdrID); !ok || other.Below != "preserves-language" {
			t.Errorf("HDR explained = %+v, want below=preserves-language", other)
		}
	})

	t.Run("explicit version still plays HDR without jpn", func(t *testing.T) {
		started, err := service.Start(ctx, who, Request{
			TitleID: title, Versions: versions, VersionID: hdrID, Device: device, PreferredAudioLanguage: "jpn",
		})
		if err != nil {
			t.Fatal(err)
		}
		if started.VersionID != hdrID || started.Picture.Shown != "hdr10" {
			t.Errorf("explicit version chose %s (%s), want HDR10 %s", started.VersionID, started.Picture.Shown, hdrID)
		}
	})
}

// When capacity refuses an HDR10 re-encode and advancePreparedReady falls back
// to a ready whole prepared 1080p SDR rendition that loses to an untouched 1080p
// SDR copy, the explanation still records unsustainable-reencode.
func TestAutomaticPickPreservesUnsustainableReencodeOnPreparedSDRFallback(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "UPDATE transcode_nodes SET slots = 1, cores = 64"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, worker, lease_expires_at, start_segment, next_segment, output_version, state, cost, memory, scratch)
		VALUES ('busy-job', '{}', 'busy-owner', 'worker-1', now() + interval '1 minute', 0, 1, $1, 'running', 63, 1, 1)`, spec.OutputVersion); err != nil {
		t.Fatal(err)
	}
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	// Under 4K: a 4K film takes its ready copy without weighing a live re-encode at all.
	hdr1440 := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 2560, Height: 1440,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, stereo)
	keptID := mustVersions(t, pool, title)[0]
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr1440, stereo)
	versions := versionsOf(t, pool, title, 2)
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil {
		t.Fatal(err)
	}
	var hdrCopy collection.Copy
	var hdrVer collection.Version
	for _, c := range copies {
		if c.VersionID == hdrID {
			hdrCopy = c
		}
	}
	for _, v := range versions {
		if v.ID == hdrID {
			hdrVer = v
		}
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, hdrID, hdrCopy.Reading.Picture, hdrVer.LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	preparedSDR, ok := transcode.PreparedSpec(hdrID, hdrCopy, length, measured)
	if !ok {
		t.Fatal("missing prepared SDR spec for HDR version")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, 1, 1, now(), now())`, preparedSDR.Hash()); err != nil {
		t.Fatal(err)
	}
	service := explainService(pool)
	who := seedViewer(t, pool)

	started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: hdr4KClient()})
	if err != nil {
		t.Fatal(err)
	}
	if started.VersionID != keptID || started.Delivery != "file" {
		t.Fatalf("chose %s (%s), want untouched %s (file)", started.VersionID, started.Delivery, keptID)
	}
	explained, _ := keptExplanation(t, pool, started.ID)
	if explained.Delivery == nil || explained.Delivery.Ranked != "unsustainable-reencode" {
		t.Errorf("delivery = %+v, want ranked=unsustainable-reencode", explained.Delivery)
	}
	if other, ok := findVersionExplained(explained, hdrID); !ok || other.Below != "unsustainable-reencode" {
		t.Errorf("HDR explained = %+v, want below=unsustainable-reencode", other)
	}
}

// When a hinted audio track cannot be played over HLS after conversion, Play
// retries without the audio hint instead of refusing TrackUnavailable.
func TestSoftAudioHintRetriesWithoutHintWhenUnplayableOverHLS(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	engAudio := media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, BitRate: 640000, Language: "eng", Default: true}
	jpnAudio := media.Track{Index: 2, Kind: "audio", Codec: "dts", Channels: 6, SampleRate: 48000, Language: "jpn"}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, versions := seedFilm(t, pool, hdr4k, engAudio, jpnAudio)
	if _, err := pool.Exec(ctx, `UPDATE readings SET container = 'mkv', keyframe_state = 'none', keyframes = '{}' WHERE id = $1::uuid`, versions[0].ID); err != nil {
		t.Fatal(err)
	}
	// Device declares E-AC-3 5.1 only over HLS (no AAC): default eng copies
	// cleanly, while hinted jpn (DTS) converts to stereo AAC which HLS rejects.
	device := hdr4KClient()
	device.HLS = &HLSCapability{
		Video: device.Video,
		Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)

	t.Run("automatic play retries default without hint", func(t *testing.T) {
		started, err := service.Start(ctx, who, Request{
			TitleID: title, Versions: versions, Device: device, PreferredAudioLanguage: "jpn",
		})
		if err != nil {
			t.Fatalf("Play refused a soft audio hint instead of retrying default: %v", err)
		}
		if started.VersionID != versions[0].ID || started.Delivery != "hls" {
			t.Fatalf("got %s (%s), want %s (hls)", started.VersionID, started.Delivery, versions[0].ID)
		}
		if started.SelectedAudioTrackID != "" {
			t.Errorf("unplayable jpn hint remained selected: %q", started.SelectedAudioTrackID)
		}
		var audioIndex int
		if err := pool.QueryRow(ctx, `SELECT (plan->'streams'->'p'->'spec'->>'AudioIndex')::int FROM playbacks WHERE id = $1::uuid`, started.ID).Scan(&audioIndex); err != nil {
			t.Fatal(err)
		}
		if audioIndex != engAudio.Index {
			t.Errorf("muxed AudioIndex = %d, want default eng index %d", audioIndex, engAudio.Index)
		}
	})

	t.Run("automatic retry clears hintAudio so untouched lacking jpn does not skip upgrade", func(t *testing.T) {
		// Copy candidate with untouched 1080p SDR lacking jpn must not be beaten
		// by preserves-language when HDR's jpn hint failed conversion and fell back.
		subTitle, _ := seedFilm(t, pool, seededPicture, engAudio)
		hdrID := seedReencodeOnlyVersion(t, pool, subTitle, hdr4k, engAudio, jpnAudio)
		subVersions := versionsOf(t, pool, subTitle, 2)
		copies, _, err := collection.Copies(ctx, pool, subTitle)
		if err != nil {
			t.Fatal(err)
		}
		all, err := service.candidates(ctx, who, Request{
			TitleID: subTitle, Versions: subVersions, Device: device, PreferredAudioLanguage: "jpn",
		}, copies, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, each := range all {
			if each.version.ID == hdrID && each.hintAudio {
				t.Errorf("automatic retry left hintAudio=true on %s after falling back to default audio", hdrID)
			}
		}
	})

	t.Run("explicit rendition retries default without hint", func(t *testing.T) {
		rendID := "re-encoded-hevc-hdr10-1920x1080"
		started, err := service.Start(ctx, who, Request{
			TitleID: title, Versions: versions, VersionID: versions[0].ID,
			RenditionID: &rendID, Device: device, PreferredAudioLanguage: "jpn",
		})
		if err != nil {
			t.Fatalf("explicit rendition refused soft audio hint: %v", err)
		}
		if started.SelectedAudioTrackID != "" {
			t.Errorf("explicit rendition kept unplayable jpn hint selected: %q", started.SelectedAudioTrackID)
		}
		var audioIndex int
		if err := pool.QueryRow(ctx, `SELECT (plan->'streams'->'p'->'spec'->>'AudioIndex')::int FROM playbacks WHERE id = $1::uuid`, started.ID).Scan(&audioIndex); err != nil {
			t.Fatal(err)
		}
		if audioIndex != engAudio.Index {
			t.Errorf("explicit rendition muxed AudioIndex = %d, want default eng index %d", audioIndex, engAudio.Index)
		}
	})
}

// A default-audio-only player (file.choosesAudio == false) whose untouched copy
// defaults to preferredAudioLanguage keeps the untouched copy (preserves-language)
// rather than upgrading to a 4K HDR10 re-encode with only another language; with
// no hint it still upgrades.
func TestDefaultAudioOnlyPlayerPreservesPreferredLanguageOnUntouchedCopy(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	jpnDefault := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Default: true}
	engDefault := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, jpnDefault)
	keptID := mustVersions(t, pool, title)[0]
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, engDefault)
	versions := versionsOf(t, pool, title, 2)
	device := hdr4KClient()
	device.File.ChoosesAudio = false
	service := explainService(pool)
	who := seedViewer(t, pool)

	started, err := service.Start(ctx, who, Request{
		TitleID: title, Versions: versions, Device: device, PreferredAudioLanguage: "jpn",
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.VersionID != keptID || started.Delivery != "file" {
		t.Fatalf("with hint: chose %s (%s), want untouched %s (file)", started.VersionID, started.Delivery, keptID)
	}
	if started.SelectedAudioTrackID != versions[0].Tracks[0].ID {
		t.Errorf("default-audio-only player matching hint should report default selectedAudioTrackId %q, got %q", versions[0].Tracks[0].ID, started.SelectedAudioTrackID)
	}
	explained, _ := keptExplanation(t, pool, started.ID)
	if explained.Delivery == nil || explained.Delivery.Ranked != "preserves-language" {
		t.Errorf("with hint: delivery = %+v, want ranked=preserves-language", explained.Delivery)
	}
	if other, ok := findVersionExplained(explained, hdrID); !ok || other.Below != "preserves-language" {
		t.Errorf("with hint: HDR explained = %+v, want below=preserves-language", other)
	}

	upgraded, err := service.Start(ctx, who, Request{
		TitleID: title, Versions: versions, Device: device,
	})
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.VersionID != hdrID || upgraded.Picture.Shown != "hdr10" {
		t.Errorf("without hint: chose %s (%s), want upgraded HDR10 %s", upgraded.VersionID, upgraded.Picture.Shown, hdrID)
	}
}

// A hinted WebVTT subtitle with no live worker leaves the subtitle unmet and
// starts the file playback instead of refusing CannotConvertNow.
func TestWebVTTHintedSubtitleWithoutWorkerStartsWithoutRefusing(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	jpnSub := media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "jpn"}
	title, versions := seedFilm(t, pool, seededPicture, stereo, jpnSub)
	device := mp4Browser()
	device.File.SubtitlesByContainer = map[string][]string{} // force WebVTT for subtitle
	service := explainService(pool)
	service.WorkerAlive = func(context.Context) (bool, error) { return false, nil }
	who := seedViewer(t, pool)

	started, err := service.Start(ctx, who, Request{
		TitleID: title, Versions: versions, Device: device, PreferredSubtitleLanguage: "jpn",
	})
	if err != nil {
		t.Fatalf("Play refused WebVTT subtitle hint without worker: %v", err)
	}
	if started.VersionID != versions[0].ID || started.Delivery != "file" {
		t.Fatalf("got %s (%s), want %s (file)", started.VersionID, started.Delivery, versions[0].ID)
	}
	if started.SelectedSubtitleTrackID != "" {
		t.Errorf("unmet WebVTT hint remained selected: %q", started.SelectedSubtitleTrackID)
	}
	for _, sub := range started.Subtitles {
		if sub.Delivery == "webvtt" {
			t.Errorf("unmet WebVTT hint still offered webvtt: %+v", sub)
		}
	}
}

// A 5.1-capable device keeps untouched 5.1 E-AC-3 rather than upgrading to
// a 4K HDR10 re-encode whose audio is downgraded to stereo AAC, while a
// stereo-only device still takes the 4K HDR10 upgrade.
func TestAutomaticPickPreservesReproducibleAudio(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	eac351 := media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true}
	aac2 := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, eac351)
	keptID := mustVersions(t, pool, title)[0]
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, aac2)
	versions := versionsOf(t, pool, title, 2)
	service := explainService(pool)

	// 5.1-capable device skips the 4K HDR10 upgrade because it drops 5.1 -> stereo AAC.
	surround := hdr4KClient()
	surround.Audio = []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}
	gotSurround, err := service.Simulate(ctx, Request{TitleID: title, Versions: versions, Device: surround})
	if err != nil {
		t.Fatal(err)
	}
	if gotSurround.Delivery == nil || gotSurround.Delivery.VersionID != keptID || gotSurround.Delivery.Way != "file" {
		t.Fatalf("5.1 device: chose %+v (refused %q); want untouched %s", gotSurround.Delivery, gotSurround.Refused, keptID)
	}
	if gotSurround.Delivery.Ranked != "preserves-audio" {
		t.Errorf("5.1 device: delivery.ranked = %q, want preserves-audio", gotSurround.Delivery.Ranked)
	}
	if other, ok := findVersionExplained(gotSurround, hdrID); !ok || other.Below != "preserves-audio" {
		t.Errorf("5.1 device: HDR explained = %+v, want below=preserves-audio", other)
	}

	// Stereo-only device cannot reproduce 5.1 directly, so it still upgrades to 4K HDR10.
	gotStereo, err := service.Simulate(ctx, Request{TitleID: title, Versions: versions, Device: hdr4KClient()})
	if err != nil {
		t.Fatal(err)
	}
	if gotStereo.Delivery == nil || gotStereo.Delivery.VersionID != hdrID || gotStereo.Delivery.Picture.Shown != "hdr10" {
		t.Fatalf("stereo device: chose %+v (refused %q); want 4K HDR10 %s", gotStereo.Delivery, gotStereo.Refused, hdrID)
	}
	if gotStereo.Delivery.Ranked != "higher-fidelity-reencode" {
		t.Errorf("stereo device: delivery.ranked = %q, want higher-fidelity-reencode", gotStereo.Delivery.Ranked)
	}
}

// When a direct file can start immediately, Play does not wait on joining
// worker capacity just to attempt an optional fidelity upgrade.
func TestAutomaticPickDoesNotWaitOnJoiningCapacityForOptionalUpgrade(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "UPDATE transcode_nodes SET slots = 0, cores = 0, locked = false"); err != nil {
		t.Fatal(err)
	}
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	hdr4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, _ := seedFilm(t, pool, seededPicture, stereo)
	keptID := mustVersions(t, pool, title)[0]
	hdrID := seedReencodeOnlyVersion(t, pool, title, hdr4k, stereo)
	versions := versionsOf(t, pool, title, 2)

	// JoinTicks never fires: if Play waited on joining capacity, Start would hang
	// until the test context expires.
	neverTick := make(chan time.Time)
	service := explainService(pool)
	service.JoinWait = 10 * time.Second
	service.JoinTicks = neverTick
	boundedCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	who := seedViewer(t, pool)

	started, err := service.Start(boundedCtx, who, Request{TitleID: title, Versions: versions, Device: hdr4KClient()})
	if err != nil {
		t.Fatalf("Start waited on joining capacity instead of falling back immediately: %v", err)
	}
	if started.VersionID != keptID || started.Delivery != "file" {
		t.Fatalf("joining worker: started %s (%s), want untouched %s (file)", started.VersionID, started.Delivery, keptID)
	}
	explained, _ := keptExplanation(t, pool, started.ID)
	if explained.Delivery == nil || explained.Delivery.Ranked != "unsustainable-reencode" {
		t.Errorf("joining worker: delivery = %+v, want ranked=unsustainable-reencode", explained.Delivery)
	}
	if other, ok := findVersionExplained(explained, hdrID); !ok || other.Refused != MachinesBusy || other.Cause != "capacity_joining" {
		t.Errorf("joining worker: HDR explained = %+v, want refused machines-busy cause capacity_joining", other)
	}
}

// plannedSoundIndex is the film's stream the playback's separate sound is made
// from: the given track's, or the default one's.
func plannedSoundIndex(t *testing.T, pool *pgxpool.Pool, playbackID, trackID string) int {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(t.Context(), `SELECT plan FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	member, ok := findPlanAudioMember(plan, trackID, "")
	if !ok {
		member, ok = defaultPlanAudioMember(plan)
	}
	if !ok {
		t.Fatalf("the playback has no separate sound: %s", raw)
	}
	return plan.Streams[member.Stream].Spec.AudioIndex
}
