//go:build integration

package playback_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A cap is a limit on what is delivered, not an order to re-encode: a film
// whose measured peak, with a quarter's headroom, is under the cap is delivered
// as the file or with its picture copied. What was not measured, or is over the
// maxBitrate, is re-encoded as before.

// cappedPlay is a Play answer under a maxBitrate, with what these checks read of how
// the film is delivered.
type cappedPlay struct {
	converted
	How struct {
		Picture map[string]any `json:"picture"`
		Sound   map[string]any `json:"sound"`
		Why     []string       `json:"why"`
	} `json:"how"`
	RenditionID string `json:"renditionId"`
}

func (deploy *rig) playCapped(titleID string, device map[string]any, maxBitrate int64) cappedPlay {
	deploy.t.Helper()
	var got cappedPlay
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": device, "maxBitrate": maxBitrate}), http.StatusCreated, &got)
	return got
}

// wantDelivered fails the check unless the Play is delivered as delivery with
// its picture as sent, and its why names the cap exactly when dataCap says.
func (got cappedPlay) wantDelivered(t *testing.T, delivery, picture string, dataCap bool) {
	t.Helper()
	if got.Delivery != delivery || got.How.Picture["sent"] != picture {
		t.Fatalf("delivered %s with the picture %v, want %s with it %s", got.Delivery, got.How.Picture, delivery, picture)
	}
	if slices.Contains(got.How.Why, "data-cap") != dataCap {
		t.Errorf("why %v, want data-cap: %t", got.How.Why, dataCap)
	}
}

// wantRange fails the check unless the Play's picture says it kept kept of the
// film's own range.
func (got cappedPlay) wantRange(t *testing.T, kept string) {
	t.Helper()
	if got.How.Picture["rangePreservation"] != kept {
		t.Errorf("the picture keeps %v of the film's range, want %q", got.How.Picture["rangePreservation"], kept)
	}
}

// playOriginal asks for the film's original rendition under the cap.
func (deploy *rig) playOriginal(titleID string, maxBitrate int64) answer {
	deploy.t.Helper()
	return deploy.play(deploy.credential, map[string]any{"titleId": titleID, "renditionId": "original", "maxBitrate": maxBitrate, "device": mp4Browser()})
}

// wantOriginalDelivered fails the check unless the original under the cap is
// played over delivery with its picture as it is.
func (deploy *rig) wantOriginalDelivered(titleID string, maxBitrate int64, delivery string, dataCap bool) {
	t := deploy.t
	t.Helper()
	var got cappedPlay
	deploy.decode(deploy.playOriginal(titleID, maxBitrate), http.StatusCreated, &got)
	got.wantDelivered(t, delivery, "as-it-is", dataCap)
	if got.RenditionID != "original" || got.Delivery != delivery {
		t.Errorf("renditionId=%q delivery=%q, want original over %s", got.RenditionID, got.Delivery, delivery)
	}
}

// wantOriginalRefused fails the check unless the original under the cap is
// refused as data-cap-not-met, with the operator's line naming cause.
func (deploy *rig) wantOriginalRefused(titleID string, maxBitrate int64, cause string) {
	t := deploy.t
	t.Helper()
	wantRefused(t, "the original", deploy.playOriginal(titleID, maxBitrate), http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")
	deploy.wantFix(deploy.wantLogged("a Play was refused", map[string]any{"title": titleID, "reason": "data-cap-not-met", "cause": cause}))
}

// weighHeavy makes every film one whose heaviest 4 s, counted exactly, is over
// any cap these checks ask for.
func (deploy *rig) weighHeavy() {
	deploy.t.Helper()
	deploy.sql(`UPDATE readings SET peak_bps = 90000000, video_peak_bps = 88000000, init_bytes = 100, peak_exact = true`)
}

// capResults is how many Plays under a cap the api counted for each result.
func (deploy *rig) capResults() map[string]float64 {
	deploy.t.Helper()
	body := deploy.apiMetrics()
	results := map[string]float64{}
	for _, result := range []string{"file", "copy", "prepared", "unmeasured", "counting", "over_cap", "no_copy"} {
		if count := series(deploy.t, body, fmt.Sprintf(`jellyscale_play_capped_total{result=%q}`, result)); count != 0 {
			results[result] = count
		}
	}
	return results
}

// wantNotSentBecause fails the check unless a log line tells the operator why a
// capped film's own picture was not sent, which the viewer sees only as a
// re-encode or a refusal.
func (deploy *rig) wantNotSentBecause(why string) {
	deploy.t.Helper()
	for _, text := range strings.Split(deploy.logs(), "\n") {
		var line map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(text)), &line) == nil &&
			line["msg"] == "a capped film's own picture is not sent" && line["why"] == why {
			return
		}
	}
	deploy.t.Errorf("no log line says a capped film's own picture was not sent because %q", why)
}

