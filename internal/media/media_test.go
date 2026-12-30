package media

import (
	"encoding/json"
	"testing"
)

func TestPictureHDR(t *testing.T) {
	cases := []struct {
		name    string
		picture Picture
		wantHDR string
		wantVRT string
	}{
		{"sdr empty transfer", Picture{}, "sdr", "SDR"},
		{"sdr bt709", Picture{Transfer: "bt709"}, "sdr", "SDR"},
		{"hdr10", Picture{Transfer: "smpte2084"}, "hdr10", "HDR10"},
		{"hdr10 plus", Picture{Transfer: "smpte2084", HDR10Plus: true}, "hdr10-plus", "HDR10Plus"},
		{"hlg", Picture{Transfer: "arib-std-b67"}, "hlg", "HLG"},
		{"dv 5", Picture{Transfer: "smpte2084", DolbyVision: &DolbyVision{Profile: 5, Level: 6, Compatibility: 0}}, "dolby-vision", "DOVI"},
		{"dv 7", Picture{Transfer: "smpte2084", DolbyVision: &DolbyVision{Profile: 7, Level: 6, Compatibility: 6}}, "dolby-vision", "DOVIWithEL"},
		{"dv 7 hdr10+", Picture{Transfer: "smpte2084", HDR10Plus: true, DolbyVision: &DolbyVision{Profile: 7, Level: 6, Compatibility: 6}}, "dolby-vision", "DOVIWithELHDR10Plus"},
		{"dv 8.1", Picture{Transfer: "smpte2084", DolbyVision: &DolbyVision{Profile: 8, Level: 6, Compatibility: 1}}, "dolby-vision", "DOVIWithHDR10"},
		{"dv 8.1 hdr10+", Picture{Transfer: "smpte2084", HDR10Plus: true, DolbyVision: &DolbyVision{Profile: 8, Level: 10, Compatibility: 1}}, "dolby-vision", "DOVIWithHDR10Plus"},
		{"dv 8.2", Picture{Transfer: "bt709", DolbyVision: &DolbyVision{Profile: 8, Level: 6, Compatibility: 2}}, "dolby-vision", "DOVIWithSDR"},
		{"dv 8.3 pq", Picture{Transfer: "smpte2084", DolbyVision: &DolbyVision{Profile: 8, Level: 6, Compatibility: 3}}, "dolby-vision", "HDR10"},
		{"dv 8.3 hlg", Picture{Transfer: "arib-std-b67", DolbyVision: &DolbyVision{Profile: 8, Level: 6, Compatibility: 3}}, "dolby-vision", "HLG"},
		{"dv 10.3 sdr", Picture{Transfer: "bt709", DolbyVision: &DolbyVision{Profile: 10, Level: 6, Compatibility: 3}}, "dolby-vision", "SDR"},
		{"dv 8.4", Picture{Transfer: "arib-std-b67", DolbyVision: &DolbyVision{Profile: 8, Level: 6, Compatibility: 4}}, "dolby-vision", "DOVIWithHLG"},
		{"dv unknown profile", Picture{Transfer: "smpte2084", DolbyVision: &DolbyVision{Profile: 4, Level: 6, Compatibility: 0}}, "dolby-vision", "DOVIInvalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.picture.HDR(); got != tc.wantHDR {
				t.Errorf("HDR() = %q, want %q", got, tc.wantHDR)
			}
			if got := tc.picture.Stream().VideoRangeType; got != tc.wantVRT {
				t.Errorf("Stream().VideoRangeType = %q, want %q", got, tc.wantVRT)
			}
		})
	}
}

