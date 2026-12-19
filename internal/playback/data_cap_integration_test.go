//go:build integration

package playback_test

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// detailed is a 640×360 H.264 film of noise, 12 s with a keyframe every 2 s and
// one stereo AAC track: a picture whose re-encode spends its whole ceiling, and
// whose own file is far heavier than the caps the checks ask for.
func detailed(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", "nullsrc=size=640x360:rate=24:duration=12,geq=lum='random(1)*255':cb=128:cr=128",
		"-f", "lavfi", "-i", "sine=duration=12", "-ac", "2", "-c:a", "aac",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
}

// mixedMotion is 16 s of 4 s still grey alternating with 3 s of temporal
// noise, in the requested size: a picture whose re-encode fills x264's
// two-second rate buffer on the easy parts and spends it on the hard ones. The
// seed keeps the same film on every runner.
func mixedMotion(t *testing.T, width, height int) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=gray:s=%dx%d:r=24:d=16,noise=alls=60:allf=t:all_seed=17:enable='gte(mod(t,7),4)'", width, height),
		"-f", "lavfi", "-i", "sine=duration=16", "-ac", "2", "-c:a", "aac",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
}

// A capped Play is re-encoded to the largest box its cap holds, even for a
// device that plays the film as it is, and every segment and every 4 s of what
// is delivered stays under the cap, from the start or from where it resumes.
// Two caps that snap to one box share its segments.
func TestACappedPlayIsReEncodedUnderTheCap(t *testing.T) {
	film := detailed(t)
	deploy := started(t, map[string][]byte{"Static Sea (2004).mp4": film})
	titleID := deploy.filmID("Static Sea")
	if fileBits := int64(len(film)) * 8 / 12; fileBits <= 2_000_000 {
		t.Fatalf("the film is %d bit/s, which a cap of 2 Mbit/s would hold as it is; the check needs more", fileBits)
	}
	var uncapped struct{ Delivery string }
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()}), http.StatusCreated, &uncapped)
	if uncapped.Delivery != "file" {
		t.Fatalf("without a cap the film plays %q, want file", uncapped.Delivery)
	}

	for _, c := range []struct {
		name                  string
		maxBitrate, startMs   int64
		wantWidth, wantHeight int
	}{
		// (640×360×6 + 192000) × 1.25 is 1 968 000: the 360 box, the film's own size.
		{"a cap that just holds the 360 box", 1_968_000, 0, 640, 360},
		// A resume starts its job mid-film; the segments before are made after it.
		{"a lower cap, resumed at 6 s", 1_500_000, 6000, 426, 238},
		// One under 1 968 000 holds only the 240 box, the film's shape inside it.
		{"a cap just under the 360 box", 1_967_999, 0, 426, 238},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got struct {
				converted
				How struct {
					Picture map[string]any `json:"picture"`
					Sound   map[string]any `json:"sound"`
					Why     []string       `json:"why"`
				} `json:"how"`
			}
			request := map[string]any{"titleId": titleID, "device": mp4Browser(), "maxBitrate": c.maxBitrate}
			if c.startMs > 0 {
				request["startMs"] = c.startMs
			}
			deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
			if got.StartMs != c.startMs {
				t.Errorf("started at %d, want %d", got.StartMs, c.startMs)
			}
			if got.Delivery != "hls" || got.How.Picture["sent"] != "re-encoded" ||
				got.How.Picture["width"] != float64(c.wantWidth) || got.How.Picture["height"] != float64(c.wantHeight) {
				t.Fatalf("played %s, picture %v; want hls re-encoded at %dx%d", got.Delivery, got.How.Picture, c.wantWidth, c.wantHeight)
			}
			if got.How.Sound["sent"] != "converted" || got.How.Sound["codec"] != "aac" {
				t.Errorf("sound %v, want converted to AAC", got.How.Sound)
			}
			if !slices.Contains(got.How.Why, "data-cap") || slices.Contains(got.How.Why, "sound-not-played") {
				t.Errorf("why %v, want data-cap and no sound-not-played", got.How.Why)
			}
			deploy.wantUnderCap(t, got.converted, c.maxBitrate)
		})
	}
	if hashes := deploy.count(`SELECT count(DISTINCT plan->'streams'->'p'->>'hash') FROM playbacks
		WHERE plan->'streams'->'p'->'spec'->>'Height' = '238'`); hashes != 1 {
		t.Errorf("the two caps that snap to the 240 box made %d specs, want 1", hashes)
	}
}

