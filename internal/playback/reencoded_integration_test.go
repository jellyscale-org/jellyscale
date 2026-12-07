//go:build integration

package playback_test

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"jellyscale/internal/testenv"
)

// hdr1080 is an HEVC film in HDR10, 1920×1080, of the seconds asked, with one
// stereo AAC track: a picture a phone can't show.
func hdr1080(t *testing.T, color string, seconds int) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=1920x1080:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-c:a", "aac")
}

// cappedAt is a browser that shows H.264 High in SDR up to a box.
func cappedAt(width, height, level int) map[string]any {
	return with(mp4Browser(), "video", []map[string]any{{
		"codec": "h264", "profiles": []string{"high"}, "maxLevel": level,
		"maxWidth": width, "maxHeight": height, "maxFrameRate": 60, "interlaced": false,
		"ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{},
	}})
}

// An HEVC HDR film is re-encoded to H.264 SDR at the size and level the device
// takes, and the answer and the master playlist say so: the film's own size
// beside it, the loss of range and, where it applies, of lines.
func TestAnHDRFilmTheDeviceCannotShowIsReEncodedToTheSizeAndLevelItTakes(t *testing.T) {
	deploy := started(t, map[string][]byte{"Tall Tide (2004).mp4": hdr1080(t, "navy", 3)})
	titleID := deploy.filmID("Tall Tide")

	for _, c := range []struct {
		name                  string
		device                map[string]any
		wantWidth, wantHeight int
		wantCodec             string
		wantWhy               []string
	}{
		{"a phone's own box", mp4Browser(), 1920, 1080, "avc1.640028", []string{"picture-not-played", "standard-range"}},
		{"a device capped at 720 lines", cappedAt(1280, 720, 52), 1280, 720, "avc1.64001f", []string{"picture-not-played", "fewer-lines", "standard-range"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got struct {
				Delivery string `json:"delivery"`
				Link     string `json:"link"`
				How      struct {
					Picture map[string]any `json:"picture"`
					Why     []string       `json:"why"`
				} `json:"how"`
			}
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": c.device}), http.StatusCreated, &got)
			if got.Delivery != "hls" {
				t.Fatalf("delivery %q, want hls", got.Delivery)
			}
			picture := got.How.Picture
			if picture["sent"] != "re-encoded" || picture["codec"] != "h264" ||
				picture["width"] != float64(c.wantWidth) || picture["height"] != float64(c.wantHeight) ||
				picture["hdr"] != "hdr10" || picture["shown"] != "sdr" ||
				picture["filmCodec"] != "hevc" || picture["filmWidth"] != float64(1920) || picture["filmHeight"] != float64(1080) {
				t.Errorf("picture %v, want h264 %dx%d, hdr10 shown sdr, film hevc 1920x1080", picture, c.wantWidth, c.wantHeight)
			}
			if strings.Join(got.How.Why, ",") != strings.Join(c.wantWhy, ",") {
				t.Errorf("why %v, want %v", got.How.Why, c.wantWhy)
			}
			master := fetch(t, deploy.base, got.Link, nil)
			if master.status != http.StatusOK {
				t.Fatalf("the master playlist: %d %s", master.status, master.body)
			}
			for _, want := range []string{`CODECS="` + c.wantCodec + `,mp4a.40.2"`, fmt.Sprintf("RESOLUTION=%dx%d", c.wantWidth, c.wantHeight), "VIDEO-RANGE=SDR"} {
				if !strings.Contains(string(master.body), want) {
					t.Errorf("the master playlist lacks %q: %s", want, master.body)
				}
			}
		})
	}

	// The plan says it is an encode cut on a grid, with no index digest, and the
	// job it asks for is this release's output at the level and mapping the
	// picture needs.
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->>'revision')::int = 2
		AND (plan->>'reencoded')::boolean AND plan->'streams'->'p'->>'indexDigest' IS NULL
		AND COALESCE((plan->'streams'->'p'->>'estimated')::boolean, false) = false`, playing.ID) != 1 {
		t.Error("the plan is not a re-encoded one, cut on a grid without an index digest")
	}
	// The picture made is H.264 at the signalled level, with square pixels.
	names := deploy.segmentNames(playing)
	init := deploy.segment(playing, names[0])
	first := deploy.segment(playing, names[1])
	for _, each := range []struct {
		name string
		got  answer
	}{{"init", init}, {"first segment", first}} {
		if each.got.status != http.StatusOK {
			t.Fatalf("%s: %d %s", each.name, each.got.status, each.got.body)
		}
	}
	if probed := probed(t, append(init.body, first.body...), "v:0", "stream=codec_name,level,width,height,sample_aspect_ratio"); probed != "h264,40,1920,1080,1:1" {
		t.Errorf("the made picture is %q, want h264,40,1920,1080,1:1", probed)
	}
	if deploy.count(`SELECT count(*) FROM transcode_jobs WHERE output_version = 10 AND spec->>'Level' = '40' AND spec->>'ToneMap' = 'smpte2084' AND spec->>'SourceCodec' = 'hevc'`) == 0 {
		t.Error("no job carries the level, the mapping and the film's codec")
	}
}

// Dolby Vision with no base picture of its own is refused, never re-encoded into
// wrong colours, and no job is queued for it.
func TestADolbyVisionFilmWithNoBasePictureIsNeverReEncoded(t *testing.T) {
	dv5 := hdrFilm(t, 5, 0)
	deploy := started(t, map[string][]byte{"Wrong Tide (2004).mp4": dv5})
	wantRefused(t, "Dolby Vision profile 5 on a phone", deploy.play(deploy.credential,
		map[string]any{"titleId": deploy.filmID("Wrong Tide"), "device": mp4Browser()}),
		http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Errorf("%d jobs were queued for a film with no base picture", jobs)
	}
}

// hdrFilm is a Dolby Vision film of the profile and compatibility, over a PQ base.
func hdrFilm(t *testing.T, profile, compat int) []byte {
	t.Helper()
	out := t.TempDir() + "/dv.mp4"
	if err := testenv.MakeHDRFilm(out, testenv.HDRFilm{Base: "pq", DVProfile: profile, DVCompat: compat, Seconds: 2}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A film whose index is over the reading limit: the picture the device plays
// still can't be sent unchanged, so it is re-encoded and the viewer is told the
// server couldn't send the picture as it is. The operator's log names the
// limit.
func TestAFilmWhoseIndexIsOverTheReadingLimitIsReEncodedAndSaysWhy(t *testing.T) {
	deploy := started(t, map[string][]byte{"Plain Tide (2004).mkv": stereo(t, ".mkv", "olive", 4)})
	titleID := deploy.filmID("Plain Tide")
	version := deploy.onlyVersion(titleID).ID
	deploy.sql(`UPDATE readings SET keyframe_state = 'over-limit', keyframe_limit = 'more than a reading takes',
		keyframes = '{}', video_end = NULL WHERE id = $1::uuid`, version)

	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	var got struct {
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()}), http.StatusCreated, &got)
	if got.How.Picture["sent"] != "re-encoded" || got.How.Picture["codec"] != "h264" || got.How.Picture["shown"] != "sdr" {
		t.Errorf("picture %v, want a re-encoded h264 shown sdr", got.How.Picture)
	}
	if strings.Join(got.How.Why, ",") != "container-not-played,picture-not-kept" {
		t.Errorf("why %v, want the container and picture-not-kept", got.How.Why)
	}
	if !strings.Contains(deploy.logs(), "index-over-limit") {
		t.Error("the log does not carry the cause, index-over-limit")
	}
	// The picture is made all the same: the index is no part of a re-encode.
	if first := deploy.segment(playing, deploy.segmentNames(playing)[1]); first.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", first.status, first.body)
	}
}

// A length the reading could only estimate: a stated duration 8 s past the real
// picture is the film's own end, not a failure, and the log says so. Nothing is
// counted against the film.
func TestAnEstimatedLengthEndingEightSecondsEarlyIsANormalEnd(t *testing.T) {
	deploy := started(t, map[string][]byte{"Short Tide (2004).mkv": stereo(t, ".mkv", "teal", 4)})
	titleID := deploy.filmID("Short Tide")
	version := deploy.onlyVersion(titleID).ID
	deploy.sql(`UPDATE readings SET keyframe_state = 'none', keyframes = '{}', video_end = NULL,
		tracks = jsonb_set(tracks, '{picture,lengthMs}', '12000') WHERE id = $1::uuid`, version)

	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->'streams'->'p'->>'estimated')::boolean`, playing.ID) != 1 {
		t.Error("the plan does not say the length was estimated")
	}
	// The job runs from the film's start, and its input ends before the last
	// playlist segment the estimate promised.
	if got := deploy.segment(playing, deploy.segmentNames(playing)[1]); got.status != http.StatusOK {
		t.Fatalf("a segment within the real picture: %d %s", got.status, got.body)
	}
	if deploy.count(`SELECT count(*) FROM copy_failures`) != 0 || deploy.count(`SELECT count(*) FROM conversion_stalls`) != 0 {
		t.Error("a normal end on an estimated length was counted against the film")
	}
	if !strings.Contains(deploy.logs(), "length was estimated") {
		t.Error("the log does not say the length was estimated")
	}
}