// A commentary or audio-description track named only in its title is told
// apart from an ordinary track, whatever the case or a hyphen in its name.
func TestTitleFlags(t *testing.T) {
	cases := []struct {
		title                         string
		wantCommentary, wantDescribed bool
	}{
		{"", false, false},
		{"English Stereo", false, false},
		{"Director commentary", true, false},
		{"Commentary", true, false},
		{"COMMENTARY", true, false},
		{"Commentary1", true, false},
		{"Commentary2", true, false},
		{"DirectorsCommentary", true, false},
		{"AudioCommentary", true, false},
		{"DVDCommentary", true, false},
		{"解説Commentary", true, false},
		{"Audio Description", false, true},
		{"Audio-Description", false, true},
		{"English audio descriptive", false, true},
		{"English (No Commentary)", false, false},
		{"Non-Commentary", false, false},
		{"Without Commentary", false, false},
		{"Not Commentary", false, false},
		{"No Commentary (Commentary)", true, false},
	}
	for _, tc := range cases {
		commentary, described := TitleFlags(tc.title)
		if commentary != tc.wantCommentary || described != tc.wantDescribed {
			t.Errorf("TitleFlags(%q) = %v, %v, want %v, %v", tc.title, commentary, described, tc.wantCommentary, tc.wantDescribed)
		}
	}
}

func TestIsSDHTitle(t *testing.T) {
	cases := []struct {
		title string
		want  bool
	}{
		{"", false},
		{"English", false},
		{"Subtitles", false},
		{"Commentary", false},
		{"Forced", false},
		{"SDH", true},
		{"sdh", true},
		{"Sdh", true},
		{"English (SDH)", true},
		{"English [SDH]", true},
		{"English - SDH", true},
		{"SDH English", true},
		{"English_SDH", true},
		{"en-sdh", true},
		{"English.SDH", true},
		{"English/SDH", true},
		{"English (SDH, forced)", true},
		{"English (SDH) 2", true},
		{"asdh", false},
		{"sdhs", false},
		{"asdhs", false},
		{"sdh1", false},
		{"1sdh", false},
		{"English SDHtrack", false},
		{"mysdh", false},
		{"éSDH", false},
		{"SDHñ", false},
		{"English (non-SDH)", false},
		{"[Non-SDH]", false},
		{"Non SDH", false},
		{"no SDH", false},
		{"without SDH", false},
		{"non\u2013SDH", false},
		{"English (non-SDH) (SDH)", true},
	}
	for _, tc := range cases {
		if got := IsSDHTitle(tc.title); got != tc.want {
			t.Errorf("IsSDHTitle(%q) = %v, want %v", tc.title, got, tc.want)
		}
	}
}

func TestIsSignsAndSongsTitle(t *testing.T) {
	cases := []struct {
		title string
		want  bool
	}{
		{"", false},
		{"English", false},
		{"English (SDH)", false},
		{"Forced", false},
		{"English (Forced)", false},
		{"English (Non-Forced)", false},
		{"Unforced", false},
		{"Commentary", false},
		{"Sign Language", false},
		{"Designs", false},
		{"Assigns", false},
		{"Ensigns", false},
		{"Songbird", false},
		{"Signs & Songs", true},
		{"signs and songs", true},
		{"Signs/Songs", true},
		{"Signs + Songs", true},
		{"Signs-Songs", true},
		{"Signs only", true},
		{"English (Signs Only)", true},
		{"Songs & Signs", true},
		{"Songs/Signs", true},
		{"Signs", true},
		{"Songs", true},
		{"Forced / Signs", true},
		{"English (Forced) [Signs & Songs]", true},
		{"English (Non-Forced) (Signs)", true},
		{"Signs Only (No Dialogue)", true},
		{"No Dialogue - Signs & Songs", true},
		{"No Dialogue (Signs)", true},
		{"Without Dialogue - Signs", true},
		{"Non-Dialogue Signs", true},
		{"Signs only (no full dialogue)", true},
		{"Signs & Songs (without full dialogue)", true},
		{"Signs & Songs (English Dialogue)", true},
		{"Signs & Songs (for dubbed dialogue)", true},
		{"Signs (Dialogue-free)", true},
		{"Songs & Signs - Complete", true},
		{"Full Signs & Songs", true},
		{"Complete Signs/Songs", true},
		{"Signs & Songs [Full]", true},
		{"Karaoke + Signs", true},
		{"Lyrics + Songs", true},
		{"OP/ED + Signs", true},
		{"Typeset + Signs", true},
		{"Signs & Songs (Non-Forced)", true},
		{"English - Signs", true},
		{"English (Songs)", true},
		{"SDH + Songs", false},
		{"English SDH, Signs & Songs", false},
		{"Dialogue & Signs", false},
		{"Dialogues & Signs", false},
		{"Signs & Dialogue", false},
		{"Subtitles + Signs", false},
		{"Subs + Signs", false},
		{"English (all text, Signs)", false},
		{"English + Signs", false},
		{"English w/ Signs", false},
		{"Signs included", false},
		{"English plus Signs", false},
		{"English (w/ Signs & Songs)", false},
		{"Full + Signs", false},
		{"Full & Signs", false},
		{"Full (Signs & Songs)", false},
		{"Full / Signs", false},
		{"Full - Signs", false},
		{"Signs & Full Subtitles", false},
		{"Signs and Full", false},
		{"Full (with Signs)", false},
		{"Full (with Signs & Songs)", false},
		{"Full Subtitles (Signs)", false},
		{"Full dialogue + songs", false},
		{"Complete + Signs", false},
		{"English (with Signs)", false},
		{"English (with Signs & Songs)", false},
		{"English (with Signs and Songs)", false},
		{"English (including Signs)", false},
		{"English (incl. Songs)", false},
		{"Non-Signs", false},
		{"No Signs", false},
		{"English (No Signs)", false},
		{"Without Signs", false},
		{"No Signs or Songs", false},
		{"Without Signs & Songs", false},
		{"Non-Songs", false},
	}
	for _, tc := range cases {
		if got := IsSignsAndSongsTitle(tc.title); got != tc.want {
			t.Errorf("IsSignsAndSongsTitle(%q) = %v, want %v", tc.title, got, tc.want)
		}
	}
}

