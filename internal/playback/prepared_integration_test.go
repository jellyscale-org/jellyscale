//go:build integration

package playback_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// preparing sets the films location to prepare its 4K and HDR versions as 1080p renditions, with made.budget wired.
func preparing(deploy *rig) {
	deploy.lines = append(deploy.lines, "location.films.prepare = 1080p", "made.budget = 20480")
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
	servertest.WaitUntil(t, "the films' renditions to be prepared", func() bool {
		return deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 3
	})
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
			if deploy.count(`SELECT count(*) FROM playbacks p JOIN prepared_renditions r ON r.spec_hash = p.plan->'streams'->'p'->>'hash'
				WHERE p.id = $1::uuid AND (p.plan->'streams'->'p'->'spec'->>'Prepared')::boolean
					AND r.kept_at > now() - interval '1 minute'`, playing.ID) != 1 {
				t.Fatal("the Play did not select the film's prepared rendition, or did not start its keep again")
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
	// any re-encode: with no worker to make it, the playback ends.
	deploy.sql("DELETE FROM prepared_renditions WHERE spec_hash = (SELECT plan->'streams'->'p'->>'hash' FROM playbacks WHERE id = $1::uuid)", playing.ID)
	deploy.sql(`UPDATE playbacks SET made_ms = 0, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID)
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

// Safari/iOS and Android TV devices that declare AC-3 and E-AC-3 over HLS still select the prepared stereo-AAC
// 1080p rendition instead of falling back to a live re-encode, with truthful how.sound and in-stream track reporting.
// Explicit non-default audio track picks continue to bypass the prepared rendition.
func TestPreparedRenditionsServeSafariAndAndroidTVWithTruthfulSound(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Amber Bay (2004).mp4":    hdrWithAudio(t, "navy", 9, "ac3", 6),
		"Silver Glen (2004).mp4":  hdrWithAudio(t, "teal", 9, "eac3", 6),
		"Copper Ridge (2004).mkv": hdrWithCompatAndDub(t, "maroon", 9),
	}, withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond}), preparing)
	servertest.WaitUntil(t, "all three surround HDR films to be prepared", func() bool {
		return deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 3
	})
	// Stop the worker completely: any cache miss that falls back to a live re-encode fails Play immediately.
	deploy.worker.Terminate()

	safariTV := with(mp4Browser(), "audio", []map[string]any{
		{"codec": "aac", "maxChannels": 2},
		{"codec": "ac3", "maxChannels": 6},
		{"codec": "eac3", "maxChannels": 6},
	})

	type playAnswer struct {
		converted
		How struct {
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

	var frenchID string
	for _, c := range []struct {
		title            string
		wantFilmCodec    string
		wantFilmChannels int
		wantSoundNotPlay bool
	}{
		{"Amber Bay", "ac3", 6, false},
		{"Silver Glen", "eac3", 6, false},
		{"Copper Ridge", "flac", 6, true},
	} {
		t.Run(c.title, func(t *testing.T) {
			var got playAnswer
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID(c.title), "device": safariTV}), http.StatusCreated, &got)
			if deploy.count(`SELECT count(*) FROM playbacks p WHERE p.id = $1::uuid AND (p.plan->'streams'->'p'->'spec'->>'Prepared')::boolean`, got.ID) != 1 {
				t.Fatalf("%s: did not select prepared rendition", c.title)
			}
			s := got.How.Sound
			if s.Sent != "converted" || s.Codec != "aac" || s.Channels != 2 || s.FilmCodec != c.wantFilmCodec || s.FilmChannels != c.wantFilmChannels {
				t.Errorf("%s: how.sound = %+v, want converted aac 2ch from %s %dch", c.title, s, c.wantFilmCodec, c.wantFilmChannels)
			}
			if !slices.Contains(got.How.Why, "fewer-channels") {
				t.Errorf("%s: how.why = %v, want fewer-channels", c.title, got.How.Why)
			}
			if has := slices.Contains(got.How.Why, "sound-not-played"); has != c.wantSoundNotPlay {
				t.Errorf("%s: sound-not-played in %v = %v, want %v", c.title, got.How.Why, has, c.wantSoundNotPlay)
			}
			// For the multi-track film, the default FLAC track (first audio entry) must be the one marked in-stream.
			if len(got.Audio) == 0 || got.Audio[0].Delivery != "in-stream" {
				t.Errorf("%s: audio tracks = %+v, want first (default) track in-stream", c.title, got.Audio)
			}
			if c.title == "Copper Ridge" && len(got.Audio) >= 3 {
				frenchID = got.Audio[2].TrackID
			}
			whole := deploy.whole(got.converted)
			if codec := probed(t, whole, "a:0", "stream=codec_name,channels"); codec != "aac,2" {
				t.Errorf("%s: actual audio stream is %q, want aac,2", c.title, codec)
			}
		})
	}

	// Explicit pick of the non-default French track must NOT silently play the default English prepared rendition.
	if frenchID == "" {
		t.Fatal("French audio track not found on Copper Ridge")
	}
	ans := deploy.play(deploy.credential, map[string]any{
		"titleId":      deploy.filmID("Copper Ridge"),
		"audioTrackId": frenchID,
		"device":       safariTV,
	})
	if ans.status == http.StatusCreated {
		t.Fatalf("explicit non-default French audio pick wrongly selected prepared rendition with no worker running: %s", ans.body)
	}
	if n := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare"); n != 0 {
		t.Errorf("prepared plays started %d live transcode jobs", n)
	}
}
