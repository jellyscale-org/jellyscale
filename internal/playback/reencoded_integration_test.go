//go:build integration

package playback_test

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"jellyscale/internal/spec"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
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

// hevcSDR is a phone's box that also decodes HEVC Main 10, in no HDR range: a
// picture it takes in everything but its range.
func hevcSDR() map[string]any {
	return with(mp4Browser(), "video", append([]map[string]any{{
		"codec": "hevc", "profiles": []string{"main-10"}, "maxLevel": 153,
		"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
		"ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{},
	}}, phone()["video"].([]map[string]any)...))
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
		// The range is the reason here, unlike a Dolby Vision profile 7 film copied with its layers removed.
		{"a device that decodes HEVC and shows no HDR", hevcSDR(), 1920, 1080, "avc1.640028", []string{"range-not-played", "standard-range"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got struct {
				ID       string `json:"id"`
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
				picture["hdr"] != "hdr10" || picture["shown"] != "sdr" || picture["rangePreservation"] != "range-conversion" ||
				picture["filmCodec"] != "hevc" || picture["filmWidth"] != float64(1920) || picture["filmHeight"] != float64(1080) {
				t.Errorf("picture %v, want h264 %dx%d, hdr10 shown sdr with its range converted, film hevc 1920x1080", picture, c.wantWidth, c.wantHeight)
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
			// End this subtest's unfetched playback so its reserved worker
			// capacity is freed before the next subtest starts another spec on
			// a 2-core runner.
			if ended := deploy.end(deploy.credential, got.ID); ended.status != http.StatusNoContent {
				t.Fatalf("end playback: %d %s", ended.status, ended.body)
			}
		})
	}

	// The plan says it is an encode cut on a grid, with no index digest, and the
	// job it asks for is this release's output at the level and mapping the
	// picture needs.
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->>'revision')::int = 2
		AND (plan->>'reencoded')::boolean AND plan->'streams'->'v'->>'indexDigest' IS NULL
		AND COALESCE((plan->'streams'->'v'->>'estimated')::boolean, false) = false`, playing.ID) != 1 {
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
	if deploy.count(`SELECT count(*) FROM transcode_jobs WHERE output_version = $1 AND spec->>'Level' = '40' AND spec->>'ToneMap' = 'smpte2084' AND spec->>'SourceCodec' = 'hevc'`, spec.OutputVersion) == 0 {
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
	if err := testenv.MakeHDRFilm(out, testenv.HDRFilm{Base: "pq", DVProfile: profile, DVCompat: compat, DVEnhancement: profile == 7, Seconds: 2}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// hdr4k is a 4K HEVC Main 10 film in HDR10 (base "pq") or HLG, with one stereo AAC track: a picture a phone can't
// show, and one whose decode and tone map cost the 4K HDR price.
func hdr4k(t *testing.T, base string, seconds int) []byte {
	t.Helper()
	params := "colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400"
	if base == "hlg" {
		params = "colorprim=bt2020:colormatrix=bt2020nc:transfer=arib-std-b67"
	}
	picture := func(seconds int) string {
		return fmt.Sprintf("color=c=navy:size=3840x2160:rate=24:duration=%d", seconds)
	}
	encode := []string{"-pix_fmt", "yuv420p10le", "-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:" + params}
	sound := fmt.Sprintf("sine=duration=%d", seconds)
	if seconds <= 10 {
		return made(t, ".mp4", slices.Concat([]string{"-f", "lavfi", "-i", picture(seconds), "-f", "lavfi", "-i", sound,
			"-map", "0:v", "-map", "1:a"}, encode, []string{"-c:a", "aac"})...)
	}
	// libx265 needs minutes for a long 4K clip, near the bound on making a fixture. The picture is one flat colour
	// with a key frame every 2 s, so 2 s of it are encoded and repeated. The repeated piece has no sound: its
	// priming samples would put a gap in the timestamps at each repeat.
	piece := filepath.Join(t.TempDir(), "piece.mp4")
	if err := os.WriteFile(piece, made(t, ".mp4", slices.Concat([]string{"-f", "lavfi", "-i", picture(2)}, encode)...), 0o600); err != nil {
		t.Fatal(err)
	}
	return made(t, ".mp4", "-stream_loop", "-1", "-i", piece, "-f", "lavfi", "-i", sound, "-map", "0:v", "-map", "1:a",
		"-c:v", "copy", "-frames:v", strconv.Itoa(24*seconds), "-tag:v", "hvc1", "-c:a", "aac")
}

// A 4K HEVC Main 10 film in HDR10 or HLG is re-encoded and tone mapped to SDR: the picture made is H.264 High at the
// level the output needs, with BT.709 primaries, transfer and matrix, and the plan and job say the output version and
// the mapping. A build that skips the mapping leaves the picture in BT.2020/PQ or HLG, and one that ignores the level
// signals another in the SPS.
func TestA4KHevcFilmInHDR10OrHLGIsReEncodedAndToneMappedToSDR(t *testing.T) {
	films := map[string][]byte{
		"Steep Tide (2004).mp4": hdr4k(t, "pq", 2),
		"Hazy Tide (2004).mp4":  hdr4k(t, "hlg", 2),
	}
	for _, c := range []struct {
		name, film, title, transfer string
	}{
		{"pq", "Steep Tide (2004).mp4", "Steep", "smpte2084"},
		{"hlg", "Hazy Tide (2004).mp4", "Hazy", "arib-std-b67"},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Eight CPUs with a ceiling of four: the worker starts at its ceiling, above the 3.6 the job costs.
			deploy := started(t, map[string][]byte{c.film: films[c.film]},
				withOptions(rigOptions{maxProcs: 8, workerCores: 4}))
			titleID := deploy.filmID(c.title + " Tide")
			playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
			master := fetch(t, deploy.base, playing.Link, nil)
			if master.status != http.StatusOK {
				t.Fatalf("the master playlist: %d %s", master.status, master.body)
			}
			for _, want := range []string{`CODECS="avc1.640028,mp4a.40.2"`, "RESOLUTION=1920x1080", "VIDEO-RANGE=SDR"} {
				if !strings.Contains(string(master.body), want) {
					t.Errorf("the master playlist lacks %q: %s", want, master.body)
				}
			}
			names := deploy.segmentNames(playing)
			init := deploy.segment(playing, names[0])
			first := deploy.segment(playing, names[1])
			if init.status != http.StatusOK || first.status != http.StatusOK {
				t.Fatalf("the init and first segment: %d %s / %d %s", init.status, init.body, first.status, first.body)
			}
			made := append(append([]byte{}, init.body...), first.body...)
			got := probed(t, made, "v:0", "stream=codec_name,level,width,height,color_primaries,color_transfer,color_space")
			if got != "h264,40,1920,1080,bt709,bt709,bt709" {
				t.Errorf("the picture made is %q, want h264 at level 40, 1920x1080, BT.709 primaries, transfer and matrix", got)
			}
			if deploy.count(`SELECT count(*) FROM transcode_jobs WHERE output_version = $1 AND spec->>'Level' = '40'
				AND spec->>'ToneMap' = $2 AND spec->>'SourceCodec' = 'hevc' AND spec->>'SourceHeight' = '2160'`, spec.OutputVersion, c.transfer) == 0 {
				t.Errorf("no job carries the output version, level 40, the %s mapping and its 4K source", c.transfer)
			}
		})
	}
}

// blocked is a 12 second HEVC film of red, then green, then blue, four seconds each, with one AAC track: a film whose
// picture a phone can't show, so it is re-encoded, and whose colour tells which four second block a segment starts in.
func blocked(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", "color=c=red:size=640x360:rate=24:duration=4",
		"-f", "lavfi", "-i", "color=c=lime:size=640x360:rate=24:duration=4",
		"-f", "lavfi", "-i", "color=c=blue:size=640x360:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=duration=12",
		"-filter_complex", "[0:v][1:v][2:v]concat=n=3:v=1:a=0[v]",
		"-map", "[v]", "-map", "3:a", "-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error", "-c:a", "aac")
}

// A seek into a re-encoded film gives the right first frame and sound: 9 s in, the player is sent the segment the
// fixed grid starts at 8 s, and that segment begins with the film's blue block and its sound at 8 s, not the red block
// at 0. A build whose restart seeks to the wrong frame begins with another block.
func TestASeekIntoAReEncodedFilmGivesTheRightFirstFrameAndSound(t *testing.T) {
	deploy := started(t, map[string][]byte{"Deep Tide (2004).mp4": blocked(t)})
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Deep Tide"), "startMs": 9000, "device": mp4Browser()})
	if playing.StartMs != 9000 || playing.StreamStartMs == nil || *playing.StreamStartMs != 0 {
		t.Fatalf("the answer starts at %d ms with the stream at %v, want 9000 and 0", playing.StartMs, playing.StreamStartMs)
	}
	names := deploy.segmentNames(playing)
	if len(names) != 4 {
		t.Fatalf("the playlist lists %d names, want the init and 3 segments", len(names))
	}
	init := deploy.segment(playing, names[0])
	beginning := deploy.segment(playing, names[1])
	second := deploy.segment(playing, names[3]) // The segment from 8 s, the one holding 9 s.
	if init.status != http.StatusOK || beginning.status != http.StatusOK || second.status != http.StatusOK {
		t.Fatalf("the init, the first segment and the one at 8 s: %d / %d / %d %s", init.status, beginning.status, second.status, second.body)
	}
	start := sentOf(t, append(append([]byte{}, init.body...), beginning.body...))
	sent := sentOf(t, append(append([]byte{}, init.body...), second.body...))
	if math.Abs((sent.firstFrame-start.firstFrame)-8) > 1.0/24 {
		t.Errorf("the segment starts its picture %.3f s after the first, want 8 s", sent.firstFrame-start.firstFrame)
	}
	if len(sent.sound) == 0 || len(start.sound) == 0 || math.Abs((sent.sound[0]-start.sound[0])-8) > 0.1 {
		t.Errorf("the segment's sound starts %.3f s after the first, want 8 s", sent.sound[0]-start.sound[0])
	}
	red, green, blue := firstFrameColour(t, append(append([]byte{}, init.body...), beginning.body...))
	if red < 2*green || red < 2*blue {
		t.Errorf("the first frame is rgb(%d, %d, %d), want the red block at 0 s", red, green, blue)
	}
	red, green, blue = firstFrameColour(t, append(append([]byte{}, init.body...), second.body...))
	if blue < 2*red || blue < 2*green {
		t.Errorf("the frame at 8 s is rgb(%d, %d, %d), want the blue block", red, green, blue)
	}
}

// firstFrameColour is the mean red, green and blue of the first picture in content, 0 to 255.
func firstFrameColour(t *testing.T, content []byte) (red, green, blue int) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "frame.mp4")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", file, "-frames:v", "1",
		"-f", "rawvideo", "-pix_fmt", "rgb24", "-").Output()
	if err != nil {
		t.Fatalf("decoding the first frame: %v", err)
	}
	if len(raw) < 3 {
		t.Fatal("the first frame holds no pixels")
	}
	var sum [3]int
	for at := 0; at+2 < len(raw); at += 3 {
		sum[0], sum[1], sum[2] = sum[0]+int(raw[at]), sum[1]+int(raw[at+1]), sum[2]+int(raw[at+2])
	}
	pixels := len(raw) / 3
	return sum[0] / pixels, sum[1] / pixels, sum[2] / pixels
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
	if got.How.Picture["sent"] != "re-encoded" || got.How.Picture["codec"] != "h264" || got.How.Picture["shown"] != "sdr" ||
		got.How.Picture["rangePreservation"] != "full-preservation" {
		t.Errorf("picture %v, want a re-encoded h264 shown sdr that keeps the film's own range", got.How.Picture)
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

// A film whose re-encode kept stalling at one place is not offered again: Play refuses it device-cannot-play and the
// operator's log says it kept stalling, until the file changes. Nothing is queued for it.
func TestAFilmThatKeptStallingAtOnePlaceIsNotOfferedAgain(t *testing.T) {
	deploy := started(t, map[string][]byte{"Stuck Tide (2004).mp4": hdr1080(t, "navy", 2)})
	titleID := deploy.filmID("Stuck Tide")
	version := deploy.onlyVersion(titleID).ID
	// Three counted stalls at the place 8 s, as a worker's evidence leaves them.
	deploy.sql(`INSERT INTO conversion_stalls (copy_id, token, start_ms, attempts)
		SELECT m.id, m.object_etag, 8000, 3 FROM media_sources m JOIN readings r ON r.media_source_id = m.id WHERE r.id = $1::uuid`, version)

	wantRefused(t, "a film that kept stalling at one place", deploy.play(deploy.credential,
		map[string]any{"titleId": titleID, "device": mp4Browser()}),
		http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Errorf("%d jobs were queued for a film that kept stalling", jobs)
	}
	if !strings.Contains(deploy.logs(), "kept stalling at one place") {
		t.Error("the operator's log does not say the re-encode kept stalling")
	}
}

// A film whose keyframe index was found wrong keeps its measured picture end: the index is gone, but the end read
// from the packets is not, so the re-encode is cut over the picture's own length and no log calls it estimated. The
// fixture states 12 s while the picture measures 4 s, so a build that ties the measurement to keyframe_state='read'
// takes the stated length and plans three segments instead of one.
func TestAFilmWhoseIndexIsFoundWrongKeepsItsMeasuredEnd(t *testing.T) {
	deploy := started(t, map[string][]byte{"Held Tide (2004).mkv": stereo(t, ".mkv", "olive", 4)})
	titleID := deploy.filmID("Held Tide")
	version := deploy.onlyVersion(titleID).ID
	// What DropKeyframes leaves: no index, the old one kept aside, and video_end still measured from the packets.
	deploy.sql(`UPDATE readings SET keyframe_state = 'none', keyframes = '{}', dropped_keyframes = keyframes,
		tracks = jsonb_set(tracks, '{picture,lengthMs}', '12000') WHERE id = $1::uuid`, version)
	if deploy.count(`SELECT count(*) FROM readings WHERE id = $1::uuid AND video_end IS NOT NULL AND cardinality(keyframes) = 0`, version) != 1 {
		t.Fatal("the fixture has no measured end without an index")
	}

	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((plan->'streams'->'v'->>'estimated')::boolean, false)`, playing.ID) != 0 {
		t.Error("the plan says the length was estimated, though the picture's end was measured")
	}
	// The plan is cut over the measured 4 s, not the stated 12 s.
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid
		AND (plan->'streams'->'v'->>'lengthMs')::bigint BETWEEN 3900 AND 4100`, playing.ID) != 1 {
		t.Error("the plan's length is not the picture's measured end")
	}
	if names := deploy.segmentNames(playing); len(names) != 2 {
		t.Errorf("the playlist lists %d names, want the init and one segment over 4 s", len(names))
	}
	if strings.Contains(deploy.logs(), "length was estimated") {
		t.Error("the log says the length was estimated, though the picture's end was measured")
	}
	if deploy.count(`SELECT count(*) FROM transcode_jobs WHERE output_version = $1 AND COALESCE((spec->>'Estimated')::boolean, false)`, spec.OutputVersion) != 0 {
		t.Error("the job carries an estimated length, though the picture's end was measured")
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
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->'streams'->'v'->>'estimated')::boolean`, playing.ID) != 1 {
		t.Error("the plan does not say the length was estimated")
	}
	// The job runs from the film's start, and its input ends before the last
	// playlist segment the estimate promised.
	if got := deploy.segment(playing, deploy.segmentNames(playing)[1]); got.status != http.StatusOK {
		t.Fatalf("a segment within the real picture: %d %s", got.status, got.body)
	}
	// Wait for ffmpeg's exit and final job row so logs and failure tables reflect the finished run.
	servertest.WaitUntil(t, "estimated-length transcode job to finish", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
	})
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
		withOptions(rigOptions{workerCores: 0.5}))
	titleID := deploy.filmID("Tall Tide")
	got := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	wantRefused(t, "no machine holds the job", got, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
	deploy.wantFix(deploy.wantLogged("a Play was refused", map[string]any{"title": titleID, "version": deploy.onlyVersion(titleID).ID,
		"reason": "machines-too-slow", "cause": "no machine, or pair of machines, makes it as fast as it is watched"}))
	if got := deploy.count("SELECT count(*) FROM playbacks"); got != 0 {
		t.Errorf("a refused Play left %d playbacks", got)
	}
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