// The cap holds too for a film that is not encoder-saturating throughout:
// the still parts refill x264's rate buffer, which the noise then spends. Each
// box gets the same checks as the saturated film: every segment, and every 4 s
// of what is delivered, stays under the cap.
func TestACapHoldsForMixedMotion(t *testing.T) {
	for _, c := range []struct {
		name                  string
		width, height         int
		maxBitrate            int64
		wantWidth, wantHeight int
	}{
		{"a cap that just holds the 360 box", 640, 360, 1_968_000, 640, 360},
		{"a cap that just holds the 1080 box", 1920, 1080, 15_792_000, 1920, 1080},
	} {
		t.Run(c.name, func(t *testing.T) {
			film := mixedMotion(t, c.width, c.height)
			deploy := started(t, map[string][]byte{"Mixed Sea (2004).mp4": film})
			titleID := deploy.filmID("Mixed Sea")
			if fileBits := int64(len(film)) * 8 / 16; fileBits <= c.maxBitrate {
				t.Fatalf("the film is %d bit/s, which a cap of %d would hold as it is; the check needs more", fileBits, c.maxBitrate)
			}
			var uncapped struct{ Delivery string }
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()}), http.StatusCreated, &uncapped)
			if uncapped.Delivery != "file" {
				t.Fatalf("without a cap the film plays %q, want file", uncapped.Delivery)
			}
			var got struct {
				converted
				How struct {
					Picture map[string]any `json:"picture"`
					Sound   map[string]any `json:"sound"`
					Why     []string       `json:"why"`
				} `json:"how"`
			}
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser(), "maxBitrate": c.maxBitrate}), http.StatusCreated, &got)
			if got.Delivery != "hls" || got.How.Picture["sent"] != "re-encoded" ||
				got.How.Picture["width"] != float64(c.wantWidth) || got.How.Picture["height"] != float64(c.wantHeight) {
				t.Fatalf("played %s, picture %v; want hls re-encoded at %dx%d", got.Delivery, got.How.Picture, c.wantWidth, c.wantHeight)
			}
			if got.How.Sound["sent"] != "converted" || got.How.Sound["codec"] != "aac" {
				t.Errorf("sound %v, want converted to AAC", got.How.Sound)
			}
			if !slices.Contains(got.How.Why, "data-cap") || slices.Contains(got.How.Why, "sound-not-played") {
				t.Errorf("why %v, want data-cap and no sound-not-played", got.How.Why)
			}
			deploy.wantUnderCap(t, got.converted, c.maxBitrate)
		})
	}
}

// wantUnderCap fetches every segment of the playback and fails the check when
// one of them, its init segment counted with the first, takes more than the
// cap over its own length (4 s at the least), or any 4 s of what is delivered
// takes more than the cap.
func (deploy *rig) wantUnderCap(t *testing.T, playing converted, maxBitrate int64) {
	t.Helper()
	limit := maxBitrate * 4 / 8 // Bytes in 4 s.
	names := deploy.segmentNames(playing)
	lengths := deploy.segmentSeconds(playing)
	if len(lengths) != len(names)-1 {
		t.Fatalf("the playlist lists %d segments and %d lengths", len(names)-1, len(lengths))
	}
	init := deploy.segment(playing, names[0])
	if init.status != http.StatusOK {
		t.Fatalf("the init segment: %d %s", init.status, init.body)
	}
	type packet struct {
		at    float64
		bytes int64
	}
	var packets []packet
	for index, name := range names[1:] {
		got := deploy.segment(playing, name)
		if got.status != http.StatusOK {
			t.Fatalf("%s: %d %s", name, got.status, got.body)
		}
		delivered := int64(len(got.body))
		if index == 0 {
			delivered += int64(len(init.body))
		}
		held := int64(float64(maxBitrate) * max(4, lengths[index]) / 8)
		t.Logf("segment %d of %.1f s: %d bytes of %d", index, lengths[index], delivered, held)
		if delivered > held {
			t.Errorf("segment %d is %d bytes, over the cap's %d for its %.1f s", index, delivered, held, lengths[index])
		}
		// The segment's bytes beyond its packets' (its boxes, and the init
		// segment's) count at its first packet, so every window that reaches
		// into the segment pays for them.
		var payload int64
		first := len(packets)
		// A segment made after a copy's index proved wrong leads with its own init.
		content := got.body
		if !isInit(content) {
			content = append(slices.Clone(init.body), content...)
		}
		for _, line := range strings.Fields(packetsOf(t, content)) {
			at, size, _ := strings.Cut(line, ",")
			seconds, errAt := strconv.ParseFloat(at, 64)
			bytes, errSize := strconv.ParseInt(size, 10, 64)
			if errAt != nil || errSize != nil {
				t.Fatalf("ffprobe's packet line %q", line)
			}
			packets = append(packets, packet{seconds, bytes})
			payload += bytes
		}
		if first == len(packets) {
			t.Fatalf("segment %d has no packets", index)
		}
		packets[first].bytes += delivered - payload
	}
	slices.SortFunc(packets, func(left, right packet) int {
		switch {
		case left.at < right.at:
			return -1
		case left.at > right.at:
			return 1
		}
		return 0
	})
	var most, window int64
	end := 0
	for start := range packets {
		for end < len(packets) && packets[end].at < packets[start].at+4 {
			window += packets[end].bytes
			end++
		}
		most = max(most, window)
		window -= packets[start].bytes
	}
	t.Logf("the heaviest 4 s: %d bytes of %d", most, limit)
	if most > limit {
		t.Errorf("the heaviest 4 s delivered is %d bytes, over the cap's %d", most, limit)
	}
}

