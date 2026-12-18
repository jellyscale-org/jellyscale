package spec

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"jellyscale/internal/media"
)

// loadHDRCopyCapture reads compat/captures/hdr-copy-12.4.json: plain HDR10, HLG
// and HDR10+ films as the scan stores their video, with the master playlists
// Jellyfin 12.4 wrote for them.
func loadHDRCopyCapture(t *testing.T) dolbyVisionCapture {
	t.Helper()
	raw, err := os.ReadFile("../../compat/captures/hdr-copy-12.4.json")
	if err != nil {
		t.Fatal(err)
	}
	var capture dolbyVisionCapture
	if err := json.Unmarshal(raw, &capture); err != nil {
		t.Fatal(err)
	}
	return capture
}

// plainHDRFilm is a copyable MKV with AC3 whose video is the stream the capture lists.
func plainHDRFilm(t *testing.T, video json.RawMessage) Source {
	t.Helper()
	source := copyable("mkv", "ac3")
	if err := json.Unmarshal(video, &source.Streams[0]); err != nil {
		t.Fatal(err)
	}
	return source
}

// The master playlist of a copied HDR film says what the client will be shown:
// PQ or HLG, not SDR (a copy labelled SDR is shown washed out), the codec
// string, and for HDR10+ the cdm4 supplemental codec, as Jellyfin writes them.
func TestMasterNamesTheRangeOfACopiedPlainHDRFile(t *testing.T) {
	capture := loadHDRCopyCapture(t)
	main := strings.NewReplacer("hvc1.1.4.", "hvc1.1.6.")
	for file, entry := range capture.Files {
		t.Run(file, func(t *testing.T) {
			variants := entry.PlaybackInfo["hdr10"].MasterVariants
			source := plainHDRFilm(t, entry.Video)
			text := Master(Spec{Copy: true, Width: 640, Height: 360, VideoBitrate: 4_000_000, AudioBitrate: 128_000}, source, "q")
			first := strings.Split(strings.SplitN(text, "#EXT-X-STREAM-INF:", 2)[1], "\n")[0]
			got := map[string]string{}
			for _, key := range []string{"VIDEO-RANGE", "CODECS", "SUPPLEMENTAL-CODECS"} {
				if m := regexp.MustCompile(`[,:]` + key + `=("[^"]*"|[^,]*)`).FindStringSubmatch(":" + first); m != nil {
					got[key] = strings.Trim(m[1], `"`)
				}
			}
			for key, want := range variants[0] {
				if got[key] != main.Replace(want) {
					t.Errorf("%s is %q, Jellyfin writes %q\n%s", key, got[key], want, text)
				}
			}
			if len(got) != len(variants[0]) {
				t.Errorf("attributes %v, Jellyfin %v", got, variants[0])
			}
		})
	}
}

// The stream role accepts the copy of every plain HDR film in HEVC and AV1 that
// the api offers, and still refuses what no client could show: a film whose
// range was not scanned yet and a Dolby Vision profile 5 file.
func TestStreamAcceptsTheCopyOfPlainHDR(t *testing.T) {
	capture := loadHDRCopyCapture(t)
	for file, entry := range capture.Files {
		t.Run(file, func(t *testing.T) {
			source := plainHDRFilm(t, entry.Video)
			if !source.CanCopy() {
				t.Fatal("CanCopy is false")
			}
			if _, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, Copy: true}, source); err != nil {
				t.Errorf("copy refused: %v", err)
			}
		})
	}
	unscanned := plainHDRFilm(t, capture.Files["Plain Pq Film (1991)"].Video)
	unscanned.Streams[0].VideoRangeType = ""
	if unscanned.CanCopy() {
		t.Error("a film whose range is not scanned yet is copied")
	}
}

// Rolling update, same release: a copy the api offers is one a stream replica of the same release serves, for every
// film in the captures (a guard that fails if CanCopy outgrows what the spec accepts).
func TestStreamServesEveryCopyTheAPIOffers(t *testing.T) {
	offered := 0
	for _, capture := range []dolbyVisionCapture{loadDolbyVisionCapture(t), loadHDRCopyCapture(t)} {
		for file, entry := range capture.Files {
			source := plainHDRFilm(t, entry.Video)
			if !source.CanCopy() {
				continue
			}
			offered++
			if _, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, Copy: true}, source); err != nil {
				t.Errorf("%s: CanCopy offers a copy and the spec refuses it: %v", file, err)
			}
		}
	}
	// Every captured film but the two without a base layer of their own.
	if offered != 16 {
		t.Errorf("%d copies were offered, want 16: the check must look at every film the rule copies", offered)
	}
}

// Rolling update, the previous release's api: every copy it offered (SDR, a Dolby
// Vision base layer, and H.264 in any range) is still served by this release's
// stream replica, whatever the order the replicas are replaced in.
func TestStreamServesEveryCopyThePreviousReleaseOffered(t *testing.T) {
	for name, change := range map[string]struct {
		codec string
		set   func(*Stream)
	}{
		"hevc sdr":                 {"hevc", func(v *Stream) { v.VideoRangeType = "SDR" }},
		"av1 sdr":                  {"av1", func(v *Stream) { v.VideoRangeType = "SDR" }},
		"h264 sdr":                 {"h264", func(v *Stream) { v.VideoRangeType = "SDR" }},
		"h264 hdr10":               {"h264", func(v *Stream) { v.VideoRangeType, v.ColorTransfer = "HDR10", media.Ptr(PQ) }},
		"h264 hlg":                 {"h264", func(v *Stream) { v.VideoRangeType, v.ColorTransfer = "HLG", media.Ptr(HLG) }},
		"dolby vision 8.1":         {"hevc", func(v *Stream) { v.VideoRangeType = "DOVIWithHDR10" }},
		"dolby vision 8.4":         {"hevc", func(v *Stream) { v.VideoRangeType = "DOVIWithHLG" }},
		"dolby vision 8.2":         {"hevc", func(v *Stream) { v.VideoRangeType = "DOVIWithSDR" }},
		"dolby vision 7":           {"hevc", func(v *Stream) { v.VideoRangeType = "DOVIWithEL" }},
		"dolby vision 10.1 in av1": {"av1", func(v *Stream) { v.VideoRangeType = "DOVIWithHDR10" }},
	} {
		t.Run(name, func(t *testing.T) {
			source := copyable("mkv", "ac3")
			video := &source.Streams[0]
			video.Codec, video.Profile, video.Level, video.BitDepth = change.codec, "Main 10", 153, 10
			if change.codec == "av1" {
				video.Profile, video.Level = "Main", 8
			}
			if change.codec == "h264" {
				video.Profile, video.Level = "High 10", 41
			}
			change.set(video)
			if _, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, Copy: true}, source); err != nil {
				t.Errorf("copy refused: %v", err)
			}
		})
	}
}