func wantResults(t *testing.T, got, want map[string]float64) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the api counted capped Plays as %v, want %v", got, want)
	}
}

// A film whose heaviest 4 s, with a quarter's headroom, is under the cap is
// delivered as it is: the file when its start is no more than a segment's worth
// of the maxBitrate, else its picture copied over HLS. A film whose peak is over the
// maxBitrate, or was never measured, is re-encoded.
func TestACappedPlayDeliversTheFilmItselfWhereItsPeakFitsTheCap(t *testing.T) {
	deploy := started(t, map[string][]byte{"Calm Sea (2004).mp4": stereo(t, ".mp4", "gray", 12)}, withMetrics())
	titleID := deploy.filmID("Calm Sea")
	const maxBitrate = 1_500_000
	if peak := deploy.count(`SELECT peak_bps FROM readings WHERE peak_exact`); peak <= 0 || peak*125 > maxBitrate*100 {
		t.Fatalf("the film's heaviest 4 s is %d bit/s; the check needs a film a cap of %d holds with a quarter's headroom", peak, maxBitrate)
	}

	t.Run("as the file", func(t *testing.T) {
		got := deploy.playCapped(titleID, mp4Browser(), maxBitrate)
		got.wantDelivered(t, "file", "as-it-is", false)
		if got.How.Sound["sent"] != "as-it-is" {
			t.Errorf("sound %v, want as it is", got.How.Sound)
		}
		if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
			t.Errorf("the file was made into %d jobs, want none", jobs)
		}
	})

	t.Run("with its picture copied when its start is heavy", func(t *testing.T) {
		// An init segment over what the cap sends in 4 s delays the first frame.
		deploy.sql(`UPDATE readings SET init_bytes = 5000000`)
		got := deploy.playCapped(titleID, mp4Browser(), maxBitrate)
		got.wantDelivered(t, "hls", "as-it-is", true)
	})

	t.Run("re-encoded when its peak is over the cap", func(t *testing.T) {
		deploy.sql(`UPDATE readings SET init_bytes = 100, peak_bps = 9000000, video_peak_bps = 8800000`)
		got := deploy.playCapped(titleID, mp4Browser(), maxBitrate)
		got.wantDelivered(t, "hls", "re-encoded", true)
		deploy.wantUnderCap(t, got.converted, maxBitrate)
		deploy.wantNotSentBecause("over_cap")
	})

	t.Run("re-encoded when its peak was not measured", func(t *testing.T) {
		deploy.sql(`UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`)
		got := deploy.playCapped(titleID, mp4Browser(), maxBitrate)
		got.wantDelivered(t, "hls", "re-encoded", true)
		deploy.wantNotSentBecause("unmeasured")
	})

	wantResults(t, deploy.capResults(), map[string]float64{"file": 1, "copy": 1, "over_cap": 1, "unmeasured": 1})
}

// The cap is held over the heaviest 4 s of a film, not over its average: a film
// that is light but for 3 s of noise is far under the cap on average and is
// re-encoded all the same.
func TestACappedPlayIsHeldToTheHeaviestFourSecondsNotTheAverage(t *testing.T) {
	film := burst(t)
	deploy := started(t, map[string][]byte{"Sudden Sea (2004).mp4": film}, withMetrics())
	titleID := deploy.filmID("Sudden Sea")
	const maxBitrate = 2_000_000
	average := int64(len(film)) * 8 / 40
	peak := int64(deploy.count(`SELECT peak_bps FROM readings WHERE peak_exact`))
	if average*125 > maxBitrate*100 || peak*125 <= maxBitrate*100 {
		t.Fatalf("the film is %d bit/s on average and %d bit/s over its heaviest 4 s; the check needs a cap of %d to hold the average and not the peak", average, peak, maxBitrate)
	}

	got := deploy.playCapped(titleID, mp4Browser(), maxBitrate)
	got.wantDelivered(t, "hls", "re-encoded", true)
	deploy.wantUnderCap(t, got.converted, maxBitrate)
	wantResults(t, deploy.capResults(), map[string]float64{"over_cap": 1})
}

