package spec

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"jellyscale/internal/media"
)

// dolbyVisionCapture is compat/captures/dolby-vision-12.4.json: a film of each
// kind of HDR as the scan stores its video, with the master playlists Jellyfin
// 12.4 wrote for it.
type dolbyVisionCapture struct {
	Files map[string]struct {
		Video        json.RawMessage `json:"video"`
		PlaybackInfo map[string]struct {
			MasterVariants []map[string]string `json:"masterVariants"`
		} `json:"playbackInfo"`
	} `json:"files"`
}

func loadDolbyVisionCapture(t *testing.T) dolbyVisionCapture {
	t.Helper()
	raw, err := os.ReadFile("../../compat/captures/dolby-vision-12.4.json")
	if err != nil {
		t.Fatal(err)
	}
	var capture dolbyVisionCapture
	if err := json.Unmarshal(raw, &capture); err != nil {
		t.Fatal(err)
	}
	return capture
}

// capturedFilm is a copyable MP4 with AAC whose video stream is the one the
// capture lists, as the scan stores it: Jellyfin's own keys (VideoRangeType,
// DvProfile, DvBlSignalCompatibilityId, Hdr10PlusPresentFlag and the like).
func capturedFilm(t *testing.T, video json.RawMessage) Source {
	t.Helper()
	source := copyable("mp4", "aac")
	if err := json.Unmarshal(video, &source.Streams[0]); err != nil {
		t.Fatal(err)
	}
	return source
}

// copiedByJellyfin is true when the first variant of the master playlist is
// not the H.264 re-encode: the file's own video is sent.
func copiedByJellyfin(variants []map[string]string) bool {
	return len(variants) > 0 && !strings.HasPrefix(variants[0]["CODECS"], "avc1")
}

// The master playlist of a copied file names the base layer the client will
// play: its range, the plain codec string, and for Dolby Vision the codec
// string and the compatibility brand of the Dolby Vision stream it also is
// (SUPPLEMENTAL-CODECS), exactly as Jellyfin writes them.
func TestMasterNamesTheBaseLayerOfACopiedDolbyVisionFile(t *testing.T) {
	capture := loadDolbyVisionCapture(t)
	// jellyscale writes hvc1.1.6 for Main, where Jellyfin writes hvc1.1.4: the
	// same stream.
	main := strings.NewReplacer("hvc1.1.4.", "hvc1.1.6.")
	copies := 0
	for file, entry := range capture.Files {
		var variants []map[string]string
		for _, decision := range entry.PlaybackInfo {
			if copiedByJellyfin(decision.MasterVariants) {
				variants = decision.MasterVariants
			}
		}
		if variants == nil {
			continue
		}
		copies++
		t.Run(file, func(t *testing.T) {
			source := capturedFilm(t, entry.Video)
			spec := Spec{Copy: true, Width: 640, Height: 360, VideoBitrate: 4_000_000, AudioBitrate: 128_000}
			text := StreamInf(spec, source)
			first := text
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
	if copies != 8 {
		t.Errorf("%d films are copied in the capture, want 8", copies)
	}
}

// What is encoded for a Dolby Vision file is the tone-mapped SDR picture, and
// the playlist says so, however the file is labelled.
func TestMasterOfAnEncodedDolbyVisionFileIsSDR(t *testing.T) {
	capture := loadDolbyVisionCapture(t)
	source := capturedFilm(t, capture.Files["Dolby Eight One Film (1996)"].Video)
	text := StreamInf(Spec{Width: 640, Height: 360, VideoBitrate: 4_000_000, AudioBitrate: 128_000}, source)
	for _, want := range []string{"VIDEO-RANGE=SDR", `CODECS="avc1.640033,mp4a.40.2"`} {
		if !strings.Contains(text, want) {
			t.Errorf("master lacks %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, "SUPPLEMENTAL-CODECS") {
		t.Errorf("an encoded stream is not Dolby Vision:\n%s", text)
	}
}

// A client that edits the URL to ask for the file's own video gets it only
// where Jellyfin would send it: not for profile 5, whose base layer is no
// picture a client without Dolby Vision can show (it comes out green and
// purple). HDR10 without Dolby Vision is copied.
func TestCopyOfDolbyVisionIsOnlyForABaseLayerThatIsAPicture(t *testing.T) {
	capture := loadDolbyVisionCapture(t)
	for file, copy := range map[string]bool{
		"Dolby Eight One Film (1996)":      true,
		"Dolby Eight One Plus Film (2002)": true,
		"Dolby Eight Four Film (1998)":     true,
		"Dolby Eight Two Film (1997)":      true,
		"Dolby Ten Film (2001)":            true,
		"Dolby Seven Film (1995)":          true,
		"Dolby Eight Zero Film (1999)":     true,
		"Dolby Five Film (1994)":           false,
		"Dolby Five Plus Film (2004)":      false,
		"Plain Pq Film (1991)":             true,
	} {
		t.Run(file, func(t *testing.T) {
			source := capturedFilm(t, capture.Files[file].Video)
			_, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, Copy: true}, source)
			if (err == nil) != copy {
				t.Errorf("copy spec: %v, want allowed %v", err, copy)
			}
			if got := source.CanCopyPicture(); got != copy {
				t.Errorf("CanCopyPicture %v, want %v", got, copy)
			}
		})
	}
}

// A profile 10 file with no compatibility id is Dolby Vision alone, as profile 5
// is: its base layer is no picture for a client without Dolby Vision, so no copy
// can name one. Each other compatibility id of profile 10 is copied, named by
// the base layer it promises.
func TestCopyOfDolbyVisionProfile10NeedsABaseLayerOfItsOwn(t *testing.T) {
	for _, test := range []struct {
		name          string
		compatibility int
		transfer      string
		copy          bool
	}{
		{"10.0 has no base layer", 0, PQ, false},
		{"10.1 has an HDR10 base layer", 1, PQ, true},
		{"10.2 has an SDR base layer", 2, "bt709", true},
		{"10.4 has an HLG base layer", 4, HLG, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := copyable("mp4", "aac")
			source.Streams[0] = media.Picture{
				Codec: "av1", Profile: "Main", Level: 8, Width: 3840, Height: 2160, FrameRate: 24, BitDepth: 10,
				Transfer:    test.transfer,
				DolbyVision: &media.DolbyVision{Profile: 10, Level: 10, Compatibility: test.compatibility},
			}.Stream()
			_, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, Copy: true}, source)
			if (err == nil) != test.copy {
				t.Errorf("copy spec: %v, want allowed %v", err, test.copy)
			}
			if got := source.CanCopyPicture(); got != test.copy {
				t.Errorf("CanCopyPicture %v, want %v", got, test.copy)
			}
		})
	}
}

