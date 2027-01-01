//go:build integration

package playback

import (
	"context"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/transcode"
)

// A Play with no explicit pick or hint selects the ready prepared rendition
// for the version's marked original audio track (and refreshes its keep).
func TestPreparedRenditionSelectsMarkedOriginalAudio(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	isDub, isOrig := false, true
	engDefault := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub}
	jpnOriginal := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Original: &isOrig}
	title, versions := seedFilm(t, pool, uhd, engDefault, jpnOriginal)
	version := versions[0]
	var jpnTrackID string
	for _, tr := range version.Tracks {
		if tr.Language == "jpn" {
			jpnTrackID = tr.ID
		}
	}
	if jpnTrackID == "" {
		t.Fatalf("missing Japanese track: %+v", version.Tracks)
	}
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, version.ID, copies[0].Reading.Picture, version.LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	// Only the Japanese original track has a ready prepared rendition.
	rendition, ok := transcode.PreparedSpecForAudio(version.ID, copies[0], length, measured, 2)
	if !ok {
		t.Fatal("PreparedSpecForAudio returned false for original track")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
		t.Fatal(err)
	}
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	service := explainService(pool)
	who := seedViewer(t, pool)
	started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: device})
	if err != nil {
		t.Fatalf("Play failed (should serve ready original-track prepared rendition with no worker): %v", err)
	}
	if started.Delivery != "hls" || started.SelectedAudioTrackID != jpnTrackID {
		t.Fatalf("started = {delivery:%q selectedAudio:%q}, want {hls, %q}", started.Delivery, started.SelectedAudioTrackID, jpnTrackID)
	}
	var refreshed int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND kept_at > now() - interval '1 minute'`, rendition.Hash()).Scan(&refreshed); err != nil {
		t.Fatal(err)
	}
	if refreshed != 1 {
		t.Fatalf("prepared rendition kept_at was not refreshed (count=%d)", refreshed)
	}
}

// When a location opts in to prepared renditions and none is whole yet, the
// on-demand prepared candidate selects the marked original audio track and
// announces it in selectedAudioTrackId.
func TestOnDemandPreparedRenditionSelectsMarkedOriginalAudio(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	isDub, isOrig := false, true
	engDefault := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, Original: &isDub}
	jpnOriginal := media.Track{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "jpn", Original: &isOrig}
	title, versions := seedFilm(t, pool, uhd, engDefault, jpnOriginal)
	var jpnTrackID string
	for _, tr := range versions[0].Tracks {
		if tr.Language == "jpn" {
			jpnTrackID = tr.ID
		}
	}
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	device := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	service := explainService(pool)
	service.Prepare = []string{copies[0].Location}
	who := seedViewer(t, pool)
	started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: device})
	if err != nil {
		t.Fatalf("on-demand Play failed: %v", err)
	}
	if started.Delivery != "hls" || started.SelectedAudioTrackID != jpnTrackID {
		t.Fatalf("started = {delivery:%q selectedAudio:%q}, want {hls, %q}", started.Delivery, started.SelectedAudioTrackID, jpnTrackID)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	wantSpec, ok := transcode.PreparedVideoSpec(versions[0].ID, copies[0], length, measured)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false")
	}
	if got := plannedSoundIndex(t, pool, started.ID, jpnTrackID); got != 2 {
		t.Errorf("sound AudioIndex = %d, want the marked original's 2", got)
	}
	var tracked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NULL`, wantSpec.Hash()).Scan(&tracked); err != nil {
		t.Fatal(err)
	}
	if tracked != 1 {
		t.Fatalf("expected an on-demand prepared picture row %s, got count=%d", wantSpec.Hash(), tracked)
	}
}