// A copy kept under a cap is segments of the film's own keyframes, 4 s to 12 s
// long: each holds the cap over its own length, and every 4 s of the stream
// holds it too.
func TestAKeptCopysSegmentsHoldTheCapOverTheirOwnLength(t *testing.T) {
	deploy := started(t, map[string][]byte{"Slow Sea (2004).mp4": slowGOP(t)})
	titleID := deploy.filmID("Slow Sea")
	peak := int64(deploy.count(`SELECT peak_bps FROM readings WHERE peak_exact`))
	maxBitrate := peak*125/100 + 1 // The least cap that holds the film's heaviest 4 s with a quarter's headroom.
	if peak <= 0 || maxBitrate < 1_100_000 {
		t.Fatalf("the film's heaviest 4 s is %d bit/s; the check needs a film that holds a cap over identity's smallest", peak)
	}
	// The film starts as a file under this cap; a heavy start has it copied.
	deploy.sql(`UPDATE readings SET init_bytes = 100000000`)

	got := deploy.playCapped(titleID, mp4Browser(), maxBitrate)
	got.wantDelivered(t, "hls", "as-it-is", true)
	if longest := slices.Max(deploy.segmentSeconds(got.converted)); longest <= 4 {
		t.Fatalf("the longest segment is %.1f s; the check needs one that a 4 s limit would not hold", longest)
	}
	deploy.wantUnderCap(t, got.converted, maxBitrate)
}

// boundOverCapMKV is a 12 s H.264/AAC MKV with a 1 MiB attachment ahead of
// the first Cluster: its Cue bound exceeds 1.5 Mb/s (with 25% headroom) while
// its exact packet peak fits well under it.
func boundOverCapMKV(t *testing.T) []byte {
	t.Helper()
	attach := filepath.Join(t.TempDir(), "font.bin")
	if err := os.WriteFile(attach, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=gray:size=320x180:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=duration=12", "-ac", "2", "-c:a", "aac",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-attach", attach, "-metadata:s:t:0", "mimetype=application/octet-stream")
}

// A disk Matroska film whose Cue bound is over the cap is counted automatically
// in the background, so its very first capped Play copies the original picture
// without re-encoding. When a reading still holds a loose Cue bound over the cap
// (as on object storage before a Play asks), Play re-encodes and queues the
// count, and the next Play copies once the count finishes.
func TestACappedPlayOfAMatroskaFilmAsksForItsPacketsToBeCountedOnlyWhenItsCuesAreOverTheCap(t *testing.T) {
	film := boundOverCapMKV(t)
	const maxBitrate = 1_500_000
	// Verify before starting the server that the Cue bound alone fails the cap.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bound.mkv"), film, 0o600); err != nil {
		t.Fatal(err)
	}
	films := store.NewPosix(dir)
	obj, err := films.Stat(context.Background(), "bound.mkv")
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ReadFilm(context.Background(), films, obj, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if probe.Peak.Exact || !probe.Peak.Measured() || spec.CapHolds(maxBitrate, probe.Peak.Bps) {
		t.Fatalf("fixture Cue bound %+v must be non-exact and OVER the %d cap", probe.Peak, maxBitrate)
	}

	deploy := started(t, map[string][]byte{"Cued Sea (2004).mkv": film}, withMetrics())
	titleID := deploy.filmID("Cued Sea")

	// On disk, the eager background peak scan finishes automatically with no
	// QueueScan call, so the very first capped Play copies the original picture.
	servertest.WaitUntil(t, "the eager count of the disk film's packets", func() bool {
		return deploy.count(`SELECT count(*) FROM readings WHERE peak_exact AND peak_bps * 125 <= $1`, maxBitrate*100) == 1
	})
	// The device takes an MP4 only, so the film's picture is copied over HLS.
	got := deploy.playCapped(titleID, mp4Browser(), maxBitrate)
	got.wantDelivered(t, "hls", "as-it-is", false)
	if scans := deploy.count(`SELECT count(*) FROM peak_scans`); scans != 0 {
		t.Errorf("an exact peak queued %d counts of packets, want none", scans)
	}

	// Simulate an uncounted object-storage Cue bound over the cap.
	deploy.sql(`UPDATE readings SET peak_bps = 9000000, video_peak_bps = 9000000, peak_exact = false`)
	got = deploy.playCapped(titleID, mp4Browser(), maxBitrate)
	got.wantDelivered(t, "hls", "re-encoded", true)
	deploy.wantNotSentBecause("counting")
	servertest.WaitUntil(t, "the count of the film's packets", func() bool {
		return deploy.count(`SELECT count(*) FROM readings WHERE peak_exact AND peak_bps * 125 <= $1`, maxBitrate*100) == 1
	})

	got = deploy.playCapped(titleID, mp4Browser(), maxBitrate)
	got.wantDelivered(t, "hls", "as-it-is", false)
	wantResults(t, deploy.capResults(), map[string]float64{"copy": 2, "counting": 1})
}

