//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
)

// preparing sets the films location to prepare 1080p renditions, with made.budget wired.
func preparing(deploy *rig) {
	deploy.lines = append(deploy.lines, "location.films.prepare = 1080p", "made.budget = 20480")
}

const preparedStreamSQL = `COALESCE((COALESCE(plan->'streams'->'v', plan->'streams'->'p')->'spec'->>'Prepared')::boolean, (plan->'streams'->'p'->'spec'->>'Prepared')::boolean, false)`

// waitForPrepared waits until want renditions are ready. One job at a time makes them, at the lowest priority, so how
// long that takes depends on the runner's load and no total time judges it: each segment made gives the wait a new
// hangBound, and only a hang, no segment made for that long, ends it. A wait is renewed no more often than there are
// segments to make, so it is bounded all the same.
//
// A film under 4K is not made ahead any more, so one is left a copy as made before: one that Play still selects and
// that expires. While the preparer makes it, the film's reading claims a coded width past 4K at a pixel shape that
// shows it at its own size, so the copy made is the same.
func (deploy *rig) waitForPrepared(want int) {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	furthest, deadline := 0, time.Now().Add(hangBound)
	var older []string // readings claiming to be 4K
	for {
		rows, err := conn.Query(context.Background(), `UPDATE readings SET tracks = jsonb_set(jsonb_set(tracks,
				'{picture,width}', to_jsonb((tracks#>>'{picture,width}')::int * 8)), '{picture,sampleAspectRatio}', '0.125')
			WHERE (tracks#>>'{picture,width}')::int <= 2560 AND (tracks#>>'{picture,height}')::int <= 1440 RETURNING id::text`)
		if err != nil {
			deploy.t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			deploy.t.Fatal(err)
		}
		older = append(older, ids...)
		var ready, made int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE ready_at IS NOT NULL), COALESCE(sum(made), 0)
			FROM prepared_renditions`).Scan(&ready, &made); err != nil {
			deploy.t.Fatal(err)
		}
		if ready == want {
			deploy.leaveAsOlderCopies(conn, older)
			return
		}
		if made > furthest {
			furthest, deadline = made, time.Now().Add(hangBound)
		}
		if time.Now().After(deadline) {
			deploy.t.Fatalf("%d of %d renditions are ready, and no segment was made in the last %v (%d made)", ready, want, hangBound, made)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// leaveAsOlderCopies gives the readings their own width back and their renditions the standing of ones made before only
// 4K films were made ahead. The preparer's next pass is waited for, so that none still running marks them again.
func (deploy *rig) leaveAsOlderCopies(conn *pgx.Conn, readings []string) {
	deploy.t.Helper()
	if len(readings) == 0 {
		return
	}
	deploy.sql(`UPDATE readings SET tracks = jsonb_set(tracks, '{picture,width}', to_jsonb((tracks#>>'{picture,width}')::int / 8))
		#- '{picture,sampleAspectRatio}' WHERE id = ANY($1::uuid[])`, readings)
	var restored time.Time
	if err := conn.QueryRow(context.Background(), "SELECT now()").Scan(&restored); err != nil {
		deploy.t.Fatal(err)
	}
	servertest.WaitUntil(deploy.t, "a preparer pass after the readings were restored", func() bool {
		return deploy.count("SELECT count(*) FROM sweeps WHERE name = 'prepare' AND at > $1", restored) == 1
	})
	deploy.sql(`UPDATE prepared_renditions SET permanent = false WHERE source_id IN
		(SELECT replace(id::text, '-', '') FROM media_sources WHERE reading_id = ANY($1::uuid[]))`, readings)
}

// uhd is an HEVC film of 3840×2160, in HDR10 or standard range, with one stereo AAC track.
func uhd(t *testing.T, color string, seconds int, hdr bool) []byte {
	t.Helper()
	params, format := "keyint=48:log-level=error", "yuv420p"
	if hdr {
		params += ":colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400"
		format = "yuv420p10le"
	}
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=3840x2160:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-pix_fmt", format,
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1", "-x265-params", params, "-c:a", "aac")
}

// The 4K and HDR films of a location that prepares are made ahead as 1080p SDR renditions, and a Play that would have
// had them re-encoded plays the rendition from its stored segments: with no worker left at all, so no job is asked for
// and none needs room, every segment is served, as H.264 in standard range. The Play starts the rendition's keep
// again, and the playback is never ended for falling behind, though nothing is being made while it plays.
func TestPreparedRenditionsPlayWithNoWorkerFromTheirStoredSegments(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": hdr1080(t, "navy", 9),
		"Tall Lantern (2004).mp4":  uhd(t, "teal", 9, false),
		"Far Meadow (2004).mp4":    uhd(t, "maroon", 9, true),
	}, withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond}), preparing)
	// Each film gets one separate video-only 1080p SDR rendition plus its default audio-only rendition.
	deploy.waitForPrepared(6)
	deploy.worker.Terminate()
	if n := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare"); n != 0 {
		t.Fatalf("%d jobs other than the renditions' before any Play", n)
	}
	deploy.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")

	for _, c := range []struct {
		title, range_ string
		device        map[string]any
	}{
		{"Quiet Harbour", "hdr", mp4Browser()},
		{"Tall Lantern", "sdr", mp4Browser()},
		{"Far Meadow", "hdr", cappedAt(1920, 1080, 40)},
	} {
		t.Run(c.title, func(t *testing.T) {
			playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID(c.title), "device": c.device})
			if deploy.count(`SELECT count(*) FROM playbacks p JOIN prepared_renditions r ON r.spec_hash = COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->>'hash'
				WHERE p.id = $1::uuid AND (COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->'spec'->>'Prepared')::boolean
					AND (COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->'spec'->>'AudioIndex')::int = -1
					AND r.kept_at > now() - interval '1 minute'`, playing.ID) != 1 {
				t.Fatal("the Play did not select the film's prepared separate video rendition, or did not start its keep again")
			}
			whole := deploy.whole(playing)
			if got := probed(t, whole, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
				t.Errorf("the rendition's picture is %q, want h264,1920,1080", got)
			}
			if got := probed(t, whole, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
				t.Errorf("the rendition is still in PQ: %q", got)
			}
		})
	}
	if n := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare"); n != 0 {
		t.Errorf("playing the renditions asked for %d jobs", n)
	}

	// A day after, the prepare jobs' rows are gone, so nothing says how far the rendition is made; a report over a
	// span past the window must not take that for a conversion that fell behind.
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	deploy.sql("DELETE FROM transcode_jobs WHERE prepare")
	deploy.reportedLive(playing.ID, 0)
	deploy.sql(`UPDATE playbacks SET made_ms = 0, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID)
	if got := deploy.report(deploy.credential, playing.ID, 4_000); got.status != http.StatusNoContent || endsSoon(got) != "" {
		t.Errorf("a report on the rendition: %d %q %s, want it live", got.status, endsSoon(got), got.body)
	}
	if n := deploy.count("SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL", playing.ID); n != 1 {
		t.Fatal("the playback of the rendition ended")
	}
	// Once the sweep has removed the rendition, what the viewer plays is made again while it waits, and is judged as
	// any re-encode: with no worker to make it, the report that finds the film spent leaves the playback live and the
	// next ends it.
	deploy.sql("DELETE FROM prepared_renditions WHERE spec_hash = (SELECT COALESCE(plan->'streams'->'v', plan->'streams'->'p')->>'hash' FROM playbacks WHERE id = $1::uuid)", playing.ID)
	deploy.sql(`UPDATE playbacks SET made_ms = 0, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID)
	deploy.stillLive(playing.ID, 8_000)
	deploy.ageSpan(playing.ID)
	if got := deploy.report(deploy.credential, playing.ID, 8_000); got.status != http.StatusGone {
		t.Errorf("a report on a removed rendition that nothing makes: %d %s, want the playback ended", got.status, got.body)
	}
}