func TestIsForcedTitle(t *testing.T) {
	cases := []struct {
		title string
		want  bool
	}{
		{"", false},
		{"English", false},
		{"Forced", true},
		{"English (Forced)", true},
		{"Forced / Signs", true},
		{"English (Non-Forced)", false},
		{"Non-Forced", false},
		{"No Forced", false},
		{"Without Forced", false},
		{"Not Forced", false},
		{"English (non-forced) (forced)", true},
		{"Unforced", false},
		{"Enforced", false},
	}
	for _, tc := range cases {
		if got := IsForcedTitle(tc.title); got != tc.want {
			t.Errorf("IsForcedTitle(%q) = %v, want %v", tc.title, got, tc.want)
		}
	}
}

func TestReadingJSONAndStreams(t *testing.T) {
	beside, err := json.Marshal(Reading{})
	if err != nil {
		t.Fatal(err)
	}
	if string(beside) != `{"tracks":[],"attachments":[]}` {
		t.Fatalf("empty reading marshaled to %s, want {\"tracks\":[],\"attachments\":[]}", beside)
	}

	reading := Reading{
		Picture: &Picture{
			Index: 0, Codec: "hevc", Profile: "Main 10", Level: 153,
			Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24,
			LengthMs: 2000, Transfer: "smpte2084", HDR10Plus: true,
			DolbyVision: &DolbyVision{Profile: 8, Level: 10, Compatibility: 1},
		},
		Tracks: []Track{
			{Index: 1, Kind: "audio", Codec: "aac", Language: "eng", Channels: 2, SampleRate: 48000, Default: true},
			{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "spa", Width: 1920, Height: 1080, Image: true},
			{Index: 3, Kind: "subtitle", Codec: "dvd_subtitle", Image: true, Beside: true, Key: "a.idx", Version: "v1", PartnerKey: "a.sub", PartnerVersion: "v2", Fingerprint: "fp"},
			{Index: 4, Kind: "subtitle", Codec: "dvb_subtitle", Image: true},
		},
		Attachments: []Attachment{
			{Index: 5, FileName: "Regular.ttf", MimeType: "font/ttf"},
		},
	}

	streams := reading.Streams()
	if len(streams) != 6 {
		t.Fatalf("got %d streams, want 6", len(streams))
	}
	if streams[0].Type != "Video" || streams[0].DurationTicks != 20_000_000 || streams[0].VideoRangeType != "DOVIWithHDR10Plus" || streams[0].Transfer() != "smpte2084" {
		t.Fatalf("picture stream: %+v", streams[0])
	}
	if streams[1].Type != "Audio" || !streams[1].IsDefault || streams[1].IsImageSubtitleStream != nil {
		t.Fatalf("audio stream: %+v", streams[1])
	}
	if streams[2].Type != "Subtitle" || streams[2].Codec != "PGSSUB" || !streams[2].IsImage() || !streams[2].SupportsExternalStream {
		t.Fatalf("pgs stream: %+v", streams[2])
	}
	if streams[3].Codec != "DVDSUB" || !streams[3].IsExternal || !streams[3].IsBeside || streams[3].Path != "a.idx" || streams[3].FileETag != "v1" || streams[3].SubPath != "a.sub" || streams[3].SubETag != "v2" {
		t.Fatalf("vobsub stream: %+v", streams[3])
	}
	if streams[4].Codec != "DVBSUB" || !streams[4].IsImage() || streams[4].SupportsExternalStream {
		t.Fatalf("dvb stream: %+v", streams[4])
	}
	if streams[5].Type != "Attachment" || streams[5].FileName != "Regular.ttf" || streams[5].MimeType != "font/ttf" {
		t.Fatalf("attachment stream: %+v", streams[5])
	}
}