func TestNoBaseLayerDolbyVisionGuardsToneMapAndCopyServe(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stream       Stream
		wantNoBase   bool
		wantToneMap  string
		wantCopySpec bool
	}{
		{
			name: "dv profile 5 hevc pq",
			stream: media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
				Transfer: PQ, DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0},
			}.Stream(),
			wantNoBase: true, wantToneMap: "", wantCopySpec: false,
		},
		{
			name: "dv profile 5 with non-zero compatibility hevc pq",
			stream: media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
				Transfer: PQ, DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 1},
			}.Stream(),
			wantNoBase: true, wantToneMap: "", wantCopySpec: false,
		},
		{
			name: "dv profile 5 h264 pq rejected by canServeCopy",
			stream: media.Picture{
				Codec: "h264", Profile: "High 10", Level: 51, Width: 1920, Height: 1080, BitDepth: 10,
				Transfer: PQ, DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0},
			}.Stream(),
			wantNoBase: true, wantToneMap: "", wantCopySpec: false,
		},
		{
			name: "dv profile 10.0 av1 pq",
			stream: media.Picture{
				Codec: "av1", Profile: "Main", Level: 13, Width: 3840, Height: 2160, BitDepth: 10,
				Transfer: PQ, DolbyVision: &media.DolbyVision{Profile: 10, Level: 10, Compatibility: 0},
			}.Stream(),
			wantNoBase: true, wantToneMap: "", wantCopySpec: false,
		},
		{
			name: "dv profile 10.0 h264 pq rejected by canServeCopy",
			stream: media.Picture{
				Codec: "h264", Profile: "High 10", Level: 51, Width: 1920, Height: 1080, BitDepth: 10,
				Transfer: PQ, DolbyVision: &media.DolbyVision{Profile: 10, Level: 10, Compatibility: 0},
			}.Stream(),
			wantNoBase: true, wantToneMap: "", wantCopySpec: false,
		},
		{
			name: "dv profile 8.0 hevc pq never tone maps",
			stream: media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
				Transfer: PQ, DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 0},
			}.Stream(),
			wantNoBase: true, wantToneMap: "", wantCopySpec: true,
		},
		{
			name: "dv profile 5 missing compat id",
			stream: Stream{
				Type: "Video", Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
				ColorTransfer: media.Ptr(PQ), VideoRangeType: "DOVI", DvProfile: media.Ptr(5),
			},
			wantNoBase: true, wantToneMap: "", wantCopySpec: false,
		},
		{
			name: "dv profile 4 compat 0 never tone maps",
			stream: media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
				Transfer: HLG, DolbyVision: &media.DolbyVision{Profile: 4, Level: 6, Compatibility: 0},
			}.Stream(),
			wantNoBase: true, wantToneMap: "", wantCopySpec: true,
		},
		{
			name: "dv profile 8.1 hevc pq has base layer",
			stream: media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
				Transfer: PQ, DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1},
			}.Stream(),
			wantNoBase: false, wantToneMap: PQ, wantCopySpec: true,
		},
		{
			name: "dv profile 7.6 hevc pq has base layer",
			stream: media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
				Transfer: PQ, DolbyVision: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6},
			}.Stream(),
			wantNoBase: false, wantToneMap: PQ, wantCopySpec: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := copyable("mp4", "aac")
			source.Streams[0] = tc.stream
			if got := NoBaseLayerDolbyVision(tc.stream); got != tc.wantNoBase {
				t.Errorf("NoBaseLayerDolbyVision = %v, want %v", got, tc.wantNoBase)
			}
			if got := source.HasNoBaseLayerDolbyVision(); got != tc.wantNoBase {
				t.Errorf("HasNoBaseLayerDolbyVision = %v, want %v", got, tc.wantNoBase)
			}
			if got := source.ToneMap(); got != tc.wantToneMap {
				t.Errorf("ToneMap = %q, want %q", got, tc.wantToneMap)
			}
			_, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, Copy: true}, source)
			if got := err == nil; got != tc.wantCopySpec {
				t.Errorf("copy NewSpec allowed = %v (err=%v), want %v", got, err, tc.wantCopySpec)
			}
			_, err = NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, VideoBitrate: 4_000_000, AudioBitrate: 192_000}, source)
			if got := err == nil; got != !tc.wantNoBase {
				t.Errorf("reencode NewSpec allowed = %v (err=%v), want %v", got, err, !tc.wantNoBase)
			}
		})
	}
}
