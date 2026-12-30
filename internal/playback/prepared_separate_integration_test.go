//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

func sepAACDevice() Device {
	return Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}},
	}
}

func sepSurroundDevice() Device {
	return Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}},
		HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}},
	}
}

func combinedAACDevice() Device {
	return Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
}

func readPlanFor(t *testing.T, pool *pgxpool.Pool, playbackID string) Plan {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT plan FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	return plan
}

func countSQL(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A separate-audio client reuses a single ready prepared video-only 1080p SDR
// rendition across default stereo AAC, an alternate language pick, and surround
// E-AC-3 playback without queueing any video transcode job.
func TestPreparedSeparateVideoReusedAcrossAudioTracks(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	eng := media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, BitRate: 640_000, Language: "eng", Default: true, StartTicks: &zero}
	fra := media.Track{Index: 2, Kind: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, BitRate: 640_000, Language: "fra", StartTicks: &zero}
	title, versions := seedFilm(t, pool, uhd, eng, fra)
	version := versions[0]
	var fraID string
	for _, tr := range version.Tracks {
		if tr.Language == "fra" {
			fraID = tr.ID
		}
	}
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, version.ID, copies[0].Reading.Picture, version.LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	videoRend, ok := transcode.PreparedVideoSpec(version.ID, copies[0], length, measured)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false")
	}
	audioRend, ok := transcode.PreparedAudioSpecForTrack(version.ID, copies[0], length, measured, 1)
	if !ok {
		t.Fatal("PreparedAudioSpecForTrack returned false")
	}
	segs := spec.EncodedLayout(length).Count()
	for _, h := range []string{videoRend.Hash(), audioRend.Hash()} {
		if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, 's', 0, $2, $2, now(), now() - interval '20 days')`, h, segs); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Default stereo AAC client with NO worker at all: zero jobs, both video and audio reused from prepared_renditions.
	service := explainService(pool)
	who := seedViewer(t, pool)
	s1, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("default separate prepared Play failed with no worker: %v", err)
	}
	p1 := readPlanFor(t, pool, s1.ID)
	if !p1.SeparateAudio || p1.Streams[videoStream].Hash != videoRend.Hash() || !p1.Streams[videoStream].Spec.Prepared {
		t.Fatalf("plan1 video = %+v, want prepared video-only %s", p1.Streams[videoStream], videoRend.Hash())
	}
	if refreshed := countSQL(t, pool, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = ANY($1) AND kept_at > now() - interval '1 minute'`, []string{videoRend.Hash(), audioRend.Hash()}); refreshed != 2 {
		t.Fatalf("kept_at refreshed rows = %d, want 2", refreshed)
	}
	if jobs := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Fatalf("expected 0 jobs for prepared video+audio Play, got %d", jobs)
	}

	// 2. Alternate audio track (French) with a worker: reuses the exact same prepared video hash, queues only kind='audio'.
	seedWorker(t, pool)
	service.Making = &transcode.Jobs{Pool: pool}
	s2, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, AudioTrackID: &fraID, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("alternate audio separate prepared Play failed: %v", err)
	}
	if s2.SelectedAudioTrackID != fraID {
		t.Fatalf("selectedAudioTrackId = %q, want %q", s2.SelectedAudioTrackID, fraID)
	}
	p2 := readPlanFor(t, pool, s2.ID)
	if !p2.SeparateAudio || p2.Streams[videoStream].Hash != videoRend.Hash() {
		t.Fatalf("alternate track did not reuse prepared video %s: got %+v", videoRend.Hash(), p2.Streams[videoStream])
	}
	if videoJobs := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed'`); videoJobs != 0 {
		t.Fatalf("alternate audio track queued %d video/muxed jobs, want 0", videoJobs)
	}
	if audioJobs := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'audio'`); audioJobs != 1 {
		t.Fatalf("alternate audio track queued %d audio jobs, want 1", audioJobs)
	}

	// 3. Surround E-AC-3 + AAC client: reuses the exact same prepared video hash and keeps E-AC-3 5.1 directly.
	s3, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepSurroundDevice()})
	if err != nil {
		t.Fatalf("surround separate prepared Play failed: %v", err)
	}
	p3 := readPlanFor(t, pool, s3.ID)
	if !p3.SeparateAudio || p3.Streams[videoStream].Hash != videoRend.Hash() {
		t.Fatalf("surround client did not reuse prepared video %s: got %+v", videoRend.Hash(), p3.Streams[videoStream])
	}
	if s3.Sound.Sent != "as-it-is" || s3.Sound.Codec != "eac3" || s3.Sound.Channels != 6 {
		t.Fatalf("surround client sound = %+v, want as-it-is eac3 6ch", s3.Sound)
	}
	if videoJobs := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed'`); videoJobs != 0 {
		t.Fatalf("surround client queued %d video/muxed jobs, want 0", videoJobs)
	}
}