// The original rendition chosen under a cap is the film's own picture where
// the film's peak holds the cap, as the file or with its picture copied. Where
// the peak is over the cap or was never measured the Play is refused, and the
// original is never re-encoded in its place.
func TestTheOriginalRenditionUnderACapIsPlayedWhereTheFilmsPeakHoldsIt(t *testing.T) {
	deploy := started(t, map[string][]byte{"Calm Sea (2004).mp4": stereo(t, ".mp4", "gray", 12)})
	titleID := deploy.filmID("Calm Sea")
	const maxBitrate = 1_500_000

	deploy.wantOriginalDelivered(titleID, maxBitrate, "file", false)
	deploy.sql(`UPDATE readings SET init_bytes = 5000000`)
	deploy.wantOriginalDelivered(titleID, maxBitrate, "hls", true)
	deploy.weighHeavy()
	deploy.wantOriginalRefused(titleID, maxBitrate, "the viewer chose a rendition that can't be held under their data cap")
	deploy.sql(`UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`)
	deploy.wantOriginalRefused(titleID, maxBitrate, "the viewer chose the original under a data cap, and the film's peak bitrate was never measured")
}

// A Matroska film's Cues bound its peak until its packets are counted. The
// original chosen under a cap that the bound is over is refused while the count
// is asked for, and is played once the count shows the peak holds the cap.
func TestTheOriginalRenditionOfAMatroskaFilmUnderACapIsPlayedOnceItsPacketsAreCounted(t *testing.T) {
	deploy := started(t, map[string][]byte{"Cued Sea (2004).mkv": stereo(t, ".mkv", "gray", 12)})
	titleID := deploy.filmID("Cued Sea")
	const maxBitrate = 1_500_000

	// Wait for the eager disk scan so it cannot race the simulated loose bound below.
	servertest.WaitUntil(t, "the eager count of the disk film's packets", func() bool {
		return deploy.count(`SELECT count(*) FROM readings WHERE peak_exact`) == 1
	})
	deploy.sql(`UPDATE readings SET peak_bps = 9000000, video_peak_bps = 9000000, peak_exact = false`)
	deploy.wantOriginalRefused(titleID, maxBitrate,
		"the viewer chose the original under a data cap, and the film's Cues bound its peak over the cap: its packets are being counted in the background")
	servertest.WaitUntil(t, "the count of the film's packets", func() bool {
		return deploy.count(`SELECT count(*) FROM readings WHERE peak_exact AND peak_bps * 125 <= $1`, maxBitrate*100) == 1
	})
	// The device takes an MP4 only, so the film's picture is copied over HLS.
	deploy.wantOriginalDelivered(titleID, maxBitrate, "hls", false)
}

// A cap that holds a film's picture with its own sound sends both as they are,
// the surround kept. A cap that holds less steps the sound down, to AAC surround
// and then to stereo AAC, and nothing else: the picture is sent as it is until
// the cap is under what the picture and the stereo sound take.
func TestACappedPlayStepsTheSoundDownOnlyAsFarAsItMustToKeepThePicture(t *testing.T) {
	deploy := started(t, map[string][]byte{"Wide Sea (2004).mp4": surround(t, ".mp4", "gray", 12)})
	titleID := deploy.filmID("Wide Sea")
	// The picture takes 2 Mbit/s at its heaviest, and the file's AC-3 5.1 declares 448 kbit/s.
	// With a quarter's headroom that is 3 060 000 with the sound as it is, 2 980 000 with AAC
	// surround (384 kbit/s), and 2 740 000 with stereo AAC (192 kbit/s).
	deploy.sql(`UPDATE readings SET peak_bps = 2448000, video_peak_bps = 2000000, init_bytes = 100, peak_exact = true`)
	device := silentBrowser(formats("ac3:6", "aac:6", "aac:2"), nil)

	for _, c := range []struct {
		name       string
		maxBitrate int64
		delivery   string
		picture    string
		sound      string // The sound's codec, "" where it is sent as it is.
		channels   float64
	}{
		{"the cap that holds the sound as it is", 3_060_000, "file", "as-it-is", "", 0},
		{"a byte under it", 3_059_999, "hls", "as-it-is", "aac", 6},
		{"the cap that holds AAC surround", 2_980_000, "hls", "as-it-is", "aac", 6},
		{"a byte under it", 2_979_999, "hls", "as-it-is", "aac", 2},
		{"the cap that holds stereo AAC", 2_740_000, "hls", "as-it-is", "aac", 2},
		{"a byte under it", 2_739_999, "hls", "re-encoded", "aac", 2},
	} {
		t.Run(fmt.Sprintf("%s, %d", c.name, c.maxBitrate), func(t *testing.T) {
			inside := *deploy
			inside.t = t
			got := inside.playCapped(titleID, device, c.maxBitrate)
			got.wantDelivered(t, c.delivery, c.picture, c.sound != "")
			if sound := got.How.Sound; c.sound == "" && sound["sent"] != "as-it-is" || c.sound != "" && (sound["sent"] != "converted" || sound["codec"] != c.sound || sound["channels"] != c.channels) {
				t.Errorf("sound %v, want %s with %v channels", sound, cmp.Or(c.sound, "as it is"), c.channels)
			}
			if c.picture == "re-encoded" {
				inside.wantUnderCap(t, got.converted, c.maxBitrate)
			}
		})
	}
}

