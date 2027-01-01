//go:build integration

package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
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
		HLS:      &HLSCapability{Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}},
	}
}

func sepSurroundDevice() Device {
	return Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}},
		HLS:      &HLSCapability{Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}},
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
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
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

// Legacy combined prepared renditions remain playable without invalidation.
func TestPreparedLegacyCombinedStillServes(t *testing.T) {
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
		t.Fatalf("Play failed on a legacy combined prepared rendition: %v", err)
	}
	pSep := readPlanFor(t, pool, sSep.ID)
	if pSep.SeparateAudio || pSep.Streams[pictureStream].Hash != legacy.Hash() {
		t.Fatalf("expected legacy combined stream %s, got separate=%v stream=%+v", legacy.Hash(), pSep.SeparateAudio, pSep.Streams[pictureStream])
	}
	if jobs := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Fatalf("legacy combined playback queued %d jobs, want 0", jobs)
	}
}

// A ready prepared 1080p SDR separate video-only rendition never lowers fidelity
// when Direct Play or a live 4K HDR keep is safe for the viewer's device.
func TestPreparedSeparateVideoRespectsHigherFidelity(t *testing.T) {
	for _, c := range []struct {
		name                string
		width, height, sent int
		shown               string
	}{
		{"4K", 3840, 2160, 1080, "sdr"},
		{"1440p", 2560, 1440, 1440, "hdr10"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			zero := int64(0)
			picture := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: c.width, Height: c.height, BitDepth: 10,
				Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
			eng := media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
			title, versions := seedFilm(t, pool, picture, eng)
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
				HLS:      &HLSCapability{Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}},
			}
			sDirect, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: directDev})
			if err != nil {
				t.Fatalf("Direct Play failed: %v", err)
			}
			if sDirect.Delivery != "file" {
				t.Fatalf("prepared 1080p SDR pre-empted Direct Play: got %q", sDirect.Delivery)
			}

			// A device that needs a re-encode and shows HDR gets the ready copy of a 4K film, and live HDR for a smaller one.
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
				HLS:   &HLSCapability{Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}},
			}
			sHDR, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: hdrDev})
			if err != nil {
				t.Fatalf("4K HDR Play failed: %v", err)
			}
			if sHDR.Picture.Shown != c.shown || sHDR.Picture.Height != c.sent {
				t.Fatalf("sent %+v, want %s at %d lines", sHDR.Picture, c.shown, c.sent)
			}
		})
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
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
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

// A capped Play reports stereo AAC truthfully even when the device declares
// surround codecs, while an uncapped one on a prepared video-only rendition
// encodes E-AC-3 5.1 at full bitrate.
func TestPreparedSeparateVideoTruthfulSound(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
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
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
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
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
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
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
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
		{"combined-only", sepAACDevice()},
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
			if plan.Streams["v"].Hash != videoRend.Hash() || !plan.Streams["v"].Spec.Prepared {
				t.Fatalf("%s stream hash = %q prepared=%v, want %q prepared=true",
					tc.name, plan.Streams["v"].Hash, plan.Streams["v"].Spec.Prepared, videoRend.Hash())
			}
			if started.Sound.Sent != "as-it-is" {
				t.Fatalf("%s how.sound = %+v, want as-it-is", tc.name, started.Sound)
			}
		})
	}
}