// A device that failed on a re-encode: the app naming the version is not sent
// another when the re-encode never played on, and is sent one again once a
// playback played past the start.
func TestADeviceThatFailedOnAReEncodedPictureIsNotSentAnother(t *testing.T) {
	deploy := started(t, map[string][]byte{"Warm Tide (2004).mp4": hdr1080(t, "maroon", 20)})
	titleID := deploy.filmID("Warm Tide")
	version := deploy.onlyVersion(titleID).ID
	named := with(mp4Browser(), "cannotPlay", []map[string]any{{"versionId": version, "trackId": nil}})

	failedAtOnce := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	deploy.report(deploy.credential, failedAtOnce.ID, failedAtOnce.StartMs)
	deploy.end(deploy.credential, failedAtOnce.ID)
	wantRefused(t, "a device whose re-encode never played on", deploy.play(deploy.credential,
		map[string]any{"titleId": titleID, "device": named}), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	playedOn := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	deploy.report(deploy.credential, playedOn.ID, playedOn.StartMs+20000)
	deploy.end(deploy.credential, playedOn.ID)
	deploy.playedConverted(map[string]any{"titleId": titleID, "device": named})
}

// No machine can hold the job at real time: Play says so, and the operator's
// line gives the job's cost and each machine's capacity.
func TestNoMachineFastEnoughAnswersMachinesTooSlow(t *testing.T) {
	deploy := started(t, map[string][]byte{"Tall Tide (2004).mp4": hdr1080(t, "navy", 2)},
		withSeams("JELLYSCALE_TEST_WORKER_CORES=0.5"))
	got := deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID("Tall Tide"), "device": mp4Browser()})
	wantRefused(t, "no machine holds the job", got, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
	if logs := deploy.logs(); !strings.Contains(logs, "no machine is fast enough") || !strings.Contains(logs, `"machines"`) {
		t.Errorf("the operator's line does not give the job and its machines: %s", logs)
	}
}

