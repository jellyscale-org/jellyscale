//go:build integration

package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/store"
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

// Combined-only and capped separate-audio clients report stereo AAC truthfully
// even when they declare surround codecs, while uncapped separate-audio clients
// on a prepared separate video-only rendition encode E-AC-3 5.1 at full bitrate.
func TestPreparedSeparateVideoTruthfulSoundAndCombinedFallback(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	dts := media.Track{Index: 1, Kind: "audio", Codec: "dts", Channels: 6, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
	title, versions := seedFilm(t, pool, uhd, dts)
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	videoRend, ok := transcode.PreparedVideoSpec(versions[0].ID, copies[0], length, measured)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false")
	}
	segs := spec.EncodedLayout(length).Count()
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $3, now(), now())`, videoRend.Hash(), videoRend.Source, segs); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	service.Making = &transcode.Jobs{Pool: pool}
	who := seedViewer(t, pool)

	combSurround := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}},
	}
	sComb, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: combSurround})
	if err != nil {
		t.Fatalf("combined surround Play failed: %v", err)
	}
	if sComb.Sound.Codec != "aac" || sComb.Sound.Channels != 2 {
		t.Fatalf("combined Play lied about sound: %+v, want aac 2ch", sComb.Sound)
	}

	sCap, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepSurroundDevice(), MaxBitrate: 10_000_000})
	if err != nil {
		t.Fatalf("capped separate Play failed: %v", err)
	}
	if sCap.Sound.Codec != "aac" || sCap.Sound.Channels != 2 {
		t.Fatalf("capped separate Play lied about sound: %+v, want aac 2ch", sCap.Sound)
	}

	sSep, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepSurroundDevice()})
	if err != nil {
		t.Fatalf("uncapped separate Play failed: %v", err)
	}
	if sSep.Sound.Codec != "eac3" || sSep.Sound.Channels != 6 {
		t.Fatalf("uncapped separate Play sound = %+v, want eac3 6ch", sSep.Sound)
	}
	plan := readPlanFor(t, pool, sSep.ID)
	primary := plan.Streams[plan.AudioGroups[0].Members[0].Stream]
	if primary.Spec.AudioEncode != "eac3" || primary.Spec.AudioEncodeChannels != 6 || primary.Spec.AudioBitrate != surroundBitrate {
		t.Fatalf("uncapped separate audio spec = %s %dch %d bps, want eac3 6ch %d bps",
			primary.Spec.AudioEncode, primary.Spec.AudioEncodeChannels, primary.Spec.AudioBitrate, surroundBitrate)
	}
}

// Dual-frontier fall-behind checks prepared-whole status independently for
// video and audio: a stalled audio job beside a whole prepared video is caught,
// and a whole prepared audio rendition (>1 day old after transcode_jobs sweep)
// never kills a healthy live video re-encode.
func TestPreparedSeparateVideoFallBehindBothDirections(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	service := &Service{Pool: pool, Making: &transcode.Jobs{Pool: pool}}
	const lengthMs = int64(90_000)
	videoHash := "video-frontier-hash"
	audioHash := "audio-frontier-hash"
	segs := spec.EncodedLayout(lengthMs * ticksPerMs).Count()
	planBytes := func(videoPrepared bool) []byte {
		t.Helper()
		raw, err := json.Marshal(Plan{
			SeparateAudio: true,
			AudioGroups: []PlanAudioGroup{{
				GroupID: "audio-aac",
				Members: []PlanAudioMember{{Stream: "a0", HLSRenditionID: "t1", Default: true}},
			}},
			Streams: map[string]PlanStream{
				videoStream: {Hash: videoHash, Reencoded: true, LengthMs: lengthMs, Spec: spec.Spec{Prepared: videoPrepared}},
				"a0":        {Hash: audioHash, Reencoded: false, LengthMs: lengthMs, Spec: spec.Spec{AudioOnly: true}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	now := time.Now().UTC()
	row := &span{
		since: anchor{madeMs: 0, at: now.Add(-30 * time.Second)},
		spent: anchor{madeMs: 0, at: now.Add(-10 * time.Second)},
	}

	// Direction A: whole prepared video + stalled audio (no audio segments).
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, $2, $2, now(), now())`, videoHash, segs); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sampleA, fallenA := service.fallBehindForAudio(ctx, tx, planBytes(true), "", "", 0, 0, false, now, row)
	_ = tx.Rollback(ctx)
	if !fallenA || sampleA.hash != audioHash {
		t.Fatalf("Direction A: got hash=%q fallen=%v, want hash=%q fallen=true", sampleA.hash, fallenA, audioHash)
	}

	// Direction B: live video ahead + whole prepared audio (no transcode_jobs rows).
	if _, err := pool.Exec(ctx, `DELETE FROM prepared_renditions WHERE spec_hash = $1`, videoHash); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, $2, $2, now() - interval '2 days', now() - interval '2 days')`, audioHash, segs); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, ended_at, output_version, generation, kind)
		VALUES ($1, '{}'::jsonb, 'pb', 0, $2, 'done', now(), $3, 0, 'muxed')`, videoHash, segs, spec.OutputVersion); err != nil {
		t.Fatal(err)
	}
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sampleB, fallenB := service.fallBehindForAudio(ctx, tx, planBytes(false), "", "", 0, 0, false, now, row)
	_ = tx.Rollback(ctx)
	if fallenB || sampleB.hash != videoHash {
		t.Fatalf("Direction B: got hash=%q fallen=%v, want hash=%q fallen=false", sampleB.hash, fallenB, videoHash)
	}
}