// hdrWithAudio makes a 1080p HDR10 film with the given audio codec and channel count.
func hdrWithAudio(t *testing.T, color string, seconds int, codec string, channels int) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=1920x1080:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-ac", fmt.Sprint(channels), "-c:a", codec)
}

// hdrWithCompatAndDub makes a 1080p HDR10 MKV with three audio tracks: default English 5.1 FLAC (unplayable over
// HLS on Safari/Android TV), English 5.1 AC-3 compatibility track (playable over HLS), and French stereo AAC.
func hdrWithCompatAndDub(t *testing.T, color string, seconds int) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=1920x1080:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=660:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=880:duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a",
		"-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-c:a:0", "flac", "-ac:a:0", "6", "-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-c:a:1", "ac3", "-ac:a:1", "6", "-metadata:s:a:1", "language=eng", "-disposition:a:1", "0",
		"-c:a:2", "aac", "-ac:a:2", "2", "-metadata:s:a:2", "language=fra", "-disposition:a:2", "0")
}

// Safari/iOS and Android TV devices reuse the single prepared video-only 1080p rendition
// per film across audio tracks and preserve AC-3 / E-AC-3 surround audio directly without re-encoding video.
func TestPreparedRenditionsServeSafariAndAndroidTVWithTruthfulSound(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Amber Bay (2004).mp4":    hdrWithAudio(t, "navy", 9, "ac3", 6),
		"Silver Glen (2004).mp4":  hdrWithAudio(t, "teal", 9, "eac3", 6),
		"Copper Ridge (2004).mkv": hdrWithCompatAndDub(t, "maroon", 9),
	}, withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond}), preparing)
	// Each film gets one video-only 1080p SDR rendition plus its default stereo-AAC audio-only rendition.
	deploy.waitForPrepared(6)

	safariTV := with(mp4Browser(), "audio", []map[string]any{
		{"codec": "aac", "maxChannels": 2},
		{"codec": "ac3", "maxChannels": 6},
		{"codec": "eac3", "maxChannels": 6},
	})

	type playAnswer struct {
		converted
		SelectedAudioTrackID string `json:"selectedAudioTrackId"`
		How                  struct {
			Sound struct {
				Sent         string `json:"sent"`
				Codec        string `json:"codec"`
				Channels     int    `json:"channels"`
				FilmCodec    string `json:"filmCodec"`
				FilmChannels int    `json:"filmChannels"`
			} `json:"sound"`
			Why []string `json:"why"`
		} `json:"how"`
		Audio []struct {
			TrackID  string `json:"trackId"`
			Delivery string `json:"delivery"`
		} `json:"audio"`
	}

	var frenchID, copperDefaultID string
	for _, c := range []struct {
		title            string
		wantSent         string
		wantCodec        string
		wantChannels     int
		wantFilmCodec    string
		wantFilmChannels int
		wantSoundNotPlay bool
		wantStreamIndex  int
	}{
		{"Amber Bay", "as-it-is", "ac3", 6, "ac3", 6, false, 0},
		{"Silver Glen", "as-it-is", "eac3", 6, "eac3", 6, false, 0},
		// Copper Ridge defaults to English 5.1 FLAC with an English 5.1 AC-3 compatibility track:
		// reusing the prepared separate video-only rendition lets soundToSend copy AC-3 5.1 as-is.
		{"Copper Ridge", "as-it-is", "ac3", 6, "ac3", 6, false, 1},
	} {
		t.Run(c.title, func(t *testing.T) {
			var got playAnswer
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID(c.title), "device": safariTV}), http.StatusCreated, &got)
			if deploy.count(`SELECT count(*) FROM playbacks p WHERE p.id = $1::uuid AND (COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->'spec'->>'Prepared')::boolean`, got.ID) != 1 {
				t.Fatalf("%s: did not reuse prepared separate video rendition", c.title)
			}
			s := got.How.Sound
			if s.Sent != c.wantSent || s.Codec != c.wantCodec || s.Channels != c.wantChannels || s.FilmCodec != c.wantFilmCodec || s.FilmChannels != c.wantFilmChannels {
				t.Errorf("%s: how.sound = %+v, want %s %s %dch from %s %dch", c.title, s, c.wantSent, c.wantCodec, c.wantChannels, c.wantFilmCodec, c.wantFilmChannels)
			}
			if has := slices.Contains(got.How.Why, "sound-not-played"); has != c.wantSoundNotPlay {
				t.Errorf("%s: sound-not-played in %v = %v, want %v", c.title, got.How.Why, has, c.wantSoundNotPlay)
			}
			if len(got.Audio) <= c.wantStreamIndex || got.Audio[c.wantStreamIndex].Delivery != "separate-stream" {
				t.Errorf("%s: audio tracks = %+v, want index %d separate-stream", c.title, got.Audio, c.wantStreamIndex)
			}
			if c.title == "Copper Ridge" && len(got.Audio) >= 3 {
				frenchID, copperDefaultID = got.Audio[2].TrackID, got.ID
			}
		})
	}

	// Explicit pick of the non-default French track reuses the exact same prepared video-only rendition hash.
	if frenchID == "" {
		t.Fatal("French audio track not found on Copper Ridge")
	}
	var french playAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId":      deploy.filmID("Copper Ridge"),
		"audioTrackId": frenchID,
		"device":       safariTV,
	}), http.StatusCreated, &french)
	if french.SelectedAudioTrackID != frenchID {
		t.Errorf("selectedAudioTrackId = %q, want the explicit French track %q", french.SelectedAudioTrackID, frenchID)
	}
	if deploy.count(`SELECT count(*) FROM playbacks p JOIN prepared_renditions r ON r.spec_hash = COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->>'hash'
		WHERE p.id = $1::uuid AND (COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->'spec'->>'Prepared')::boolean
			AND (COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->>'hash') =
				(SELECT COALESCE(plan->'streams'->'v', plan->'streams'->'p')->>'hash' FROM playbacks WHERE id = $2::uuid)`,
		french.ID, copperDefaultID) != 1 {
		t.Error("the explicit French pick did not reuse the same prepared video-only rendition")
	}
	if french.How.Sound.Sent != "as-it-is" || french.How.Sound.Codec != "aac" || french.How.Sound.Channels != 2 ||
		french.How.Sound.FilmCodec != "aac" || french.How.Sound.FilmChannels != 2 {
		t.Errorf("French pick sound = %+v, want the French stereo AAC as it is", french.How.Sound)
	}
	if slices.Contains(french.How.Why, "fewer-channels") || slices.Contains(french.How.Why, "sound-not-played") {
		t.Errorf("French pick why = %v, want neither fewer-channels nor sound-not-played", french.How.Why)
	}
	if n := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND kind = 'muxed'"); n != 0 {
		t.Errorf("separate prepared plays started %d video/muxed transcode jobs, want 0", n)
	}
}

