//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// bitmapFilm runs ffmpeg with the given inputs and a PGS subtitle track made
// from sup, and returns the film bytes. Each fixture is made once per test
// binary: its inputs are files, which testenv's fixture cache does not keep.
func bitmapFilm(extension string, sup []byte, inputs []string, outputs ...string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "jellyscale-bitmap-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	subtitlesFile, out := filepath.Join(dir, "cues.sup"), filepath.Join(dir, "film"+extension)
	if err := os.WriteFile(subtitlesFile, sup, 0o600); err != nil {
		return nil, err
	}
	args := append([]string{"-nostdin", "-v", "error", "-y"}, inputs...)
	args = append(args, "-f", "sup", "-i", subtitlesFile)
	args = append(args, outputs...)
	args = append(args, out)
	output, err := exec.Command("ffmpeg", args...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, output)
	}
	return os.ReadFile(out)
}

// The picture of the fixtures is one solid yellow cue in a 1280×720 canvas.
var bitmapCue = testenv.Cue{Start: 0.2, End: 1.5, X: 100, Y: 500, W: 600, H: 120}

var bitmapYellow = color.NRGBA{R: 254, G: 255, B: 0, A: 255}

// lateBitmapFilm is a two-second MKV whose clock starts at 1.25 s: its PGS
// cue still starts 200 ms into the film and ends at 1500 ms.
var lateBitmapFilm = sync.OnceValues(func() ([]byte, error) {
	return bitmapFilm(".mkv", testenv.PGS(1280, 720, bitmapCue),
		[]string{
			"-f", "lavfi", "-i", "color=c=gray:size=320x180:rate=24:duration=2",
			"-f", "lavfi", "-i", "sine=duration=2",
		},
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng", "-output_ts_offset", "1.25")
})

func lateBitmap(t *testing.T) []byte {
	t.Helper()
	film, err := lateBitmapFilm()
	if err != nil {
		t.Fatal(err)
	}
	return film
}

// twoWindowBitmapFilm is a 305-second MKV with a PGS cue at 200 ms and another
// in its second 300000 ms window.
var twoWindowBitmapFilm = sync.OnceValues(func() ([]byte, error) {
	cues := []testenv.Cue{
		{Start: 0.2, End: 1.5, X: 100, Y: 500, W: 600, H: 120},
		{Start: 301, End: 302.5, X: 100, Y: 50, W: 600, H: 120},
	}
	return bitmapFilm(".mkv", testenv.PGS(1280, 720, cues...),
		[]string{
			"-f", "lavfi", "-i", "color=c=black:size=320x180:rate=24:duration=305",
			"-f", "lavfi", "-i", "sine=duration=305",
		},
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng")
})

func twoWindowBitmap(t *testing.T) []byte {
	t.Helper()
	film, err := twoWindowBitmapFilm()
	if err != nil {
		t.Fatal(err)
	}
	return film
}

// ac3BitmapFilm is a 12-second MKV with one AC-3 5.1 sound and a PGS cue.
var ac3BitmapFilm = sync.OnceValues(func() ([]byte, error) {
	return bitmapFilm(".mkv", testenv.PGS(1280, 720, bitmapCue),
		[]string{
			"-f", "lavfi", "-i", "color=c=black:size=320x180:rate=24:duration=12",
			"-f", "lavfi", "-i", "sine=duration=12",
		},
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "ac3", "-ac", "6", "-b:a", "384k", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng", "-metadata:s:a:0", "language=eng")
})

func ac3Bitmap(t *testing.T) []byte {
	t.Helper()
	film, err := ac3BitmapFilm()
	if err != nil {
		t.Fatal(err)
	}
	return film
}

// declaredBitmap is the device a player that draws bitmap cues from links
// sends: both subtitle formats.
func declaredBitmap(device map[string]any) map[string]any {
	return with(device, "subtitles", map[string]any{
		"externalText":   []string{"webvtt"},
		"externalBitmap": []string{"bitmap-cues-png"},
	})
}

// bitmapPlay is what these checks read of a Play answer.
type bitmapPlay struct {
	converted
	LengthMs                int64  `json:"lengthMs"`
	FileStartMs             int64  `json:"fileStartMs"`
	SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
	Subtitles               []answeredTrack
	How                     struct {
		Picture struct {
			Sent string `json:"sent"`
		} `json:"picture"`
		Sound struct {
			Sent     string `json:"sent"`
			Codec    string `json:"codec"`
			Channels int    `json:"channels"`
		} `json:"sound"`
		Why []string `json:"why"`
	} `json:"how"`
}

func (deploy *rig) bitmapPlayed(request map[string]any) bitmapPlay {
	deploy.t.Helper()
	var got bitmapPlay
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	return got
}

func bitmapTrackIn(t *testing.T, tracks []answeredTrack, id string) answeredTrack {
	t.Helper()
	for _, track := range tracks {
		if track.TrackID == id {
			return track
		}
	}
	t.Fatalf("the answer lists no subtitle %s: %+v", id, tracks)
	return answeredTrack{}
}

func bitmapManifestLink(playing bitmapPlay, trackID string) string {
	return playing.in("subtitles/" + trackID + "/bitmap/manifest.json")
}

// bitmapLinkForTrack is the manifest link of trackID under the same playback.
func bitmapLinkForTrack(manifestLink, trackID string) string {
	return path.Dir(path.Dir(path.Dir(manifestLink))) + "/" + trackID + "/bitmap/manifest.json"
}

func bitmapPackPath(manifestLink, window string) string {
	return strings.TrimSuffix(manifestLink, "/manifest.json") + "/windows/" + window + ".pack"
}

func bitmapPackLink(manifestLink string, window int) string {
	return bitmapPackPath(manifestLink, strconv.Itoa(window))
}

func wantBitmapHeaders(t *testing.T, what string, got answer, contentType string) {
	t.Helper()
	for header, want := range map[string]string{
		"Content-Type":           contentType,
		"Cache-Control":          "private, no-store",
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"Set-Cookie":             "",
	} {
		if value := got.header.Get(header); value != want {
			t.Errorf("%s: %s is %q, want %q", what, header, value, want)
		}
	}
}

func wantBitmapWait(t *testing.T, what string, got answer) {
	t.Helper()
	wantRefused(t, what, got, http.StatusServiceUnavailable, "subtitle-preparing", "retry")
	if got.header.Get("Retry-After") != "1" || got.header.Get("Cache-Control") != "private, no-store" || got.header.Get("Set-Cookie") != "" {
		t.Errorf("%s: Retry-After %q, Cache-Control %q, Set-Cookie %v; want 1, private, no-store and no cookie",
			what, got.header.Get("Retry-After"), got.header.Get("Cache-Control"), got.header.Values("Set-Cookie"))
	}
}

func wantBitmapUnavailable(t *testing.T, what string, got answer) {
	t.Helper()
	wantRefused(t, what, got, http.StatusServiceUnavailable, "unavailable", "retry")
	if len(got.header.Values("Retry-After")) != 0 || got.header.Get("Cache-Control") != "private, no-store" || got.header.Get("Set-Cookie") != "" {
		t.Errorf("%s: Retry-After %v, Cache-Control %q, Set-Cookie %v; want omitted, private, no-store and no cookie",
			what, got.header.Values("Retry-After"), got.header.Get("Cache-Control"), got.header.Values("Set-Cookie"))
	}
}

func wantBitmapManifest(t *testing.T, what string, got answer) subtitles.BitmapManifest {
	t.Helper()
	if got.status != http.StatusOK {
		t.Fatalf("%s: status %d %s, want 200", what, got.status, got.body)
	}
	wantBitmapHeaders(t, what, got, "application/json")
	var manifest subtitles.BitmapManifest
	if err := json.Unmarshal(got.body, &manifest); err != nil {
		t.Fatalf("%s: %v: %s", what, err, got.body)
	}
	return manifest
}

func wantBitmapPack(t *testing.T, what string, got answer) []byte {
	t.Helper()
	if got.status != http.StatusOK {
		t.Fatalf("%s: status %d %s, want 200", what, got.status, got.body)
	}
	wantBitmapHeaders(t, what, got, "application/octet-stream")
	if length := got.header.Get("Content-Length"); length != strconv.Itoa(len(got.body)) {
		t.Errorf("%s: Content-Length %q for %d bytes, want the pack's size", what, length, len(got.body))
	}
	return got.body
}

func waitBitmapTrackDone(t *testing.T, deploy *rig, titleID string) {
	t.Helper()
	servertest.WaitUntil(t, "the picture subtitle of the film to be read", func() bool {
		return deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE item_id = $1 AND kind = 'track' AND state = 'done' AND key LIKE '%.bitmap.json'`, titleID) == 1
	})
}

func bitmapWanted(t *testing.T, deploy *rig, titleID string) []int32 {
	t.Helper()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var wanted []int32
	if err := conn.QueryRow(context.Background(), `SELECT wanted FROM subtitle_jobs WHERE item_id = $1 AND kind = 'track' AND key LIKE '%.bitmap.json'`, titleID).Scan(&wanted); err != nil {
		t.Fatal(err)
	}
	return wanted
}

func bitmapAbs(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

const bitmapCueSlackMs = 50

func wantBitmapShape(t *testing.T, what string, manifest subtitles.BitmapManifest, windows int, ready []int, complete bool, canvas subtitles.BitmapCanvas) {
	t.Helper()
	if manifest.Canvas != canvas || manifest.WindowMs != subtitles.BitmapWindowMs || manifest.WindowCount != windows ||
		manifest.Complete != complete || !slices.Equal(manifest.ReadyWindows, ready) || manifest.Forced {
		t.Errorf("%s: manifest canvas %+v, windowMs %d, windowCount %d, complete %t, readyWindows %v, forced %t; want canvas %+v, %d, %d windows, complete %t, readyWindows %v, not forced",
			what, manifest.Canvas, manifest.WindowMs, manifest.WindowCount, manifest.Complete, manifest.ReadyWindows, manifest.Forced,
			canvas, subtitles.BitmapWindowMs, windows, complete, ready)
	}
}

func wantBitmapCue(t *testing.T, what string, manifest subtitles.BitmapManifest, at int, startMs, endMs int64, window, x, y, width, height int) subtitles.BitmapObject {
	t.Helper()
	if at >= len(manifest.Cues) {
		t.Fatalf("%s: manifest lists %d cues, want cue %d", what, len(manifest.Cues), at)
	}
	cue := manifest.Cues[at]
	if bitmapAbs(cue.StartMs-startMs) > bitmapCueSlackMs || bitmapAbs(cue.EndMs-endMs) > bitmapCueSlackMs ||
		cue.Window != window || cue.Forced || len(cue.Objects) != 1 {
		t.Fatalf("%s: cue %d is %+v, want %d to %d ms in window %d, not forced, with one object", what, at, cue, startMs, endMs, window)
	}
	object := cue.Objects[0]
	if object.X != x || object.Y != y || object.Width != width || object.Height != height {
		t.Fatalf("%s: cue %d's object is %+v, want %dx%d at %d,%d", what, at, object, width, height, x, y)
	}
	return object
}

func wantBitmapObjectPNG(t *testing.T, what string, pack []byte, object subtitles.BitmapObject, wantColor color.NRGBA) {
	t.Helper()
	if object.Off < 0 || object.Len <= 0 || object.Off+object.Len > len(pack) {
		t.Fatalf("%s: object bytes [%d,%d) are not in the %d-byte pack", what, object.Off, object.Off+object.Len, len(pack))
	}
	data := pack[object.Off : object.Off+object.Len]
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: the object is not a PNG: %v", what, err)
	}
	if config.Width != object.Width || config.Height != object.Height {
		t.Errorf("%s: PNG is %dx%d, the manifest says %dx%d", what, config.Width, config.Height, object.Width, object.Height)
	}
	picture, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: the PNG does not decode: %v", what, err)
	}
	if got := picture.Bounds().Dx(); got != object.Width {
		t.Errorf("%s: decoded PNG width %d, want %d", what, got, object.Width)
	}
	if got := picture.Bounds().Dy(); got != object.Height {
		t.Errorf("%s: decoded PNG height %d, want %d", what, got, object.Height)
	}
	if got := color.NRGBAModel.Convert(picture.At(object.Width/2, object.Height/2)).(color.NRGBA); got != wantColor {
		t.Errorf("%s: the picture's centre is %+v, want %+v", what, got, wantColor)
	}
}

// readBitmapManifest reads a manifest of a film whose worker may not have read
// its picture subtitle yet: the first ask waits with Retry-After, then the
// worker finishes and the manifest answers.
func readBitmapManifest(t *testing.T, deploy *rig, titleID, manifestLink string) subtitles.BitmapManifest {
	t.Helper()
	wantBitmapWait(t, "a manifest not read yet", fetch(t, deploy.base, manifestLink, nil))
	waitBitmapTrackDone(t, deploy, titleID)
	return wantBitmapManifest(t, "the read manifest", fetch(t, deploy.base, manifestLink, nil))
}

func wantBitmapDelivered(t *testing.T, what string, track answeredTrack, manifestLink string) {
	t.Helper()
	if track.Delivery != "bitmap-cues" || track.Link != manifestLink || track.FileOrder != nil || track.Reason != nil {
		t.Errorf("%s: track %+v, want bitmap-cues at %s with no file order and no reason", what, track, manifestLink)
	}
}

// A picture subtitle of a film whose clock starts late is delivered as bitmap
// cues as the file and over a copied HLS stream. Its manifest and pack answer
// only on the link, with no cookie, and its cues count from fileStartMs.
func TestAPictureSubtitleIsDeliveredAsBitmapCuesOnTheCueClock(t *testing.T) {
	deploy := started(t, map[string][]byte{"Late Picture (2004).mkv": lateBitmap(t)})
	titleID := deploy.filmID("Late Picture")
	pgs := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")

	for _, test := range []struct {
		name, delivery string
		device         map[string]any
	}{
		{"as the file", "file", declaredBitmap(phone())},
		{"over a copied HLS stream", "hls", declaredBitmap(mp4Browser())},
	} {
		t.Run(test.name, func(t *testing.T) {
			deploy := *deploy
			deploy.t = t
			playing := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "subtitleTrackId": pgs, "device": test.device})
			if playing.Delivery != test.delivery || playing.VersionID == "" || playing.SelectedSubtitleTrackID != pgs || playing.FileStartMs != 1250 {
				t.Fatalf("Play delivered %q version %q selecting %q with fileStartMs %d, want %s, selecting %q with the file start at 1250 ms",
					playing.Delivery, playing.VersionID, playing.SelectedSubtitleTrackID, playing.FileStartMs, test.delivery, pgs)
			}
			if playing.How.Picture.Sent != "as-it-is" {
				t.Errorf("the picture is sent %q, want it as it is", playing.How.Picture.Sent)
			}
			if test.delivery == "hls" && playing.StreamStartMs == nil {
				t.Error("the HLS stream has no streamStartMs")
			}
			if len(playing.Subtitles) != 1 {
				t.Fatalf("the answer lists %d subtitles, want the film's one: %+v", len(playing.Subtitles), playing.Subtitles)
			}
			manifestLink := bitmapManifestLink(playing, pgs)
			wantBitmapDelivered(t, "the picture subtitle", playing.Subtitles[0], manifestLink)

			var manifest subtitles.BitmapManifest
			if test.delivery == "file" {
				manifest = readBitmapManifest(t, &deploy, titleID, manifestLink)
			} else {
				// The file playback just read the track of the same film.
				waitBitmapTrackDone(t, &deploy, titleID)
				manifest = wantBitmapManifest(t, "the manifest", fetch(t, deploy.base, manifestLink, nil))
			}
			wantBitmapShape(t, "manifest", manifest, 1, []int{0}, true, subtitles.BitmapCanvas{Width: 1280, Height: 720})
			if len(manifest.Cues) != 1 {
				t.Fatalf("the manifest lists %d cues, want 1: %+v", len(manifest.Cues), manifest.Cues)
			}
			object := wantBitmapCue(t, "manifest", manifest, 0, 200, 1500, 0, 100, 500, 600, 120)
			pack := wantBitmapPack(t, "the pack of window 0", fetch(t, deploy.base, bitmapPackLink(manifestLink, 0), nil))
			wantBitmapObjectPNG(t, "the cue's picture", pack, object, bitmapYellow)
			if ended := deploy.end(deploy.credential, playing.ID); ended.status != http.StatusNoContent {
				t.Fatalf("end playback: %d %q", ended.status, ended.body)
			}
		})
	}
}

// Without a worker, a Play and a seek start at once and every manifest or pack
// the worker has not read is answered unavailable at once with Retry-After: 1.
// Asking for a pack puts its window next in the job's row, and once a worker
// starts the track is read and every link answers.
func TestWithoutAWorkerBitmapAsksWaitAtOnceAndAPackAskQueuesItsWindow(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Two Windows (2004).mkv": twoWindowBitmap(t),
		"Pack First (2004).mkv":  lateBitmap(t),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 2}))
	deploy.worker.Terminate()
	deploy.waitForNoWorker()

	titleID := deploy.filmID("Two Windows")
	pgs := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")
	playing := deploy.bitmapPlayed(map[string]any{
		"titleId": titleID, "subtitleTrackId": pgs, "device": declaredBitmap(phone()), "startMs": 500,
	})
	if playing.Delivery != "file" || playing.StartMs != 500 || playing.SelectedSubtitleTrackID != pgs {
		t.Fatalf("Play without a worker delivered %q from %d ms selecting %q, want the file from 500 ms selecting %q",
			playing.Delivery, playing.StartMs, playing.SelectedSubtitleTrackID, pgs)
	}
	manifestLink := bitmapManifestLink(playing, pgs)
	wantBitmapDelivered(t, "the picture subtitle", bitmapTrackIn(t, playing.Subtitles, pgs), manifestLink)

	wantBitmapUnavailable(t, "a manifest not read yet", fetch(t, deploy.base, manifestLink, nil))
	if job := deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE item_id = $1 AND kind = 'track' AND state = 'queued' AND key LIKE '%.bitmap.json' AND cardinality(wanted) = 0`, titleID); job != 1 {
		t.Errorf("%d queued picture-subtitle jobs for the manifest, want 1 with no wanted windows", job)
	}
	for _, step := range []struct {
		name, link string
		wanted     []int32
	}{
		{"window 1", bitmapPackLink(manifestLink, 1), []int32{1}},
		{"window 0", bitmapPackLink(manifestLink, 0), []int32{1, 0}},
	} {
		wantBitmapUnavailable(t, step.name, fetch(t, deploy.base, step.link, nil))
		if got := bitmapWanted(t, deploy, titleID); !slices.Equal(got, step.wanted) {
			t.Errorf("after asking for %s the job wants %v, want %v", step.name, got, step.wanted)
		}
	}

	// A pack asked for before its manifest queues the job and that window.
	firstTitle := deploy.filmID("Pack First")
	firstPGS := deploy.subtitleTrack(firstTitle, "hdmv_pgs_subtitle", "eng")
	first := deploy.bitmapPlayed(map[string]any{"titleId": firstTitle, "subtitleTrackId": firstPGS, "device": declaredBitmap(phone())})
	firstManifestLink := bitmapManifestLink(first, firstPGS)
	firstPack := bitmapPackLink(firstManifestLink, 0)
	wantBitmapUnavailable(t, "a pack not read yet", fetch(t, deploy.base, firstPack, nil))
	if job := deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE item_id = $1 AND kind = 'track' AND state = 'queued' AND key LIKE '%.bitmap.json'`, firstTitle); job != 1 {
		t.Errorf("%d queued picture-subtitle jobs for a pack-only ask, want 1", job)
	}
	if got := bitmapWanted(t, deploy, firstTitle); !slices.Equal(got, []int32{0}) {
		t.Errorf("after a pack-only ask the job wants %v, want [0]", got)
	}

	deploy.anotherWorker(workerOptions{cores: 2, maxProcs: 2})
	servertest.WaitUntil(t, "both picture subtitles to be read", func() bool {
		return deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE item_id IN ($1, $2) AND kind = 'track' AND state = 'done' AND key LIKE '%.bitmap.json'`, titleID, firstTitle) == 2
	})
	if got := bitmapWanted(t, deploy, titleID); len(got) != 0 {
		t.Errorf("the read job of the two-window film still wants %v", got)
	}
	if got := bitmapWanted(t, deploy, firstTitle); len(got) != 0 {
		t.Errorf("the read job of the pack-first film still wants %v", got)
	}

	manifest := wantBitmapManifest(t, "the two-window manifest", fetch(t, deploy.base, manifestLink, nil))
	wantBitmapShape(t, "two-window manifest", manifest, 2, []int{0, 1}, true, subtitles.BitmapCanvas{Width: 1280, Height: 720})
	if len(manifest.Cues) != 2 {
		t.Fatalf("the two-window manifest lists %d cues, want 2: %+v", len(manifest.Cues), manifest.Cues)
	}
	firstObject := wantBitmapCue(t, "two-window manifest", manifest, 0, 200, 1500, 0, 100, 500, 600, 120)
	secondObject := wantBitmapCue(t, "two-window manifest", manifest, 1, 301_000, 302_500, 1, 100, 50, 600, 120)
	firstPackBytes := wantBitmapPack(t, "the pack of window 0", fetch(t, deploy.base, bitmapPackLink(manifestLink, 0), nil))
	wantBitmapObjectPNG(t, "window 0's picture", firstPackBytes, firstObject, bitmapYellow)
	secondPackBytes := wantBitmapPack(t, "the pack of window 1", fetch(t, deploy.base, bitmapPackLink(manifestLink, 1), nil))
	wantBitmapObjectPNG(t, "window 1's picture", secondPackBytes, secondObject, bitmapYellow)

	firstManifest := wantBitmapManifest(t, "the pack-first manifest", fetch(t, deploy.base, firstManifestLink, nil))
	wantBitmapShape(t, "pack-first manifest", firstManifest, 1, []int{0}, true, subtitles.BitmapCanvas{Width: 1280, Height: 720})
	if len(firstManifest.Cues) != 1 {
		t.Fatalf("the pack-first manifest lists %d cues, want 1: %+v", len(firstManifest.Cues), firstManifest.Cues)
	}
	packFirstObject := wantBitmapCue(t, "pack-first manifest", firstManifest, 0, 200, 1500, 0, 100, 500, 600, 120)
	packFirstBytes := wantBitmapPack(t, "the pack-first film's pack", fetch(t, deploy.base, firstPack, nil))
	wantBitmapObjectPNG(t, "the pack-first film's picture", packFirstBytes, packFirstObject, bitmapYellow)
}

// A bitmap link opens only while its playback lives and its device is signed
// in, and carries its own permission: no credential, cookie or page key is
// needed or read. A malformed or unlisted track is not found, and a window
// that is not a canonical whole number or is past the film is invalid.
func TestBitmapLinksAreScopedToALivingPlaybackAndRefuseBadAsks(t *testing.T) {
	deploy := started(t, map[string][]byte{"Linked Picture (2004).mkv": lateBitmap(t)})
	titleID := deploy.filmID("Linked Picture")
	pgs := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")
	playing := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "subtitleTrackId": pgs, "device": declaredBitmap(phone())})
	manifestLink := bitmapManifestLink(playing, pgs)
	manifest := readBitmapManifest(t, deploy, titleID, manifestLink)
	wantBitmapShape(t, "manifest", manifest, 1, []int{0}, true, subtitles.BitmapCanvas{Width: 1280, Height: 720})
	pack := wantBitmapPack(t, "the pack", fetch(t, deploy.base, bitmapPackLink(manifestLink, 0), nil))

	foreign := deploy.signIn()
	sentWith := map[string]string{
		"Authorization":       "Bearer " + foreign,
		"Cookie":              "__Host-jellyscale=" + foreign + "; jellyscale=" + foreign,
		"Jellyscale-Page-Key": randomToken(t),
	}
	if got := fetch(t, deploy.base, manifestLink, sentWith); got.status != http.StatusOK || !bytes.Equal(got.body, fetch(t, deploy.base, manifestLink, nil).body) {
		t.Errorf("the manifest with another device's sign-in: %d %s, want the same manifest", got.status, got.body)
	}
	if got := fetch(t, deploy.base, bitmapPackLink(manifestLink, 0), sentWith); got.status != http.StatusOK || !bytes.Equal(got.body, pack) {
		t.Errorf("the pack with another device's sign-in: %d %s, want the same pack", got.status, got.body)
	}

	badTrack := bitmapLinkForTrack(manifestLink, "not-a-track-id")
	wantRefused(t, "a malformed track's manifest", fetch(t, deploy.base, badTrack, nil), http.StatusNotFound, "track-not-found", "reload")
	wantRefused(t, "a malformed track's pack", fetch(t, deploy.base, bitmapPackLink(badTrack, 0), nil), http.StatusNotFound, "track-not-found", "reload")

	dot := strings.LastIndexByte(pgs, '.')
	if dot < 0 {
		t.Fatalf("the track ID %q is not a list ID and position", pgs)
	}
	unlisted := bitmapLinkForTrack(manifestLink, pgs[:dot+1]+"99")
	wantRefused(t, "an unlisted track's manifest", fetch(t, deploy.base, unlisted, nil), http.StatusNotFound, "track-not-found", "reload")
	wantRefused(t, "an unlisted track's pack", fetch(t, deploy.base, bitmapPackLink(unlisted, 0), nil), http.StatusNotFound, "track-not-found", "reload")

	wantRefused(t, "a window past the film", fetch(t, deploy.base, bitmapPackLink(manifestLink, manifest.WindowCount), nil),
		http.StatusBadRequest, "invalid-request", "update-app")
	for _, window := range []string{"01", "-1", "one"} {
		wantRefused(t, "window "+window, fetch(t, deploy.base, bitmapPackPath(manifestLink, window), nil),
			http.StatusBadRequest, "invalid-request", "update-app")
	}

	if ended := deploy.end(deploy.credential, playing.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end playback: %d %q", ended.status, ended.body)
	}
	wantRefused(t, "an ended playback's manifest", fetch(t, deploy.base, manifestLink, nil), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "an ended playback's pack", fetch(t, deploy.base, bitmapPackLink(manifestLink, 0), nil), http.StatusGone, "playback-ended", "play-again")

	signedOut := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "subtitleTrackId": pgs, "device": declaredBitmap(phone())})
	signedOutManifest := bitmapManifestLink(signedOut, pgs)
	if got := fetch(t, deploy.base, signedOutManifest, nil); got.status != http.StatusOK {
		t.Fatalf("the second playback's manifest before sign-out: %d %s", got.status, got.body)
	}
	deploy.signOut(deploy.credential)
	waitForRefusal(t, deploy.base, signedOutManifest)
	wantRefused(t, "a signed-out device's pack", fetch(t, deploy.base, bitmapPackLink(signedOutManifest, 0), nil), http.StatusGone, "playback-ended", "play-again")
}