func TestDolbyVisionEnhancementLayerJSONAndCompatibility(t *testing.T) {
	// Profile 7 persists mel, fel, and unknown explicitly.
	for _, layer := range []string{DolbyVisionMEL, DolbyVisionFEL, DolbyVisionUnknown} {
		t.Run("p7_"+layer, func(t *testing.T) {
			pic := Picture{
				Index: 0, Codec: "hevc", Transfer: "smpte2084",
				DolbyVision: &DolbyVision{Profile: 7, Level: 6, Compatibility: 6, EnhancementLayer: layer},
			}
			raw, err := json.Marshal(pic.DolbyVision)
			if err != nil {
				t.Fatal(err)
			}
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil {
				t.Fatal(err)
			}
			if got, ok := obj["enhancementLayer"]; !ok || got != layer {
				t.Fatalf("enhancementLayer = (%v, %v), want %q in %s", got, ok, layer, raw)
			}
			var decoded DolbyVision
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.EnhancementLayer != layer {
				t.Fatalf("decoded EnhancementLayer = %q, want %q", decoded.EnhancementLayer, layer)
			}
			// Classification is a source fact only and must not alter playback range type.
			if got := pic.Stream().VideoRangeType; got != "DOVIWithEL" {
				t.Fatalf("VideoRangeType = %q, want DOVIWithEL", got)
			}
		})
	}

	// Non-Profile-7 Dolby Vision omits enhancementLayer.
	for _, profile := range []int{5, 8, 10} {
		dv := DolbyVision{Profile: profile, Level: 6, Compatibility: 1}
		raw, err := json.Marshal(dv)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		if _, has := obj["enhancementLayer"]; has {
			t.Fatalf("profile %d unexpectedly serialized enhancementLayer: %s", profile, raw)
		}
	}

	// Pre-upgrade Profile 7 and Profile 8 readings without enhancementLayer unmarshal cleanly.
	for _, raw := range []string{
		`{"picture":{"index":0,"codec":"hevc","transfer":"smpte2084","dolbyVision":{"profile":7,"level":6,"compatibility":6}},"tracks":[],"attachments":[]}`,
		`{"picture":{"index":0,"codec":"hevc","transfer":"smpte2084","dolbyVision":{"profile":8,"level":10,"compatibility":1}},"tracks":[],"attachments":[]}`,
	} {
		var reading Reading
		if err := json.Unmarshal([]byte(raw), &reading); err != nil {
			t.Fatalf("unmarshal pre-upgrade reading: %v", err)
		}
		if reading.Picture == nil || reading.Picture.DolbyVision == nil {
			t.Fatalf("missing dolbyVision in decoded reading: %+v", reading)
		}
		if reading.Picture.DolbyVision.EnhancementLayer != "" {
			t.Fatalf("pre-upgrade EnhancementLayer = %q, want empty", reading.Picture.DolbyVision.EnhancementLayer)
		}
		if reading.Picture.HDR() != "dolby-vision" {
			t.Fatalf("HDR() = %q, want dolby-vision", reading.Picture.HDR())
		}
	}
}