// Legacy combined prepared renditions remain playable for both separate-audio
// and combined-only clients without invalidation, while a combined-only client
// never receives a video-only rendition.
func TestPreparedLegacyCombinedStillServesAndCombinedClientGetsCombined(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	eng := media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
	title, versions := seedFilm(t, pool, uhd, eng)
	version := versions[0]
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, version.ID, copies[0].Reading.Picture, version.LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	legacy, ok := transcode.PreparedSpecForAudio(version.ID, copies[0], length, measured, 1)
	if !ok {
		t.Fatal("PreparedSpecForAudio returned false")
	}
	segs := spec.EncodedLayout(length).Count()
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, $2, $2, now(), now() - interval '20 days')`, legacy.Hash(), segs); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	who := seedViewer(t, pool)
	sSep, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("separate-audio client failed to play legacy combined prepared rendition: %v", err)
	}
	pSep := readPlanFor(t, pool, sSep.ID)
	if pSep.SeparateAudio || pSep.Streams[pictureStream].Hash != legacy.Hash() {
		t.Fatalf("expected legacy combined stream %s, got separate=%v stream=%+v", legacy.Hash(), pSep.SeparateAudio, pSep.Streams[pictureStream])
	}
	if jobs := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Fatalf("legacy combined playback queued %d jobs, want 0", jobs)
	}

	// Remove legacy combined and seed only separate video: combined-only client must get combined delivery.
	if _, err := pool.Exec(ctx, `DELETE FROM prepared_renditions WHERE spec_hash = $1`, legacy.Hash()); err != nil {
		t.Fatal(err)
	}
	videoRend, _ := transcode.PreparedVideoSpec(version.ID, copies[0], length, measured)
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, $2, $2, now(), now())`, videoRend.Hash(), segs); err != nil {
		t.Fatal(err)
	}
	seedWorker(t, pool)
	service.Making = &transcode.Jobs{Pool: pool}
	sComb, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: combinedAACDevice()})
	if err != nil {
		t.Fatalf("combined-only client failed when only separate video prepared: %v", err)
	}
	pComb := readPlanFor(t, pool, sComb.ID)
	if pComb.SeparateAudio || pComb.Streams[pictureStream].Spec.AudioIndex < 0 {
		t.Fatalf("combined-only client got separate or video-only plan: %+v", pComb)
	}
}

// A ready prepared 1080p SDR separate video-only rendition never lowers fidelity
// when Direct Play or a live 4K HDR keep is safe for the viewer's device.
func TestPreparedSeparateVideoRespectsHigherFidelity(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	eng := media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
	title, versions := seedFilm(t, pool, uhd, eng)
	version := versions[0]
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, version.ID, copies[0].Reading.Picture, version.LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	videoRend, _ := transcode.PreparedVideoSpec(version.ID, copies[0], length, measured)
	segs := spec.EncodedLayout(length).Count()
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, $2, $2, now(), now())`, videoRend.Hash(), segs); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	who := seedViewer(t, pool)
	directDev := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mkv", "mp4"}, ChoosesAudio: true},
		Video:    []VideoCapability{{Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153, MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"hdr10", "sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}},
	}
	sDirect, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: directDev})
	if err != nil {
		t.Fatalf("Direct Play failed: %v", err)
	}
	if sDirect.Delivery != "file" {
		t.Fatalf("prepared 1080p SDR pre-empted Direct Play: got %q", sDirect.Delivery)
	}

	// Device requiring HLS re-encode but supporting 4K HDR AV1 on a capable worker gets 4K HDR, not prepared 1080p SDR.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
		VALUES ('hdr-worker', 'worker', 16, now() + interval '1 hour', $1, $2, $3)`,
		spec.OutputVersion, int64(32)<<30, int64(64)<<30); err != nil {
		t.Fatal(err)
	}
	service.Making = &transcode.Jobs{Pool: pool}
	hdrDev := Device{
		Delivery: []string{"hls"},
		Video: []VideoCapability{
			{Codec: "av1", Profiles: []string{"main"}, MaxLevel: 13, MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"hdr10", "sdr"}},
			{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}},
		},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		HLS:   &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}},
	}
	sHDR, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: hdrDev})
	if err != nil {
		t.Fatalf("4K HDR Play failed: %v", err)
	}
	if sHDR.Picture.Shown != "hdr10" || sHDR.Picture.Height != 2160 {
		t.Fatalf("prepared 1080p SDR lowered achievable fidelity: got %+v", sHDR.Picture)
	}
}

// On an opted-in prepare=1080p location with no ready rendition yet, a
// separate-audio client starts and tracks the separate video-only prepared
// rendition instead of a combined video+audio rendition.
func TestOnDemandPreparedSeparateVideoTracksVideoOnly(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	eng := media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
	title, versions := seedFilm(t, pool, uhd, eng)
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	wantVideo, ok := transcode.PreparedVideoSpec(versions[0].ID, copies[0], length, measured)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false")
	}

	service := explainService(pool)
	service.Prepare = []string{copies[0].Location}
	service.Making = &transcode.Jobs{Pool: pool}
	started, err := service.Start(ctx, seedViewer(t, pool), Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("on-demand separate prepared Play failed: %v", err)
	}
	plan := readPlanFor(t, pool, started.ID)
	if !plan.SeparateAudio || plan.Streams[videoStream].Hash != wantVideo.Hash() || !plan.Streams[videoStream].Spec.Prepared {
		t.Fatalf("expected on-demand prepared video-only %s, got separate=%v combinedReason=%q streams=%+v", wantVideo.Hash(), plan.SeparateAudio, plan.CombinedReason, plan.Streams)
	}
	if n := countSQL(t, pool, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NULL`, wantVideo.Hash()); n != 1 {
		t.Fatalf("expected 1 tracked prepared_renditions row for video-only %s, got %d", wantVideo.Hash(), n)
	}
	if n := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'audio'`); n != 1 {
		t.Fatalf("expected 1 audio job, got %d", n)
	}
}