// An app that did not declare bitmap cues is answered as it was: its picture
// subtitles are unavailable in a file or refused when picked, and a text pick
// is still WebVTT. An app that declared them is offered every readable picture
// subtitle as cues, picks one as cues without a picture re-encode, and is never
// sent a text track it did not pick. Nothing is selected unless it was picked.
func TestOnlyDeclaredAppsAreOfferedBitmapCuesAndNothingIsSelectedSilently(t *testing.T) {
	deploy := started(t, map[string][]byte{"Pictured Tide (2004).mkv": pictured(t)})
	titleID := deploy.filmID("Pictured Tide")
	subrip := deploy.subtitleTrack(titleID, "subrip", "eng")
	pgsEng := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")
	pgsJpn := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "jpn")
	order := make([]string, 0, 3)
	for _, track := range deploy.onlyVersion(titleID).Tracks {
		if track.Kind == "subtitle" {
			order = append(order, track.ID)
		}
	}
	if !slices.Equal(order, []string{subrip, pgsEng, pgsJpn}) {
		t.Fatalf("the film's subtitle order is %v, want %v", order, []string{subrip, pgsEng, pgsJpn})
	}

	t.Run("a legacy app's file playback", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		playing := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "device": phone()})
		if playing.Delivery != "file" || playing.SelectedSubtitleTrackID != "" || len(playing.Subtitles) != 3 {
			t.Fatalf("legacy Play delivered %q selecting %q listing %+v; want the file, nothing selected, three subtitles", playing.Delivery, playing.SelectedSubtitleTrackID, playing.Subtitles)
		}
		text := bitmapTrackIn(t, playing.Subtitles, subrip)
		if text.Delivery != "in-file" || text.Link != "" || text.FileOrder == nil || *text.FileOrder != 0 || text.Reason != nil {
			t.Errorf("the text subtitle is %+v, want in-file at 0 with no link or reason", text)
		}
		for at, id := range []string{pgsEng, pgsJpn} {
			track := bitmapTrackIn(t, playing.Subtitles, id)
			if track.Delivery != "unavailable" || track.Link != "" || track.FileOrder == nil || *track.FileOrder != at+1 ||
				track.Reason == nil || *track.Reason != "player-cannot-show" {
				t.Errorf("legacy picture subtitle %s is %+v, want unavailable player-cannot-show at %d with no link", id, track, at+1)
			}
		}
		wantRefused(t, "a legacy app's picture pick", deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "subtitleTrackId": pgsEng, "device": phone(),
		}), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
		deploy.end(deploy.credential, playing.ID)

		noExternal := with(with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}}),
			"subtitles", map[string]any{})
		wantRefused(t, "a text pick without external webvtt", deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "subtitleTrackId": subrip, "device": noExternal,
		}), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")

		noFileSubtitles := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}})
		textPick := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "subtitleTrackId": subrip, "device": noFileSubtitles})
		if textPick.Delivery != "file" || textPick.SelectedSubtitleTrackID != subrip || textPick.How.Picture.Sent != "as-it-is" {
			t.Fatalf("a legacy text pick delivered %q selecting %q with picture %q, want the file, %q and as-it-is",
				textPick.Delivery, textPick.SelectedSubtitleTrackID, textPick.How.Picture.Sent, subrip)
		}
		picked := bitmapTrackIn(t, textPick.Subtitles, subrip)
		if picked.Delivery != "webvtt" || picked.Link != textPick.in("subtitles/selected.vtt") || picked.FileOrder != nil || picked.Reason != nil {
			t.Errorf("the legacy text pick is %+v, want WebVTT at %s with no file order or reason", picked, textPick.in("subtitles/selected.vtt"))
		}
		textBody := fetch(t, deploy.base, picked.Link, nil)
		if textBody.status != http.StatusOK || textBody.header.Get("Content-Type") != "text/vtt" ||
			!strings.HasPrefix(string(textBody.body), "WEBVTT") || !strings.Contains(string(textBody.body), "written") {
			t.Errorf("the legacy WebVTT: %d %v %q", textBody.status, textBody.header, textBody.body)
		}
		deploy.end(deploy.credential, textPick.ID)
	})

	t.Run("a declared app picking nothing", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		playing := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "device": declaredBitmap(phone())})
		if playing.Delivery != "file" || playing.SelectedSubtitleTrackID != "" || len(playing.Subtitles) != 3 {
			t.Fatalf("declared Play delivered %q selecting %q listing %+v; want the file, nothing selected, three subtitles", playing.Delivery, playing.SelectedSubtitleTrackID, playing.Subtitles)
		}
		text := bitmapTrackIn(t, playing.Subtitles, subrip)
		if text.Delivery != "in-file" || text.Link != "" || text.FileOrder == nil || *text.FileOrder != 0 || text.Reason != nil {
			t.Errorf("the unpicked text subtitle is %+v, want in-file at 0 with no link or reason", text)
		}
		for _, id := range []string{pgsEng, pgsJpn} {
			wantBitmapDelivered(t, "offered picture subtitle "+id, bitmapTrackIn(t, playing.Subtitles, id), bitmapManifestLink(playing, id))
		}
		for _, track := range playing.Subtitles {
			if track.Delivery == "webvtt" || strings.HasSuffix(track.Link, "/subtitles/selected.vtt") {
				t.Errorf("an unpicked subtitle %+v is linked as WebVTT", track)
			}
		}
		// A listed text track is not given cues.
		bad := bitmapLinkForTrack(bitmapManifestLink(playing, pgsEng), subrip)
		wantRefused(t, "a text track's cue manifest", fetch(t, deploy.base, bad, nil), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
		wantRefused(t, "a text track's cue pack", fetch(t, deploy.base, bitmapPackLink(bad, 0), nil), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
		deploy.end(deploy.credential, playing.ID)
	})

	t.Run("a declared app picking text over HLS", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		device := declaredBitmap(mp4Browser())
		playing := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "subtitleTrackId": subrip, "device": device})
		if playing.Delivery != "hls" || playing.SelectedSubtitleTrackID != subrip || playing.How.Picture.Sent != "as-it-is" {
			t.Fatalf("the text pick delivered %q selecting %q with picture %q, want HLS, %q and as-it-is",
				playing.Delivery, playing.SelectedSubtitleTrackID, playing.How.Picture.Sent, subrip)
		}
		picked := bitmapTrackIn(t, playing.Subtitles, subrip)
		if picked.Delivery != "webvtt" || picked.Link != playing.in("subtitles/selected.vtt") || picked.FileOrder != nil || picked.Reason != nil {
			t.Errorf("the picked text subtitle is %+v, want WebVTT at %s with no file order or reason", picked, playing.in("subtitles/selected.vtt"))
		}
		for _, id := range []string{pgsEng, pgsJpn} {
			wantBitmapDelivered(t, "offered picture subtitle "+id, bitmapTrackIn(t, playing.Subtitles, id), bitmapManifestLink(playing, id))
		}
		textBody := fetch(t, deploy.base, picked.Link, nil)
		if textBody.status != http.StatusOK || textBody.header.Get("Content-Type") != "text/vtt" ||
			!strings.Contains(string(textBody.body), "written") {
			t.Errorf("the picked WebVTT: %d %v %q", textBody.status, textBody.header, textBody.body)
		}
		deploy.end(deploy.credential, playing.ID)
	})

	t.Run("a declared app picking a picture over HLS", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		playing := deploy.bitmapPlayed(map[string]any{
			"titleId": titleID, "subtitleTrackId": pgsEng, "device": declaredBitmap(mp4Browser()),
		})
		if playing.Delivery != "hls" || playing.SelectedSubtitleTrackID != pgsEng || playing.How.Picture.Sent != "as-it-is" {
			t.Fatalf("the picture pick delivered %q selecting %q with picture %q, want HLS, %q and as-it-is",
				playing.Delivery, playing.SelectedSubtitleTrackID, playing.How.Picture.Sent, pgsEng)
		}
		for _, id := range []string{pgsEng, pgsJpn} {
			wantBitmapDelivered(t, "picture subtitle "+id, bitmapTrackIn(t, playing.Subtitles, id), bitmapManifestLink(playing, id))
		}
		text := bitmapTrackIn(t, playing.Subtitles, subrip)
		if text.Delivery != "unavailable" || text.Link != "" || text.Reason == nil || *text.Reason != "not-yet" {
			t.Errorf("the unpicked text subtitle is %+v, want unavailable not-yet with no link", text)
		}
		for _, track := range playing.Subtitles {
			if track.Delivery == "webvtt" || strings.HasSuffix(track.Link, "/subtitles/selected.vtt") {
				t.Errorf("picking a picture track gave %+v as WebVTT", track)
			}
		}
		deploy.end(deploy.credential, playing.ID)
	})
}