// Prepared separate video-only 1080p renditions remain CPU-encoded even when
// qualified GPU workers exist: ready prepared video is reused directly with
// zero live video encoding, and when no whole prepared rendition is ready yet
// Play selects live GPU (keeping separate audio intact and leaving CPU
// preparation to idle background passes) rather than promoting the viewer onto
// a slower CPU on-demand prepared encode.
func TestPreparedSeparateVideoWithQualifiedGPUNode(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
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

	// 1. No ready rendition yet: even with an 8-core node that could hold the
	//    CPU prepared preset, Play chooses live GPU with separate audio intact
	//    instead of promoting the active viewer onto a CPU prepared encode.
	liveFirst, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
	if err != nil {
		t.Fatalf("live GPU Play with no ready prepared video failed: %v", err)
	}
	planFirst := readPlanFor(t, pool, liveFirst.ID)
	vFirst := planFirst.Streams[videoStream]
	if !planFirst.SeparateAudio || vFirst.Spec.Prepared || vFirst.Spec.Encoder != spec.EncoderH264VAAPI ||
		!vFirst.Spec.GPUVPPScale || !vFirst.Spec.GPUToneMap {
		t.Fatalf("expected live GPU separate-audio with no ready prepared video, got separate=%v spec=%+v", planFirst.SeparateAudio, vFirst.Spec)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Prepared')::boolean, false)`); n != 0 {
		t.Fatalf("got %d Prepared=true jobs when qualified GPU can serve live, want 0", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM prepared_renditions`); n != 0 {
		t.Fatalf("got %d prepared_renditions rows inserted by live GPU Play, want 0", n)
	}

	// 2. Ready prepared separate video is reused directly on the same GPU node
	//    with zero live video encoding and without switching to GPU encoding.
	segs := spec.EncodedLayout(length).Count()
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $3, now(), now())`, wantVideo.Hash(), wantVideo.Source, segs); err != nil {
		t.Fatal(err)
	}
	videoJobsBefore := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed'`)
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
	if got := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed'`); got != videoJobsBefore {
		t.Fatalf("reusing ready prepared video created %d new video job(s), want 0", got-videoJobsBefore)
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
	if !planGPU.SeparateAudio || vGPU.Spec.Prepared || vGPU.Spec.Encoder != spec.EncoderH264VAAPI || !vGPU.Spec.GPUVPPScale || !vGPU.Spec.GPUToneMap {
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

// On a prepare = 1080p location, combined-only live 4K HDR10 and Dolby Vision
// 8.1 Play with a qualified GPU worker uses GPU h264_vaapi + tonemap_vaapi
// instead of promoting the active viewer onto a CPU prepared encode (even when
// two concurrent viewers share one 3.4-core UHD 630-like worker), clears any
// evicted tombstone so idle preparation remakes it, reuses an already-ready
// prepared rendition with zero new video encoding, falls back to live CPU on GPU
// failure, and retains on-demand CPU prepared behavior on CPU-only clusters.
func TestPreparedCombinedAndDVWithQualifiedGPUNode(t *testing.T) {
	for _, tc := range []struct {
		name string
		dv   *media.DolbyVision
	}{
		{"hdr10-pq", nil},
		{"dolby-vision-8-1", &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			zero := int64(0)
			uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
				Transfer: spec.PQ, DolbyVision: tc.dv, FrameRate: 24, LengthMs: seededLengthMs}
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
			wantCombined, ok := transcode.PreparedSpecForAudio(versions[0].ID, copies[0], length, measured, 1)
			if !ok {
				t.Fatal("PreparedSpecForAudio returned false")
			}

			// Simulate a UHD 630-class node whose CPU zscale rehearsal reads 0.59x
			// but which advertises verified full h264_vaapi + scale_vaapi + tonemap_vaapi.
			if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, cores, slots, start_cores, seen_at, output_version, memory_budget, scratch_budget, gpu_decode_profiles, class_cores)
				VALUES ('gpu-node', 'worker', 3.4, 4, 3.4, now() + interval '1 hour', $1, $2, $3, '{h264,hevc10}',
					'{"live-tonemap-4k": 3.4, "rehearsal": 0.59, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb)`,
				spec.OutputVersion, int64(32)<<30, int64(64)<<30); err != nil {
				t.Fatal(err)
			}

			service := explainService(pool)
			service.Prepare = []string{copies[0].Location}
			service.Making = &transcode.Jobs{Pool: pool}
			viewer1 := seedViewer(t, pool)
			var viewer2Device string
			if err := pool.QueryRow(ctx, `INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash, name)
				VALUES (gen_random_uuid(), $1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', '\x08', 'Second Phone')
				RETURNING id::text`, viewer1.AccountID, viewer1.ProfileID).Scan(&viewer2Device); err != nil {
				t.Fatal(err)
			}
			viewer2 := Who{AccountID: viewer1.AccountID, ProfileID: viewer1.ProfileID, DeviceID: viewer2Device}

			// 1. Two concurrent live Plays with no ready prepared rendition both
			//    land on GPU h264_vaapi + tonemap_vaapi (no CPU Prepared=true job,
			//    no prepared_renditions row, no spurious machines-busy).
			for i, who := range []Who{viewer1, viewer2} {
				started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
				if err != nil {
					t.Fatalf("viewer %d live GPU Play failed: %v", i+1, err)
				}
				plan := readPlanFor(t, pool, started.ID)
				st := activeVideoStream(plan)
				if st.Spec.Prepared || st.Spec.Encoder != spec.EncoderH264VAAPI || st.Spec.EncodeRC != spec.EncodeRCVBR ||
					!st.Spec.GPUVPPScale || !st.Spec.GPUToneMap {
					t.Fatalf("viewer %d expected live GPU h264_vaapi VBR + tonemap_vaapi, got %+v", i+1, st.Spec)
				}
			}
			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Prepared')::boolean, false)`); n != 0 {
				t.Fatalf("got %d Prepared=true jobs on GPU node, want 0", n)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM prepared_renditions`); n != 0 {
				t.Fatalf("got %d prepared_renditions rows inserted by live GPU Play, want 0", n)
			}

			// 2. An evicted tombstone is cleared by live GPU commit so idle
			//    background preparation remakes it without stalling live Play on CPU.
			segs := spec.EncodedLayout(length).Count()
			if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, evicted_at, kept_at, attempts, error)
				VALUES ($1, $2, 0, $3, 0, NULL, now(), now() - interval '31 days', 3, 'old')`,
				wantCombined.Hash(), wantCombined.Source, segs); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `DELETE FROM transcode_jobs`); err != nil {
				t.Fatal(err)
			}
			redemanded, err := service.Start(ctx, viewer1, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
			if err != nil {
				t.Fatalf("live GPU Play with evicted tombstone failed: %v", err)
			}
			if st := activeVideoStream(readPlanFor(t, pool, redemanded.ID)); st.Spec.Prepared || st.Spec.Encoder != spec.EncoderH264VAAPI {
				t.Fatalf("expected live GPU after tombstone demand, got %+v", st.Spec)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NULL AND attempts = 0`, wantCombined.Hash()); n != 1 {
				t.Fatalf("expected evicted tombstone to be cleared for background preparation, got %d rows", n)
			}

			// 3. When the whole prepared 1080p rendition IS ready, Play reuses it
			//    directly with zero new video jobs and empty GPU encoder fields.
			if _, err := pool.Exec(ctx, `UPDATE prepared_renditions SET made = $2, ready_at = now(), evicted_at = NULL WHERE spec_hash = $1`, wantCombined.Hash(), segs); err != nil {
				t.Fatal(err)
			}
			jobsBefore := countRows(t, pool, `SELECT count(*) FROM transcode_jobs`)
			reused, err := service.Start(ctx, viewer1, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
			if err != nil {
				t.Fatalf("reused ready prepared Play failed: %v", err)
			}
			stReuse := activeVideoStream(readPlanFor(t, pool, reused.ID))
			if stReuse.Hash != wantCombined.Hash() || !stReuse.Spec.Prepared || stReuse.Spec.Encoder != "" || stReuse.Spec.GPUToneMap {
				t.Fatalf("expected ready prepared reuse %s, got hash=%s spec=%+v", wantCombined.Hash(), stReuse.Hash, stReuse.Spec)
			}
			if got := countRows(t, pool, `SELECT count(*) FROM transcode_jobs`); got != jobsBefore {
				t.Fatalf("ready prepared reuse created %d new jobs, want 0", got-jobsBefore)
			}

			// 4. On GPU failure (e.g. missing mastering display metadata SEI), Play
			//    falls back cleanly to live CPU libx264 (Prepared=false), not
			//    on-demand CPU prepared.
			if _, err := pool.Exec(ctx, `DELETE FROM prepared_renditions WHERE spec_hash = $1`, wantCombined.Hash()); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET cores = 8, start_cores = 8, class_cores = '{"gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb WHERE id = 'gpu-node'`); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE transcode_jobs SET state = 'failed', fault = NULL, again = false,
				error = 'tonemap_vaapi failed on source', ended_at = now() WHERE spec->>'Encoder' = 'h264_vaapi'`); err != nil {
				t.Fatal(err)
			}
			fbCPU, err := service.Start(ctx, viewer1, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
			if err != nil {
				t.Fatalf("CPU fallback after GPU failure failed: %v", err)
			}
			if st := activeVideoStream(readPlanFor(t, pool, fbCPU.ID)); st.Spec.Prepared || st.Spec.Encoder != "" {
				t.Fatalf("expected live CPU fallback (Prepared=false, empty Encoder), got %+v", st.Spec)
			}

			// 5. CPU-only cluster retains existing on-demand CPU prepared behavior.
			if _, err := pool.Exec(ctx, `DELETE FROM transcode_jobs`); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `DELETE FROM prepared_renditions`); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET cores = 8, start_cores = 8, gpu_decode_profiles = '{}', class_cores = '{}'::jsonb WHERE id = 'gpu-node'`); err != nil {
				t.Fatal(err)
			}
			cpuOnly, err := service.Start(ctx, viewer1, Request{TitleID: title, Versions: versions, Device: sepAACDevice()})
			if err != nil {
				t.Fatalf("CPU-only on-demand prepared Play failed: %v", err)
			}
			if st := activeVideoStream(readPlanFor(t, pool, cpuOnly.ID)); !st.Spec.Prepared || st.Hash != wantCombined.Hash() || st.Spec.Encoder != "" {
				t.Fatalf("CPU-only cluster expected on-demand prepared %s, got hash=%s spec=%+v", wantCombined.Hash(), st.Hash, st.Spec)
			}
		})
	}
}