// A film that holds the cap and starts slowly is sent as the file where its copy
// over HLS would not carry what the file does: images a player shows from the
// file, which WebVTT can't carry, and a sound the device declared nothing of over
// HLS. Where the copy carries them, it is still sent, as the slow start asks.
func TestAHeavyStartIsCopiedOnlyWhereTheCopyCarriesWhatTheFileDoes(t *testing.T) {
	deploy := started(t, map[string][]byte{"Two Tracks (2004).mkv": subtitled(t), "Image Sea (2004).mkv": pgsFilm(t)})
	// Each film holds the cap with a quarter's headroom, and its init data take longer than a segment of it.
	const maxBitrate = 1_500_000
	deploy.sql(`UPDATE readings SET peak_bps = 900000, video_peak_bps = 800000, init_bytes = 5000000, peak_exact = true`)
	twoTracks, imageSea := deploy.filmID("Two Tracks"), deploy.filmID("Image Sea")
	var alternate, subtitle, image string
	for _, track := range deploy.onlyVersion(twoTracks).Tracks {
		switch {
		case track.Kind == "audio" && !track.Default:
			alternate = track.ID
		case track.Kind == "subtitle" && subtitle == "":
			subtitle = track.ID
		}
	}
	for _, track := range deploy.onlyVersion(imageSea).Tracks {
		if track.Kind == "subtitle" {
			image = track.ID
		}
	}
	if alternate == "" || subtitle == "" || image == "" {
		t.Fatalf("a film is missing a track: alternate sound %q, subtitle %q, image subtitle %q", alternate, subtitle, image)
	}
	// A player that plays AAC stereo from an MKV, chooses its sound, and shows the subtitles as they are in a file.
	player := func(hls []map[string]any, subtitles ...string) map[string]any {
		subs := append([]string{}, subtitles...)
		return with(silentBrowser(formats("aac:2"), hls), "file",
			map[string]any{"containers": []string{"mkv", "mp4"}, "choosesAudio": true,
				"subtitlesByContainer": map[string][]string{"mkv": subs, "mp4": subs}})
	}

	for _, c := range []struct {
		name     string
		titleID  string
		device   map[string]any
		picks    map[string]any
		delivery string
		subtitle string // How the picked subtitle is sent, where one is picked.
	}{
		{"images the player shows from the file", imageSea, player(formats("aac:2"), "hdmv_pgs_subtitle"),
			map[string]any{"subtitleTrackId": image}, "file", "in-file"},
		{"text the player can't show, carried by the copy as WebVTT", twoTracks, player(formats("aac:2")),
			map[string]any{"subtitleTrackId": subtitle}, "hls", "webvtt"},
		{"a sound the device declared nothing of over HLS", twoTracks, player(formats("eac3:6")), nil, "file", ""},
		{"a picked sound the device declared nothing of over HLS", twoTracks, player(formats("eac3:6")),
			map[string]any{"audioTrackId": alternate}, "file", ""},
		{"a picked sound the device plays over HLS, copied", twoTracks, player(formats("aac:2")),
			map[string]any{"audioTrackId": alternate}, "hls", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			inside := *deploy
			inside.t = t
			request := map[string]any{"titleId": c.titleID, "device": c.device, "maxBitrate": maxBitrate}
			maps.Copy(request, c.picks)
			var got struct {
				cappedPlay
				Subtitles []struct{ TrackID, Delivery string }
			}
			inside.decode(inside.play(inside.credential, request), http.StatusCreated, &got)
			got.wantDelivered(t, c.delivery, "as-it-is", c.delivery == "hls")
			if c.subtitle == "" {
				return
			}
			at := slices.IndexFunc(got.Subtitles, func(each struct{ TrackID, Delivery string }) bool { return each.TrackID == c.picks["subtitleTrackId"] })
			if at < 0 || got.Subtitles[at].Delivery != c.subtitle {
				t.Errorf("the picked subtitle is among %+v, want it sent %q", got.Subtitles, c.subtitle)
			}
		})
	}
}