// A picture subtitle picked by an app that lists bitmap cues over a copied
// picture with a sound to convert and a data cap is delivered as cues: the
// picture is copied as it is, the sound is converted to stereo AAC, and the
// manifest and pack answer with valid pictures.
func TestACappedCopyWithASoundToConvertDeliversAPickedPictureAsBitmapCuesWithoutReencoding(t *testing.T) {
	deploy := started(t, map[string][]byte{"Loud Picture (2004).mkv": ac3Bitmap(t)})
	titleID := deploy.filmID("Loud Picture")
	pgs := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")
	device := declaredBitmap(mp4Browser())
	const maxBitrate int64 = 1_500_000
	deploy.sql(`UPDATE readings SET peak_bps = 1000000, video_peak_bps = 900000, init_bytes = 100, peak_exact = true`)
	if peak := int64(deploy.count(`SELECT peak_bps FROM readings WHERE peak_exact`)); peak <= 0 || peak*125 > maxBitrate*100 {
		t.Fatalf("the film's measured peak is %d bit/s; the check needs a film a cap of %d holds with a quarter's headroom", peak, maxBitrate)
	}

	without := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "device": device, "maxBitrate": maxBitrate})
	if without.Delivery != "hls" || without.How.Picture.Sent != "as-it-is" ||
		without.How.Sound.Sent != "converted" || without.How.Sound.Codec != "aac" || without.How.Sound.Channels != 2 ||
		without.SelectedSubtitleTrackID != "" {
		t.Fatalf("without a pick, the film delivered %q with picture %q and sound %+v from selected %q; want HLS copied, stereo AAC and nothing selected",
			without.Delivery, without.How.Picture.Sent, without.How.Sound, without.SelectedSubtitleTrackID)
	}
	for _, track := range without.Subtitles {
		if track.Delivery == "webvtt" || strings.HasSuffix(track.Link, "/subtitles/selected.vtt") {
			t.Errorf("without a pick, a subtitle is %+v as WebVTT", track)
		}
	}

	playing := deploy.bitmapPlayed(map[string]any{"titleId": titleID, "subtitleTrackId": pgs, "device": device, "maxBitrate": maxBitrate})
	if playing.Delivery != "hls" || playing.VersionID != without.VersionID || playing.How.Picture.Sent != "as-it-is" ||
		playing.How.Sound.Sent != "converted" || playing.How.Sound.Codec != "aac" || playing.How.Sound.Channels != 2 ||
		playing.SelectedSubtitleTrackID != pgs {
		t.Fatalf("with the picture picked, the film delivered %q version %q with picture %q and sound %+v from selected %q; want HLS copied like %q, stereo AAC and %q",
			playing.Delivery, playing.VersionID, playing.How.Picture.Sent, playing.How.Sound, playing.SelectedSubtitleTrackID, without.VersionID, pgs)
	}
	manifestLink := bitmapManifestLink(playing, pgs)
	wantBitmapDelivered(t, "the picked picture subtitle", bitmapTrackIn(t, playing.Subtitles, pgs), manifestLink)

	manifest := readBitmapManifest(t, deploy, titleID, manifestLink)
	wantBitmapShape(t, "manifest", manifest, 1, []int{0}, true, subtitles.BitmapCanvas{Width: 1280, Height: 720})
	if len(manifest.Cues) != 1 {
		t.Fatalf("the manifest lists %d cues, want 1: %+v", len(manifest.Cues), manifest.Cues)
	}
	object := wantBitmapCue(t, "manifest", manifest, 0, 200, 1500, 0, 100, 500, 600, 120)
	pack := wantBitmapPack(t, "the pack", fetch(t, deploy.base, bitmapPackLink(manifestLink, 0), nil))
	wantBitmapObjectPNG(t, "the cue's picture", pack, object, bitmapYellow)
	deploy.end(deploy.credential, without.ID)
	deploy.end(deploy.credential, playing.ID)
}