// Mid-playback stream-move escalation disables separateAudio before selecting
// candidates so a ready prepared separate video-only rendition never yields a
// mismatched live combined spec marked preparedVideo=true.
func TestEscalationWithPreparedSeparateVideoUsesCombinedCandidate(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	eng := media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
	title, versions := seedFilm(t, pool, uhd, eng)
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	videoRend, ok := transcode.PreparedVideoSpec(versions[0].ID, copies[0], length, measured)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false")
	}
	segs := spec.EncodedLayout(length).Count()
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $3, now(), now())`, videoRend.Hash(), videoRend.Source, segs); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	service.Making = &transcode.Jobs{Pool: pool}
	who := seedViewer(t, pool)
	esc := EscalationContext{Device: sepAACDevice()}
	current := PlanStream{Reencoded: true, LengthMs: seededLengthMs, Hash: "live-hdr-hash"}
	cands, err := service.escalationCandidates(ctx, who, esc, versions, copies, nil, Plan{}, current, seededLengthMs, streamLanguages{}, bottleneckStarvation, nil)
	if err != nil {
		t.Fatalf("escalationCandidates failed: %v", err)
	}
	for _, c := range cands {
		if c.conversion != nil && c.conversion.preparedVideo {
			t.Fatalf("escalationCandidates returned preparedVideo=true candidate: %+v", c.conversion)
		}
		if c.conversion != nil && c.conversion.prepared && !c.conversion.made.Prepared {
			t.Fatalf("escalationCandidates returned prepared=true with Made.Prepared=false: %+v", c.conversion.made)
		}
	}
}

// A refused Play never refreshes kept_at on a ready prepared video rendition,
// and missing prepared audio objects are detected and reset both by api
// CheckPrepared and by stream ConfirmAndResetLostPrepared.
func TestRefusedPlayPreservesVideoKeptAtAndLostAudioResets(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	eng := media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
	title, versions := seedFilm(t, pool, uhd, eng)
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	videoRend, ok := transcode.PreparedVideoSpec(versions[0].ID, copies[0], length, measured)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false")
	}
	audioRend, ok := transcode.PreparedAudioSpecForTrack(versions[0].ID, copies[0], length, measured, 1)
	if !ok {
		t.Fatal("PreparedAudioSpecForTrack returned false")
	}
	segs := spec.EncodedLayout(length).Count()
	oldKept := time.Now().UTC().Add(-15 * 24 * time.Hour).Truncate(time.Microsecond)
	for _, h := range []string{videoRend.Hash(), audioRend.Hash()} {
		if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, $2, 0, $3, $3, now(), $4)`, h, videoRend.Source, segs, oldKept); err != nil {
			t.Fatal(err)
		}
	}
	mem := store.NewPosix(t.TempDir())
	// Video objects exist (generation 0 omits the generation path segment);
	// audio init.mp4 is missing.
	if err := mem.Put(ctx, "segments/"+videoRend.Hash()+"/init.mp4", bytes.NewReader([]byte("vinit"))); err != nil {
		t.Fatal(err)
	}
	if err := mem.Put(ctx, "segments/"+videoRend.Hash()+"/0.mp4", bytes.NewReader([]byte("v0"))); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	service.Making = &transcode.Jobs{Pool: pool, Segments: mem}
	who := seedViewer(t, pool)
	_, err = service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err == nil {
		t.Fatal("expected Play to be refused with missing prepared audio and no worker")
	}
	var gotKept time.Time
	if err := pool.QueryRow(ctx, `SELECT kept_at FROM prepared_renditions WHERE spec_hash = $1`, videoRend.Hash()).Scan(&gotKept); err != nil {
		t.Fatal(err)
	}
	if !gotKept.Equal(oldKept) {
		t.Fatalf("refused Play mutated video kept_at from %v to %v", oldKept, gotKept)
	}
	if n := countSQL(t, pool, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND generation = 1 AND ready_at IS NULL`, audioRend.Hash()); n != 1 {
		t.Fatalf("expected CheckPrepared to reset missing prepared audio to gen 1, count=%d", n)
	}

	// Reset audio back to ready at gen 1 with init/0 present but segment 2 missing;
	// madeStream must detect the missing segment via ConfirmAndResetLostPrepared.
	if _, err := pool.Exec(ctx, `UPDATE prepared_renditions SET made = segments, ready_at = now() WHERE spec_hash = $1`, audioRend.Hash()); err != nil {
		t.Fatal(err)
	}
	if err := mem.Put(ctx, "segments/"+audioRend.Hash()+"/1/init.mp4", bytes.NewReader([]byte("ainit"))); err != nil {
		t.Fatal(err)
	}
	if err := mem.Put(ctx, "segments/"+audioRend.Hash()+"/1/0.mp4", bytes.NewReader([]byte("a0"))); err != nil {
		t.Fatal(err)
	}
	audioStream := PlanStream{Spec: audioRend, Hash: audioRend.Hash(), OutputVersion: spec.OutputVersion, ReadingID: versions[0].ID, LengthMs: length / ticksPerMs}
	callCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, _, _ = service.madeStream(callCtx, callCtx, "pb", "a0", audioStream, false, transcode.Viewer{PlaySessionID: "pb", UserID: who.ProfileID, DeviceID: "pb", Item: audioRend.Item}, 2, 0)
	if n := countSQL(t, pool, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND generation = 2 AND ready_at IS NULL`, audioRend.Hash()); n != 1 {
		t.Fatalf("expected stream madeStream to reset lost prepared audio segment 2 to gen 2, count=%d", n)
	}
}