func countRows(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// A legacy combined prepared rendition carries one track, converted to stereo AAC. Play is told of that
// track's sound not starting, and of no other track's.
func TestALegacyCombinedRenditionIsToldOnlyOfItsOwnTracksReport(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	zero := int64(0)
	uhd := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	sound := media.Track{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
	dub := sound
	dub.Index, dub.Language, dub.Default = 2, "fra", false
	title, versions := seedFilm(t, pool, uhd, sound, dub)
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
		VALUES ($1, 's', 0, $2, $2, now(), now())`, legacy.Hash(), segs); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	who := seedViewer(t, pool)
	var def, alt string
	play := func(what, reported string) Started {
		t.Helper()
		device := sepSurroundDevice()
		device.Audio = append(device.Audio, AudioCapability{Codec: "ac3", MaxChannels: 6})
		device.HLS.Audio = append(device.HLS.Audio, AudioCapability{Codec: "ac3", MaxChannels: 6})
		if reported != "" {
			device.CannotPlay = []CannotPlay{{VersionID: version.ID, TrackID: &reported, Reason: "sound-did-not-start"}}
		}
		got, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: device})
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if plan := readPlanFor(t, pool, got.ID); plan.SeparateAudio || plan.Streams[pictureStream].Hash != legacy.Hash() {
			t.Fatalf("%s: not sent the legacy combined rendition: %+v", what, plan.Streams)
		}
		if got.Sound.Sent != "converted" || got.Sound.Codec != "aac" || got.Sound.Channels != 2 ||
			(def != "" && got.SelectedAudioTrackID != def) {
			t.Fatalf("%s: sound %+v of track %q, want the default converted to stereo AAC", what, got.Sound, got.SelectedAudioTrackID)
		}
		return got
	}

	plain := play("no report", "")
	def, alt = plain.Audio[0].TrackID, plain.Audio[1].TrackID
	cost := []string{"sound-not-played", "fewer-channels"}
	picture := len(plain.Why) - len(cost)
	if picture < 0 || !slices.Equal(plain.Why[picture:], cost) {
		t.Fatalf("with no report: because %v, want the picture's reasons then %v", plain.Why, cost)
	}
	if got := play("the other track was reported", alt); !slices.Equal(got.Why, plain.Why) {
		t.Errorf("the other track was reported: because %v, want %v", got.Why, plain.Why)
	}
	want := slices.Concat(plain.Why[:picture], []string{"sound-did-not-start"}, cost)
	if got := play("the default was reported", def); !slices.Equal(got.Why, want) {
		t.Errorf("the default was reported: because %v, want %v", got.Why, want)
	}
}