// A viewer who starts at 0:00 without subtitles, watches into window 1 (even if
// only reported_position_ms advanced), and picks a picture subtitle mid-film gets
// window 1 seeded in the job when the manifest is opened. Starting or resuming
// mid-film with a picture subtitle selected does not touch subtitle_jobs on api
// (which has no asset store), seeds window 1 on the first manifest open on
// stream, and leaves already-read tracks done even when replayed past failure
// memory with no worker running.
func TestMidFilmBitmapPickSeedsCurrentWindowFirst(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Mid Pick (2004).mkv":   twoWindowBitmap(t),
		"Mid Resume (2004).mkv": twoWindowBitmap(t),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 2}))
	deploy.worker.Terminate()
	deploy.waitForNoWorker()

	// 1. Start at 0:00 with no subtitle picked, advance reported_position_ms into window 1.
	pickTitle := deploy.filmID("Mid Pick")
	pickPGS := deploy.subtitleTrack(pickTitle, "hdmv_pgs_subtitle", "eng")
	playing := deploy.bitmapPlayed(map[string]any{
		"titleId": pickTitle, "device": declaredBitmap(phone()), "startMs": 0,
	})
	if n := deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE item_id = $1 AND kind = 'track' AND key LIKE '%.bitmap.json'`, pickTitle); n != 0 {
		t.Fatalf("%d bitmap jobs queued with no subtitle selected, want 0", n)
	}
	if got := deploy.report(deploy.credential, playing.ID, 301_000); got.status != http.StatusNoContent {
		t.Fatalf("report to 301000 ms: status %d %s, want 204", got.status, got.body)
	}
	// Simulate a playback where position_ms stayed at window 0 (e.g. switched profile)
	// while reported_position_ms advanced into window 1.
	deploy.sql(`UPDATE playbacks SET position_ms = 0 WHERE id = $1::uuid`, playing.ID)
	wantBitmapUnavailable(t, "mid-film manifest", fetch(t, deploy.base, bitmapManifestLink(playing, pickPGS), nil))
	if got := bitmapWanted(t, deploy, pickTitle); !slices.Equal(got, []int32{1}) {
		t.Errorf("after mid-film manifest open the job wants %v, want [1]", got)
	}
	deploy.end(deploy.credential, playing.ID)

	// 2. Start/resume mid-film with a picture subtitle selected: api does not queue
	// on Play, and the first manifest open on stream seeds window 1.
	resumeTitle := deploy.filmID("Mid Resume")
	resumePGS := deploy.subtitleTrack(resumeTitle, "hdmv_pgs_subtitle", "eng")
	resumed := deploy.bitmapPlayed(map[string]any{
		"titleId": resumeTitle, "subtitleTrackId": resumePGS, "device": declaredBitmap(phone()), "startMs": 301_000,
	})
	if job := deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE item_id = $1 AND kind = 'track' AND key LIKE '%.bitmap.json'`, resumeTitle); job != 0 {
		t.Fatalf("%d bitmap jobs queued on api at Play, want 0", job)
	}
	wantBitmapUnavailable(t, "resumed manifest", fetch(t, deploy.base, bitmapManifestLink(resumed, resumePGS), nil))
	if got := bitmapWanted(t, deploy, resumeTitle); !slices.Equal(got, []int32{1}) {
		t.Errorf("after resumed manifest open the job wants %v, want [1]", got)
	}

	worker := deploy.anotherWorker(workerOptions{cores: 2, maxProcs: 2})
	servertest.WaitUntil(t, "both picture subtitles to finish", func() bool {
		return deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE item_id IN ($1, $2) AND kind = 'track' AND state = 'done' AND key LIKE '%.bitmap.json'`, pickTitle, resumeTitle) == 2
	})
	manifest := wantBitmapManifest(t, "resumed manifest", fetch(t, deploy.base, bitmapManifestLink(resumed, resumePGS), nil))
	wantBitmapShape(t, "resumed manifest", manifest, 2, []int{0, 1}, true, subtitles.BitmapCanvas{Width: 1280, Height: 720})
	deploy.end(deploy.credential, resumed.ID)

	// 3. Re-playing an already-read track past failure memory with no worker running
	// leaves its completed job done with attempts == 1.
	worker.Terminate()
	deploy.waitForNoWorker()
	deploy.sql(`UPDATE subtitle_jobs SET ended_at = now() - interval '10 minutes' WHERE item_id = $1 AND key LIKE '%.bitmap.json'`, resumeTitle)
	again := deploy.bitmapPlayed(map[string]any{
		"titleId": resumeTitle, "subtitleTrackId": resumePGS, "device": declaredBitmap(phone()), "startMs": 301_000,
	})
	wantBitmapShape(t, "replayed manifest", wantBitmapManifest(t, "replayed manifest", fetch(t, deploy.base, bitmapManifestLink(again, resumePGS), nil)),
		2, []int{0, 1}, true, subtitles.BitmapCanvas{Width: 1280, Height: 720})
	if state := deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE item_id = $1 AND key LIKE '%.bitmap.json' AND state = 'done' AND attempts = 1`, resumeTitle); state != 1 {
		t.Errorf("already-read bitmap job is not done with 1 attempt after replay (matched %d rows)", state)
	}
	deploy.end(deploy.credential, again.ID)
}