// packetsOf is every packet of a segment, picture and sound, as "time,bytes"
// lines on the stream's clock.
func packetsOf(t *testing.T, content []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "segment.mp4")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=dts_time,size", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	return string(out)
}

// A cap that can't be held is refused, never played over: data-cap-not-met
// where the film would play without it, track-unavailable where the device
// takes no stereo AAC, and device-cannot-play where it can't play the film
// even without the cap. The operator's log says the cap's cause. A cap under 1
// is invalid, and identity's smallest cap is the one Play holds.
func TestACapThatCannotBeHeldIsRefused(t *testing.T) {
	deploy := started(t, map[string][]byte{"Static Sea (2004).mp4": detailed(t)})
	titleID := deploy.filmID("Static Sea")
	noAAC := with(mp4Browser(), "audio", []map[string]any{{"codec": "opus", "maxChannels": 2}})
	noMP4 := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": true, "subtitles": []string{}})
	for _, c := range []struct {
		name       string
		device     map[string]any
		maxBitrate int64
		reason     string
		cause      string // "" when no cap is to blame.
	}{
		// (426×240×6 + 192000) × 1.25 is 1 006 800.
		{"under the smallest box", mp4Browser(), 1_006_799, "data-cap-not-met", "the viewer's data cap is under the smallest re-encode with its sound and headroom"},
		{"on a device that plays the file but takes no stream", phone(), 4_000_000, "data-cap-not-met", "the viewer asked for a data cap, which the film's own picture was not shown to hold, and this film is not re-encoded for this device"},
		{"on a device that takes no stereo AAC", noAAC, 4_000_000, "track-unavailable", "the viewer asked for a data cap, which converts the sound to stereo AAC, and this device doesn't take that over HLS"},
		{"on a device that can't play the film at all", noMP4, 4_000_000, "device-cannot-play", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantRefused(t, c.name, deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": c.device, "maxBitrate": c.maxBitrate}),
				http.StatusUnprocessableEntity, c.reason, "choose-another")
			if c.cause != "" {
				deploy.wantFix(deploy.wantLogged("a Play was refused", map[string]any{"title": titleID, "reason": c.reason, "cause": c.cause}))
			}
		})
	}
	wantRefused(t, "a cap of 0", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser(), "maxBitrate": 0}),
		http.StatusBadRequest, "invalid-request", "update-app")
	if playbacks, jobs := deploy.count(`SELECT count(*) FROM playbacks`), deploy.count(`SELECT count(*) FROM transcode_jobs`); playbacks != 0 || jobs != 0 {
		t.Errorf("refused caps left %d playbacks and %d jobs", playbacks, jobs)
	}
	var identity struct {
		Versions []struct {
			OptionalFields map[string][]string         `json:"optionalFields"`
			Minimums       map[string]map[string]int64 `json:"minimums"`
		} `json:"versions"`
	}
	deploy.decode(fetch(t, deploy.base, "/api", nil), http.StatusOK, &identity)
	if len(identity.Versions) != 1 || !slices.Contains(identity.Versions[0].OptionalFields["startPlayback"], "maxBitrate") {
		t.Fatalf("identity's optional fields are %+v, want startPlayback to take maxBitrate", identity.Versions)
	}
	least := identity.Versions[0].Minimums["startPlayback"]["maxBitrate"]
	wantRefused(t, "one under identity's smallest cap", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser(), "maxBitrate": least - 1}),
		http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")
	var held struct{ Delivery string }
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser(), "maxBitrate": least}), http.StatusCreated, &held)
	if held.Delivery != "hls" {
		t.Errorf("identity's smallest cap %d plays %q, want hls", least, held.Delivery)
	}
}
