//go:build integration

package playback_test

import (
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

// A capped Play is re-encoded to the largest box its cap holds, even for a
// device that plays the film as it is, and every segment and every 4 s of what
// is delivered stays under the cap.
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
		maxBitrate            int64
		wantWidth, wantHeight int
	}{
		// (640×360×6 + 192000) × 1.25 is 1 968 000: the 360 box, the film's own size.
		{"a cap that just holds the 360 box", 1_968_000, 640, 360},
		// One under it holds only the 240 box, the film's shape inside it.
		{"a cap just under the 360 box", 1_967_999, 426, 238},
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
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser(), "maxBitrate": c.maxBitrate}),
				http.StatusCreated, &got)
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
// one of them, its init segment counted with the first, or any 4 s of what is
// delivered, takes more than the cap.
func (deploy *rig) wantUnderCap(t *testing.T, playing converted, maxBitrate int64) {
	t.Helper()
	limit := maxBitrate * 4 / 8 // Bytes in 4 s.
	names := deploy.segmentNames(playing)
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
		t.Logf("segment %d: %d bytes of %d", index, delivered, limit)
		if delivered > limit {
			t.Errorf("segment %d is %d bytes, over the cap's %d", index, delivered, limit)
		}
		// The segment's bytes beyond its packets' (its boxes, and the init
		// segment's) count at its first packet, so every window that reaches
		// into the segment pays for them.
		var payload int64
		first := len(packets)
		for _, line := range strings.Fields(packetsOf(t, append(slices.Clone(init.body), got.body...))) {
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

// A cap no re-encode holds, and a cap on a device that takes no stream, are
// refused device-cannot-play, never played over the cap, and the operator's log
// says why. A cap under 1 is invalid.
func TestACapThatCannotBeHeldIsRefused(t *testing.T) {
	deploy := started(t, map[string][]byte{"Static Sea (2004).mp4": detailed(t)})
	titleID := deploy.filmID("Static Sea")
	for _, c := range []struct {
		name       string
		device     map[string]any
		maxBitrate int64
		cause      string
	}{
		// (426×240×6 + 192000) × 1.25 is 1 006 800.
		{"under the smallest box", mp4Browser(), 1_006_799, "the viewer's data cap is under the smallest re-encode with its sound and headroom"},
		{"on a device that takes no stream", phone(), 4_000_000, "the viewer asked for a data cap, which only a re-encode holds, and this film is not re-encoded for this device"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantRefused(t, c.name, deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": c.device, "maxBitrate": c.maxBitrate}),
				http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
			deploy.wantFix(deploy.wantLogged("a Play was refused", map[string]any{"title": titleID, "reason": "device-cannot-play", "cause": c.cause}))
		})
	}
	wantRefused(t, "a cap of 0", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser(), "maxBitrate": 0}),
		http.StatusBadRequest, "invalid-request", "update-app")
	if playbacks, jobs := deploy.count(`SELECT count(*) FROM playbacks`), deploy.count(`SELECT count(*) FROM transcode_jobs`); playbacks != 0 || jobs != 0 {
		t.Errorf("refused caps left %d playbacks and %d jobs", playbacks, jobs)
	}
	var identity struct {
		Versions []struct {
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	deploy.decode(fetch(t, deploy.base, "/api", nil), http.StatusOK, &identity)
	if len(identity.Versions) != 1 || !slices.Contains(identity.Versions[0].OptionalFields["startPlayback"], "maxBitrate") {
		t.Errorf("identity's optional fields are %+v, want startPlayback to take maxBitrate", identity.Versions)
	}
}