// frenchAudioTrack is the non-default French audio track of a multi-track film.
func frenchAudioTrack(t *testing.T, film version) string {
	t.Helper()
	for _, track := range film.Tracks {
		if track.Kind == "audio" && track.Language == "fra" {
			return track.ID
		}
	}
	t.Fatalf("the fixture has no French audio track: %+v", film.Tracks)
	return ""
}

// While a sole worker has no room for a second video re-encode because the default playback's live conversion
// occupies it, an explicit alternate in-file audio pick reuses the prepared separate video-only rendition and runs
// only a tiny audio job instead of asking for a second video re-encode.
func TestExplicitAlternateAudioPickUsesPreparedRenditionWhileDefaultPlaybackOccupiesWorker(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Copper Ridge (2004).mkv": hdrWithCompatAndDub(t, "maroon", 9),
	}, withOptions(rigOptions{workerCores: 2.1, sweepEvery: 500 * time.Millisecond}), preparing)
	deploy.waitForPrepared(2)
	// Restart the one worker paced, so the default playback's live job stays running while the alternate pick plays.
	deploy.worker.Terminate()
	deploy.waitForNoWorker()
	deploy.anotherWorker(workerOptions{cores: 2.1, ffmpegRate: "0.25"})

	titleID := deploy.filmID("Copper Ridge")
	film := deploy.onlyVersion(titleID)
	frenchID := frenchAudioTrack(t, film)
	// A cap keeps the default Play on its live conversion, which reserves all of the sole worker's cores.
	defaultPlay := deploy.playedConverted(map[string]any{
		"titleId": titleID, "device": mp4Browser(), "maxBitrate": 3_000_000,
	})
	names := deploy.segmentNames(defaultPlay)
	if got := deploy.segment(defaultPlay, names[0]); got.status != http.StatusOK {
		t.Fatalf("the default playback's init segment: %d %s", got.status, got.body)
	}
	servertest.WaitUntil(t, "the default playback's live conversion to occupy the worker", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND NOT helper
			AND state = 'running' AND worker IS NOT NULL`) == 1
	})
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var defaultJobID int64
	if err := conn.QueryRow(context.Background(), `SELECT id FROM transcode_jobs WHERE NOT prepare AND NOT helper
		AND state = 'running' AND worker IS NOT NULL`).Scan(&defaultJobID); err != nil {
		t.Fatal(err)
	}

	type frenchAnswer struct {
		converted
		SelectedAudioTrackID string `json:"selectedAudioTrackId"`
		How                  struct {
			Sound struct {
				Sent         string `json:"sent"`
				Codec        string `json:"codec"`
				Channels     int    `json:"channels"`
				FilmCodec    string `json:"filmCodec"`
				FilmChannels int    `json:"filmChannels"`
			} `json:"sound"`
			Why []string `json:"why"`
		} `json:"how"`
		Audio []struct {
			TrackID  string `json:"trackId"`
			Delivery string `json:"delivery"`
		} `json:"audio"`
	}
	var french frenchAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "audioTrackId": frenchID, "device": mp4Browser(),
	}), http.StatusCreated, &french)
	if french.SelectedAudioTrackID != frenchID {
		t.Errorf("selectedAudioTrackId = %q, want the explicit French track %q", french.SelectedAudioTrackID, frenchID)
	}
	if deploy.count(`SELECT count(*) FROM playbacks p JOIN prepared_renditions r
		ON r.spec_hash = COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->>'hash'
		WHERE p.id = $1::uuid AND (COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->'spec'->>'Prepared')::boolean`,
		french.ID) != 1 {
		t.Error("the explicit French pick did not reuse the prepared video-only rendition")
	}
	if french.How.Sound.Sent != "as-it-is" || french.How.Sound.Codec != "aac" || french.How.Sound.Channels != 2 ||
		french.How.Sound.FilmCodec != "aac" || french.How.Sound.FilmChannels != 2 {
		t.Errorf("French pick sound = %+v, want the French stereo AAC as it is", french.How.Sound)
	}
	if slices.Contains(french.How.Why, "fewer-channels") || slices.Contains(french.How.Why, "sound-not-played") {
		t.Errorf("French pick why = %v, want neither fewer-channels nor sound-not-played", french.How.Why)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND NOT helper AND kind = 'muxed'`); n != 1 {
		t.Errorf("the explicit pick started another video job: %d muxed jobs, want only the default playback's", n)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE id = $1 AND state = 'running'`, defaultJobID); n != 1 {
		t.Error("the default playback's live conversion stopped when the alternate pick played")
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, defaultPlay.ID); n != 1 {
		t.Error("the default playback ended when the alternate pick played")
	}
	if got := deploy.segment(defaultPlay, names[0]); got.status != http.StatusOK {
		t.Errorf("the default playback's init segment after the alternate pick: %d %s", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, defaultPlay.ID, 1000); got.status != http.StatusNoContent {
		t.Errorf("the default playback's report after the alternate pick: %d %s", got.status, got.body)
	}
}

// When the explicit pick's own prepared rendition is gone and the sole worker is busy, the prepared path fails closed:
// the refusal is the published machines-busy answer, nothing is written, and the default track's ready rendition is
// never substituted for the picked track.
func TestExplicitAlternateAudioPickWithoutItsRenditionFailsClosed(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Copper Ridge (2004).mkv": hdrWithCompatAndDub(t, "maroon", 9),
	}, withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond}), preparing)
	deploy.waitForPrepared(2)
	titleID := deploy.filmID("Copper Ridge")
	film := deploy.onlyVersion(titleID)
	frenchID := frenchAudioTrack(t, film)
	request := map[string]any{"titleId": titleID, "audioTrackId": frenchID, "device": mp4Browser()}

	// Remove the prepared video-only rendition while the default audio-only row remains.
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), `DELETE FROM prepared_renditions WHERE ready_at IS NOT NULL AND spec_hash IN (SELECT spec_hash FROM transcode_jobs WHERE prepare AND (spec->>'Prepared')::boolean)`); err != nil {
		t.Fatal(err)
	}
	deploy.worker.Terminate()
	deploy.waitForNoWorker()

	// The sole worker is occupied by another running job, leaving no capacity for the pick's prepared or live spec.
	largeMemory := int64(64) << 30
	largeScratch := int64(1) << 40
	deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
		VALUES ('busy-worker', 'worker', 2, now() + interval '1 hour', $1, $2, $3)`,
		spec.OutputVersion, largeMemory, largeScratch)
	deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost, memory, scratch)
		VALUES ('busy-other', '{}', 'busy-owner', 0, 0, 'running', 'busy-worker', now() + interval '1 hour', $1, 2.0, 0, 0)`,
		spec.OutputVersion)

	beforePlaybacks := deploy.count("SELECT count(*) FROM playbacks")
	beforeJobs := deploy.count("SELECT count(*) FROM transcode_jobs")
	beforeRenditions := deploy.count("SELECT count(*) FROM prepared_renditions")
	got := deploy.play(deploy.credential, request)
	wantRefused(t, "explicit alternate pick without its rendition and with no worker capacity", got,
		http.StatusServiceUnavailable, "machines-busy", "retry")
	wantRetryAfter(t, "explicit alternate pick without its rendition", got)
	if n := deploy.count("SELECT count(*) FROM playbacks"); n != beforePlaybacks {
		t.Errorf("%d playbacks were written for the refused pick, want %d", n, beforePlaybacks)
	}
	if n := deploy.count("SELECT count(*) FROM transcode_jobs"); n != beforeJobs {
		t.Errorf("%d transcode jobs exist after the refused pick, want %d", n, beforeJobs)
	}
	if n := deploy.count("SELECT count(*) FROM prepared_renditions"); n != beforeRenditions {
		t.Errorf("%d prepared rows exist after the refused pick, want %d", n, beforeRenditions)
	}
	if n := deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL"); n != 1 {
		t.Errorf("%d ready prepared renditions remain, want only the default audio row", n)
	}
	deploy.wantLogged("a Play was refused", map[string]any{
		"title": titleID, "version": film.ID, "reason": "machines-busy", "cause": "every worker is busy",
	})
}

// An explicit non-default in-file audio pick before any rendition exists makes the film's picture-only 1080p SDR
// rendition during Play, with the picked track's sound beside it, and a later Play reuses the rendition with no new
// job.
func TestExplicitAlternateAudioPickMakesAndReusesPreparedRenditionOnDemand(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Copper Ridge (2004).mkv": hdrWithCompatAndDub(t, "maroon", 9),
	}, onDemandOptions(3)...)
	optInOnDemand(deploy)
	titleID := deploy.filmID("Copper Ridge")
	frenchID := frenchAudioTrack(t, deploy.onlyVersion(titleID))
	// hdrWithCompatAndDub holds video on stream 0, English FLAC on 1, English AC-3 on 2 and French AAC on 3.
	const frenchIndex = 3
	request := map[string]any{"titleId": titleID, "audioTrackId": frenchID, "device": mp4Browser()}

	var first struct {
		converted
		SelectedAudioTrackID string `json:"selectedAudioTrackId"`
	}
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &first)
	if first.SelectedAudioTrackID != frenchID {
		t.Errorf("selectedAudioTrackId = %q, want the explicit French track %q", first.SelectedAudioTrackID, frenchID)
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks p JOIN transcode_jobs j ON j.spec_hash = p.plan->'streams'->'v'->>'hash'
		WHERE p.id = $1::uuid AND (p.plan->'streams'->'v'->'spec'->>'Prepared')::boolean
			AND (j.spec->>'Prepared')::boolean AND NOT j.prepare AND NOT j.helper`, first.ID); n != 1 {
		t.Fatalf("Play did not plan and start one on-demand prepared picture job: %d", n)
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks p JOIN transcode_jobs j
		ON j.spec_hash IN (SELECT value->>'hash' FROM jsonb_each(p.plan->'streams'))
		WHERE p.id = $1::uuid AND j.kind = 'audio' AND (j.spec->>'AudioIndex')::int = $2`, first.ID, frenchIndex); n != 1 {
		t.Errorf("%d sound jobs for the French track beside the picture, want 1", n)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE ready_at IS NULL AND kept_at > now() - interval '1 minute'`); n != 1 {
		t.Fatal("Play did not start an unready prepared rendition row for the picture")
	}
	whole := deploy.whole(first.converted)
	if got := probed(t, whole, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Errorf("the rendition's picture is %q, want h264,1920,1080", got)
	}
	if got := probed(t, whole, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
		t.Errorf("the rendition is still in PQ: %q", got)
	}
	if got := probed(t, whole, "a:0", "stream=codec_name,channels"); got != "aac,2" {
		t.Errorf("the rendition's sound is %q, want aac,2", got)
	}
	// The French tone has 880 cycles/s; the default English tone has 440.
	if crossings := soundCrossings(t, whole); crossings < 700 {
		t.Errorf("the rendition played the wrong tone: %d positive crossings in one second", crossings)
	}
	servertest.WaitUntil(t, "the completed picture rendition to be promoted", func() bool {
		return deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 1
	})
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions r JOIN transcode_jobs j ON j.spec_hash = r.spec_hash
		WHERE r.made = r.segments AND r.generation = 0 AND r.evicted_at IS NULL AND r.attempts = 0
			AND r.kept_at > now() - interval '1 minute'
			AND NOT j.prepare AND NOT j.helper
			AND (j.spec->>'Prepared')::boolean AND (j.spec->>'AudioIndex')::int = -1`); n != 1 {
		t.Fatal("the completed output was not promoted as the picture-only rendition")
	}

	jobs := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare")
	var second struct {
		converted
		SelectedAudioTrackID string `json:"selectedAudioTrackId"`
	}
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &second)
	if second.SelectedAudioTrackID != frenchID {
		t.Errorf("selectedAudioTrackId = %q, want the explicit French track %q", second.SelectedAudioTrackID, frenchID)
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks p JOIN prepared_renditions r ON r.spec_hash = COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->>'hash'
		WHERE p.id = $1::uuid AND (COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->'spec'->>'Prepared')::boolean
			AND EXISTS (SELECT 1 FROM jsonb_each(p.plan->'streams') s WHERE (s.value->'spec'->>'AudioIndex')::int = $2)
			AND r.ready_at IS NOT NULL`, second.ID, frenchIndex); n != 1 {
		t.Fatal("the next Play did not select the promoted rendition with the picked track beside it")
	}
	if got := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare"); got != jobs {
		t.Fatalf("the next Play asked for %d jobs where the rendition was already made", got-jobs)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '10 seconds'`); n != 1 {
		t.Fatal("the next Play did not refresh the rendition's keep")
	}
}

// On a worker too slow for the prepared spec, an explicit non-default in-file audio pick falls back to the ordinary
// live conversion with the picked track's sound beside it, and writes no prepared row.
func TestExplicitAlternateAudioPickOnSlowWorkerStreamsLiveWithPickedTrack(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Copper Ridge (2004).mkv": hdrWithCompatAndDub(t, "maroon", 9),
	}, onDemandOptions(2.2)...)
	optInOnDemand(deploy)
	titleID := deploy.filmID("Copper Ridge")
	frenchID := frenchAudioTrack(t, deploy.onlyVersion(titleID))
	const frenchIndex = 3

	var got struct {
		converted
		SelectedAudioTrackID string `json:"selectedAudioTrackId"`
		How                  struct {
			Sound struct {
				Sent         string `json:"sent"`
				Codec        string `json:"codec"`
				Channels     int    `json:"channels"`
				FilmCodec    string `json:"filmCodec"`
				FilmChannels int    `json:"filmChannels"`
			} `json:"sound"`
			Why []string `json:"why"`
		} `json:"how"`
		Audio []struct {
			TrackID  string `json:"trackId"`
			Delivery string `json:"delivery"`
		} `json:"audio"`
	}
	previous := slog.Default()
	var captured bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&captured, nil)))
	played := deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "audioTrackId": frenchID, "device": mp4Browser(),
	})
	slog.SetDefault(previous)
	deploy.decode(played, http.StatusCreated, &got)
	if got.SelectedAudioTrackID != frenchID {
		t.Errorf("selectedAudioTrackId = %q, want the explicit French track %q", got.SelectedAudioTrackID, frenchID)
	}
	if !strings.Contains(captured.String(), `"msg":"no worker can hold a prepared rendition; Play streams the ordinary 1080p conversion"`) {
		t.Fatalf("Play did not try the prepared spec and fall back from the slow worker:\n%s", captured.String())
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks p JOIN transcode_jobs j
		ON j.spec_hash = COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->>'hash'
		WHERE p.id = $1::uuid
			AND NOT COALESCE((COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->'spec'->>'Prepared')::boolean, false)
			AND NOT COALESCE((j.spec->>'Prepared')::boolean, false)
			AND NOT j.prepare AND NOT j.helper`, got.ID); n != 1 {
		t.Fatalf("Play did not fall back to one live picture job: %d", n)
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks p JOIN transcode_jobs j
		ON j.spec_hash IN (SELECT value->>'hash' FROM jsonb_each(p.plan->'streams'))
		WHERE p.id = $1::uuid AND j.kind = 'audio' AND (j.spec->>'AudioIndex')::int = $2`, got.ID, frenchIndex); n != 1 {
		t.Fatalf("%d sound jobs for the French track beside the picture, want 1", n)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean`); n != 0 {
		t.Fatalf("a slow worker started %d prepared jobs", n)
	}
	if n := deploy.count("SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatalf("the slow-worker fallback wrote %d prepared rows", n)
	}
	s := got.How.Sound
	if s.Sent != "as-it-is" || s.Codec != "aac" || s.Channels != 2 || s.FilmCodec != "aac" || s.FilmChannels != 2 {
		t.Errorf("French pick sound = %+v, want the French stereo AAC as it is", s)
	}
	if slices.Contains(got.How.Why, "fewer-channels") || slices.Contains(got.How.Why, "sound-not-played") {
		t.Errorf("French pick why = %v, want neither fewer-channels nor sound-not-played", got.How.Why)
	}
	var frenchApart bool
	for _, track := range got.Audio {
		if track.TrackID == frenchID && track.Delivery == "separate-stream" {
			frenchApart = true
		}
	}
	if !frenchApart {
		t.Errorf("French pick audio tracks = %+v, want the French track as its own stream", got.Audio)
	}
	whole := deploy.whole(got.converted)
	if codec := probed(t, whole, "a:0", "stream=codec_name,channels"); codec != "aac,2" {
		t.Errorf("French pick actual audio stream is %q, want aac,2", codec)
	}
	if crossings := soundCrossings(t, whole); crossings < 700 {
		t.Errorf("French pick played the wrong tone: %d positive crossings in one second", crossings)
	}
}