// A silent film (zero audio tracks) prepared as PreparedVideoSpec plays cleanly
// with no worker on both separate-audio and combined-only clients.
func TestSilentFilmPreparedVideoServesBothClientTypes(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	title, versions := seedFilm(t, pool, uhd)
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	videoRend, ok := transcode.PreparedVideoSpec(versions[0].ID, copies[0], length, measured)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false for silent film")
	}
	segs := spec.EncodedLayout(length).Count()
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $3, now(), now())`, videoRend.Hash(), videoRend.Source, segs); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	service.Making = &transcode.Jobs{Pool: pool}
	who := seedViewer(t, pool)
	for _, tc := range []struct {
		name string
		dev  Device
	}{
		{"separate-audio", sepAACDevice()},
		{"combined-only", combinedAACDevice()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: tc.dev})
			if err != nil {
				t.Fatalf("%s Play failed: %v", tc.name, err)
			}
			plan := readPlanFor(t, pool, started.ID)
			if plan.SeparateAudio {
				t.Fatalf("%s expected combined silent plan, got SeparateAudio=true", tc.name)
			}
			if plan.Streams["p"].Hash != videoRend.Hash() || !plan.Streams["p"].Spec.Prepared {
				t.Fatalf("%s stream hash = %q prepared=%v, want %q prepared=true",
					tc.name, plan.Streams["p"].Hash, plan.Streams["p"].Spec.Prepared, videoRend.Hash())
			}
			if started.Sound.Sent != "as-it-is" {
				t.Fatalf("%s how.sound = %+v, want as-it-is", tc.name, started.Sound)
			}
		})
	}
}

// Prepared separate video-only 1080p renditions remain CPU-encoded even when
// qualified GPU workers exist: ready prepared video is reused without GPU
// encoder fields, and unready on-demand prepared video stays CPU while live
// fallback can use GPU (with CPU libx264 cpuFallback keeping separate audio).
func TestPreparedSeparateVideoWithQualifiedGPUNode(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	eng := media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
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

	// Seed a qualified GPU worker whose cores are sufficient for prepared (4.5)
	// and live GPU/CPU conversions.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, cores, slots, start_cores, seen_at, output_version, memory_budget, scratch_budget, gpu_decode_profiles, class_cores)
		VALUES ('gpu-worker', 'worker', 8, 4, 8, now() + interval '1 hour', $1, $2, $3, '{h264,hevc10}',
			'{"gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb)`,
		spec.OutputVersion, int64(32)<<30, int64(64)<<30); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	service.Prepare = []string{copies[0].Location}
	service.Making = &transcode.Jobs{Pool: pool}
	who := seedViewer(t, pool)

	// 1. No ready rendition yet: on-demand prepared separate video stays CPU
	//    libx264 (empty GPU fields) and matches wantVideo.Hash().
	onDemand, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("on-demand prepared Play with GPU worker failed: %v", err)
	}
	planOD := readPlanFor(t, pool, onDemand.ID)
	vOD := planOD.Streams[videoStream]
	if !planOD.SeparateAudio || vOD.Hash != wantVideo.Hash() || !vOD.Spec.Prepared ||
		vOD.Spec.Encoder != "" || vOD.Spec.EncodeEntrypoint != "" || vOD.Spec.EncodeRC != "" ||
		vOD.Spec.GPUVPPScale || vOD.Spec.GPUToneMap {
		t.Fatalf("on-demand prepared video should stay CPU %s, got separate=%v spec=%+v", wantVideo.Hash(), planOD.SeparateAudio, vOD.Spec)
	}

	// 2. Ready prepared separate video is reused directly on the same GPU node
	//    without switching to GPU encoding.
	segs := spec.EncodedLayout(length).Count()
	if _, err := pool.Exec(ctx, `UPDATE prepared_renditions SET made = $2, ready_at = now() WHERE spec_hash = $1`, wantVideo.Hash(), segs); err != nil {
		t.Fatal(err)
	}
	reused, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("reused prepared Play with GPU worker failed: %v", err)
	}
	planReuse := readPlanFor(t, pool, reused.ID)
	vReuse := planReuse.Streams[videoStream]
	if !planReuse.SeparateAudio || vReuse.Hash != wantVideo.Hash() || !vReuse.Spec.Prepared ||
		vReuse.Spec.Encoder != "" || vReuse.Spec.GPUVPPScale || vReuse.Spec.GPUToneMap {
		t.Fatalf("ready prepared video was not reused as CPU %s, got separate=%v spec=%+v", wantVideo.Hash(), planReuse.SeparateAudio, vReuse.Spec)
	}

	// 3. When no ready rendition exists and the GPU worker cannot hold the
	//    prepared preset (4.0 < 4.5), Play falls back cleanly to live GPU with
	//    separate audio intact, and if GPU is poisoned, to live CPU libx264 with
	//    separate audio intact.
	if _, err := pool.Exec(ctx, `DELETE FROM transcode_jobs`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM prepared_renditions WHERE spec_hash = $1`, wantVideo.Hash()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET cores = 4, start_cores = 4 WHERE id = 'gpu-worker'`); err != nil {
		t.Fatal(err)
	}
	liveGPU, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("live GPU fallback Play failed: %v", err)
	}
	planGPU := readPlanFor(t, pool, liveGPU.ID)
	vGPU := planGPU.Streams[videoStream]
	if !planGPU.SeparateAudio || vGPU.Spec.Prepared || vGPU.Spec.Encoder != "h264_vaapi" || !vGPU.Spec.GPUVPPScale || !vGPU.Spec.GPUToneMap {
		t.Fatalf("expected live GPU separate-audio fallback, got separate=%v spec=%+v", planGPU.SeparateAudio, vGPU.Spec)
	}
	if _, err := pool.Exec(ctx, `UPDATE transcode_jobs SET state = 'failed', fault = NULL, again = false,
		error = 'tonemap_vaapi failed on source', ended_at = now() WHERE spec->>'Encoder' = 'h264_vaapi'`); err != nil {
		t.Fatal(err)
	}
	liveCPU, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("live CPU fallback Play failed: %v", err)
	}
	planCPU := readPlanFor(t, pool, liveCPU.ID)
	vCPU := planCPU.Streams[videoStream]
	if !planCPU.SeparateAudio || vCPU.Spec.Prepared || vCPU.Spec.Encoder != "" || vCPU.Spec.GPUVPPScale || vCPU.Spec.GPUToneMap {
		t.Fatalf("expected live CPU separate-audio fallback, got separate=%v spec=%+v", planCPU.SeparateAudio, vCPU.Spec)
	}
}