// A cap that holds the picture of an HDR film does not map it to SDR: the file,
// or the picture copied over HLS, keeps the range it has and says so. When the
// cap does not hold the film itself, a device declaring 10-bit HDR gets a
// 10-bit HDR re-encode that keeps the range, while an SDR-only device gets a
// tone-mapped SDR re-encode and says the range was converted.
func TestACapKeepsAnHDRFilmsRangeWhereItDeliversTheFilmItself(t *testing.T) {
	deploy := started(t, map[string][]byte{"Plain Tide (2004).mp4": labelled(t, testenv.HDRFilm{Base: "pq"})},
		withOptions(rigOptions{workerCores: 8, maxProcs: 16}))
	titleID := deploy.filmID("Plain Tide")
	// Its heaviest 4 s holds 1.5 Mbit/s with a quarter's headroom, and 1.2 Mbit/s, the smallest re-encode's, does not.
	deploy.sql(`UPDATE readings SET peak_bps = 1000000, video_peak_bps = 900000, init_bytes = 100, peak_exact = true`)
	hdr10 := func(delivery ...string) map[string]any { return hevcPlayer(delivery, []string{"hdr10"}, []int{}) }

	for _, c := range []struct {
		name                        string
		device                      map[string]any
		maxBitrate                  int64
		delivery, sent, shown, kept string
		dataCap                     bool
	}{
		{"the file", hdr10("file", "hls"), 1_500_000, "file", "as-it-is", "hdr10", "full-preservation", false},
		{"the picture copied over HLS", hdr10("hls"), 1_500_000, "hls", "as-it-is", "hdr10", "full-preservation", false},
		{"a re-encode on an HDR device", hdr10("file", "hls"), 1_200_000, "hls", "re-encoded", "hdr10", "full-preservation", true},
		{"a re-encode on an SDR device", mp4Browser(), 1_200_000, "hls", "re-encoded", "sdr", "range-conversion", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			inside := *deploy
			inside.t = t
			got := inside.playCapped(titleID, c.device, c.maxBitrate)
			// Ended at once, so that the re-encode, which tone maps on both of the worker's cores, starts with the
			// machines as free as the copy's did.
			if ended := inside.end(inside.credential, got.ID); ended.status != http.StatusNoContent {
				t.Fatalf("end playback: %d %s", ended.status, ended.body)
			}
			got.wantDelivered(t, c.delivery, c.sent, c.dataCap)
			got.wantRange(t, c.kept)
			if got.How.Picture["shown"] != c.shown {
				t.Errorf("the picture is shown as %v, want %q", got.How.Picture["shown"], c.shown)
			}
		})
	}
}