// A re-encode reads only the film it was given: a film replaced behind the
// reading by a playlist naming an address ends the playback as a failure and
// fetches nothing.
func TestAReEncodesFilmIsReadOnlyThroughItsOwnInput(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var reached atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			conn.Close()
		}
	}()
	t.Cleanup(func() { listener.Close() })

	const key = "Tall Tide (2004).mp4"
	deploy := started(t, map[string][]byte{key: hdr1080(t, "navy", 4)})
	titleID := deploy.filmID("Tall Tide")
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})

	// The same size and time, so the store takes it for the version that was read.
	film := filepath.Join(deploy.films, key)
	info, err := os.Stat(film)
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT10S" minBufferTime="PT1S" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">
<Period><AdaptationSet mimeType="video/mp4"><Representation id="1" bandwidth="1000"><BaseURL>http://%s/a.mp4</BaseURL></Representation></AdaptationSet></Period></MPD>
`, listener.Addr())
	crafted := manifest + strings.Repeat(" ", int(info.Size())-len(manifest))
	if err := os.WriteFile(film, []byte(crafted), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(film, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	name := deploy.segmentNames(playing)[1]
	waitFor(t, "the crafted film to end the playback", func() bool {
		return deploy.segment(playing, name).status == http.StatusGone
	})
	if got := reached.Load(); got != 0 {
		t.Errorf("the address the file names was reached %d times", got)
	}
}