// A film's prepared 1080p rendition is made under its own pixels' ceiling, so a
// cap that holds that ceiling and its sound, with a quarter's headroom, plays the
// rendition from its stored segments. A cap under it is held by a live re-encode
// at the box the cap gives, as before.
func TestAPreparedRenditionIsPlayedUnderACapThatHoldsIt(t *testing.T) {
	deploy := started(t, map[string][]byte{"Tall Lantern (2004).mp4": hdr1080(t, "navy", 9)},
		withOptions(rigOptions{workerCores: 3, sweepEvery: 500 * time.Millisecond}), preparing, withMetrics())
	titleID := deploy.filmID("Tall Lantern")
	deploy.waitForPrepared(2)
	prepared := func(playing converted) int {
		return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND `+preparedStreamSQL, playing.ID)
	}

	// 1920×1080×6 of picture and a stereo sound, with a quarter's headroom, are under 16 Mbit/s.
	const holdsIt = 16_000_000
	got := deploy.playCapped(titleID, separate(mp4Browser()), holdsIt)
	got.wantDelivered(t, "hls", "re-encoded", true)
	got.wantRange(t, "range-conversion") // The film is HDR10 and the browser shows SDR.
	if prepared(got.converted) != 1 {
		t.Errorf("the Play under a cap of %d was not sent the film's prepared rendition", holdsIt)
	}
	deploy.wantUnderCap(t, got.converted, holdsIt)

	const holdsLess = 5_000_000
	got = deploy.playCapped(titleID, separate(mp4Browser()), holdsLess)
	got.wantDelivered(t, "hls", "re-encoded", true)
	got.wantRange(t, "range-conversion")
	if prepared(got.converted) != 0 {
		t.Errorf("the Play under a cap of %d was sent the prepared rendition, which that cap does not hold", holdsLess)
	}
	deploy.wantUnderCap(t, got.converted, holdsLess)
	wantResults(t, deploy.capResults(), map[string]float64{"prepared": 1, "no_copy": 1})
}

// hdrScope is hdr1080's film in a wider frame, 1920×800: its rendition is that
// frame and not the 1920×1080 of the largest box.
func hdrScope(t *testing.T, color string, seconds int) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=1920x800:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-c:a", "aac")
}

// wantPicture fails the check unless the Play confirms the rendition id and
// sends a picture of the size that id names.
func (got cappedPlay) wantPicture(t *testing.T, id string) {
	t.Helper()
	var width, height int
	if _, err := fmt.Sscanf(id, "re-encoded-%dx%d", &width, &height); err != nil {
		t.Fatalf("the rendition id %q is not a re-encoded size: %v", id, err)
	}
	if got.RenditionID != id || got.How.Picture["width"] != float64(width) || got.How.Picture["height"] != float64(height) {
		t.Errorf("the Play confirms %q and sends %vx%v, want %s", got.RenditionID, got.How.Picture["width"], got.How.Picture["height"], id)
	}
}

// A cap gives one of a few boxes, and a rendition of a film that is wider than it
// is tall is smaller than the box it fills the width of: the rendition of a
// 1920×800 film holds a cap that its box, 1920×1080, does not, so it is played
// under the cap the box would make a smaller picture of, and a viewer who
// chooses it under that cap is sent it, as one who chooses another size is.
func TestAPreparedRenditionOfAWideFilmIsPlayedUnderACapThatHoldsIt(t *testing.T) {
	deploy := started(t, map[string][]byte{"Wide Lantern (2004).mp4": hdrScope(t, "navy", 9)},
		withOptions(rigOptions{workerCores: 3, sweepEvery: 500 * time.Millisecond}), preparing, withMetrics())
	titleID := deploy.filmID("Wide Lantern")
	deploy.waitForPrepared(2)

	// The film's own size is its prepared rendition's; the cap's box is 1280 wide under 15.8 Mbit/s.
	var own, inBox string
	for _, each := range playableRenditionMaps(t, deploy.playability(titleID, mp4Browser()).entry(t, deploy.onlyVersion(titleID).ID)) {
		id, _ := each["id"].(string)
		switch {
		case strings.HasPrefix(id, "re-encoded-1920x"):
			own = id
		case strings.HasPrefix(id, "re-encoded-1280x"):
			inBox = id
		}
	}
	if own == "" || inBox == "" {
		t.Fatalf("the film offers the re-encoded renditions %q and %q, want one 1920 wide and one 1280", own, inBox)
	}

	// 1920×800×6 of picture and a stereo sound, with a quarter's headroom, are
	// under 12 Mbit/s; the cap's box is 1280×720 for any cap under 15.8 Mbit/s.
	const holdsIt = 12_000_000
	got := deploy.playCapped(titleID, separate(mp4Browser()), holdsIt)
	got.wantDelivered(t, "hls", "re-encoded", true)
	got.wantPicture(t, own)
	if !deploy.preparedPlan(got.ID) {
		t.Errorf("the Play under a cap of %d was not sent the film's prepared rendition", holdsIt)
	}
	deploy.wantUnderCap(t, got.converted, holdsIt)

	const holdsLess = 11_000_000
	got = deploy.playCapped(titleID, separate(mp4Browser()), holdsLess)
	got.wantDelivered(t, "hls", "re-encoded", true)
	got.wantPicture(t, inBox)
	if deploy.preparedPlan(got.ID) {
		t.Errorf("the Play under a cap of %d was sent the prepared rendition, which that cap does not hold", holdsLess)
	}
	deploy.wantUnderCap(t, got.converted, holdsLess)
	wantResults(t, deploy.capResults(), map[string]float64{"prepared": 1, "no_copy": 1})

	// A rendition the viewer chose is sent as chosen: the film's own size from its
	// prepared segments, a smaller one live and not replaced by the film's.
	for _, c := range []struct {
		id       string
		prepared bool
	}{{own, true}, {inBox, false}} {
		var chosen cappedPlay
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "renditionId": c.id,
			"maxBitrate": holdsIt, "device": mp4Browser()}), http.StatusCreated, &chosen)
		chosen.wantPicture(t, c.id)
		if deploy.preparedPlan(chosen.ID) != c.prepared {
			t.Errorf("%s asked for under a cap of %d: the film's prepared rendition sent is %t, want %t", c.id, holdsIt, !c.prepared, c.prepared)
		}
		deploy.wantUnderCap(t, chosen.converted, holdsIt)
	}
	wantRefused(t, "the film's own size under a cap that does not hold it", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "renditionId": own, "maxBitrate": holdsLess, "device": mp4Browser(),
	}), http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")
}

// burst is 40 s of still grey with 3 s of noise in the middle, a keyframe every
// 2 s, with one stereo AAC track: light on average, heavy for its heaviest 4 s.
func burst(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", "color=c=gray:s=320x180:r=24:d=40,noise=alls=60:allf=t:all_seed=17:enable='between(t,10,13)'",
		"-f", "lavfi", "-i", "sine=duration=40", "-ac", "2", "-c:a", "aac",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
}

// slowGOP is 12 s of noise with a keyframe every 6 s, which a copy cuts into
// segments of 6 s.
func slowGOP(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", "nullsrc=size=320x180:rate=24:duration=12,geq=lum='random(1)*255':cb=128:cr=128",
		"-f", "lavfi", "-i", "sine=duration=12", "-ac", "2", "-c:a", "aac",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "144", "-keyint_min", "144", "-sc_threshold", "0")
}

// pgsFilm is a 2 s H.264 MKV with one AAC track and one PGS subtitle track, the
// images a player shows itself from the file or not at all.
func pgsFilm(t *testing.T) []byte {
	t.Helper()
	sup := filepath.Join(t.TempDir(), "inside.sup")
	if err := os.WriteFile(sup, testenv.PGS(1280, 720, testenv.Cue{Start: 0.2, End: 1.5, X: 100, Y: 500, W: 600, H: 120}), 0o600); err != nil {
		t.Fatal(err)
	}
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=gray:size=320x180:rate=24:duration=2", "-f", "lavfi", "-i", "sine=duration=2", "-f", "sup", "-i", sup,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-disposition:a:0", "default")
}

// looped is 16 s of 640×360 noise that is two frames shown over and over, with
// a keyframe every 4 s and one E-AC-3 5.1 sound of 1 Mbit/s, in an MP4: a
// picture of half a Mbit/s whose every frame costs the encoder a frame of noise
// to make again, with a sound that a device of stereo AAC is sent none of, and
// that makes the file's own rate three times the picture's.
func looped(t *testing.T, codec string) []byte {
	t.Helper()
	encoder := map[string][]string{
		"h264": {"-c:v", "libx264", "-preset", "medium", "-refs", "4", "-bf", "0", "-crf", "20", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0"},
		"hevc": {"-c:v", "libx265", "-preset", "medium", "-crf", "22", "-tag:v", "hvc1",
			"-x265-params", "ref=4:bframes=0:keyint=96:min-keyint=96:scenecut=0:log-level=error"},
	}[codec]
	args := []string{
		"-f", "lavfi", "-i", "nullsrc=size=640x360:rate=24,geq=lum='random(1)*255':cb=128:cr=128,loop=loop=-1:size=2:start=0,trim=duration=16,setpts=N/24/TB",
		"-f", "lavfi", "-i", "sine=duration=16",
	}
	return made(t, ".mp4", append(append(args, encoder...), "-ac", "6", "-c:a", "eac3", "-b:a", "1000k")...)
}

// hevcBrowser is mp4Browser's statement with HEVC over HLS.
func hevcBrowser() map[string]any {
	video := append(phone()["video"].([]map[string]any), map[string]any{"codec": "hevc", "profiles": []string{"main"}, "maxLevel": 153,
		"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{}})
	return with(mp4Browser(), "video", video)
}

// A copy kept under a cap whose index proves wrong goes on as an encode of the
// same codec, and that encode is held to the box the cap gives, not to the
// file's own rate: the file of these films is three times their picture's,
// and an encode asked for it, of a picture that costs it all, delivers more than
// the cap holds.
func TestAKeptCopyThatGoesOnAsAnEncodeStaysUnderTheCap(t *testing.T) {
	deploy := started(t, map[string][]byte{"Looped Tide (2004).mp4": looped(t, "h264"), "Looped Reef (2004).mp4": looped(t, "hevc")})
	// The third keyframe, 8 s in, is said to be 1 s late, which the file doesn't have: the second
	// segment's end is no keyframe, so the copy is the first segment and an encode the rest.
	deploy.sql(`UPDATE readings SET keyframes[3] = keyframes[3] + 10000000 WHERE cardinality(keyframes) = 4`)
	if n := deploy.count(`SELECT count(*) FROM readings WHERE cardinality(keyframes) = 4`); n != 2 {
		t.Fatalf("%d of the films have a keyframe every 4 s, want 2", n)
	}
	// The picture and the sound the copy sends take 0.7 Mbit/s at their heaviest, which a quarter's
	// headroom holds at 0.9 Mbit/s: the cap holds the copy and gives it the 240 box, 613 440 bit/s.
	const maxBitrate = 1_200_000
	for _, c := range []struct {
		title, codec string
		device       map[string]any
	}{
		{"Looped Tide", "h264", mp4Browser()},
		{"Looped Reef", "hevc", hevcBrowser()},
	} {
		t.Run(c.codec, func(t *testing.T) {
			inside := *deploy
			inside.t = t
			titleID := inside.filmID(c.title)
			got := inside.playCapped(titleID, c.device, maxBitrate)
			got.wantDelivered(t, "hls", "as-it-is", false)
			inside.wantUnderCap(t, got.converted, maxBitrate)
			if n := inside.count(`SELECT count(*) FROM readings WHERE id = $1::uuid AND cardinality(keyframes) = 0 AND cardinality(dropped_keyframes) = 4`,
				inside.onlyVersion(titleID).ID); n != 1 {
				t.Fatal("the index was not found wrong: the check proves nothing")
			}
		})
	}
}
