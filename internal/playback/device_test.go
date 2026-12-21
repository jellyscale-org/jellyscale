package playback

import (
	"testing"

	"jellyscale/internal/media"
)

func dv7Picture() media.Picture {
	return media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		FrameRate: 23.976, BitDepth: 10, Transfer: "smpte2084",
		DolbyVision: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6},
	}
}

// A profile 7 picture is shown as its HDR10 base layer by a device that lists
// HDR10 and not profile 7, and the file is copied with the Dolby Vision layers
// removed rather than sent as it is. A device that lists profile 7 shows the
// picture as Dolby Vision and keeps the file as it is.
func TestADolbyVisionProfile7PictureIsShownAsItsHDR10BaseLayerOrAsDolbyVision(t *testing.T) {
	hdr10 := VideoCapability{Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
		MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"hdr10"}}
	shown, ok := hdr10.shows(dv7Picture())
	if !ok || shown != "hdr10" {
		t.Fatalf("HDR10 shows the picture as %q, %v; want hdr10, true", shown, ok)
	}
	if !stripsDolbyVision(dv7Picture(), shown) {
		t.Error("a profile 7 picture shown as HDR10 must be copied without its Dolby Vision layers")
	}

	dolbyVision := hdr10
	dolbyVision.Ranges = []string{"dolby-vision"}
	dolbyVision.DolbyVisionProfiles = []int{7}
	if shown, ok := dolbyVision.shows(dv7Picture()); !ok || shown != "dolby-vision" {
		t.Fatalf("Dolby Vision profile 7 shows the picture as %q, %v; want dolby-vision, true", shown, ok)
	}
	if stripsDolbyVision(dv7Picture(), "dolby-vision") {
		t.Error("a profile 7 picture shown as Dolby Vision must be sent as it is")
	}

	// Only a compatibility id of 6 promises an HDR10 base.
	noBase := dv7Picture()
	noBase.DolbyVision.Compatibility = 1
	if _, ok := hdr10.shows(noBase); ok {
		t.Error("a profile 7 picture without an HDR10 base was shown as HDR10")
	}
}

// A picture the device takes in everything but its range is re-encoded, and
// range-not-played is the reason it names. A profile 7 picture the device shows
// as its HDR10 base layer is not re-encoded: it is copied with the Dolby Vision
// layers removed, which is no reason of its own, so the picture has none to name.
func TestARangeTheDeviceCannotShowIsTheReasonItsPictureIsReEncoded(t *testing.T) {
	hdr10 := dv7Picture()
	hdr10.DolbyVision = nil
	for _, test := range []struct {
		name    string
		picture media.Picture
		ranges  []string
		want    string // "" for a picture the device shows.
	}{
		{"hdr10 on a device that lists sdr", hdr10, []string{"sdr"}, "range-not-played"},
		{"dolby vision 7 on a device that lists sdr", dv7Picture(), []string{"sdr"}, "range-not-played"},
		{"dolby vision 7 on a device that lists hdr10", dv7Picture(), []string{"sdr", "hdr10"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			device := Device{Video: []VideoCapability{{Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: test.ranges}}}
			if got := device.pictureLimitFact(test.picture); got != test.want {
				t.Errorf("the picture's reason is %q, want %q", got, test.want)
			}
		})
	}
}

// A device shows a picture in the range it lists: its own, or the base layer that a screen without that range falls
// back to (HDR10+ as HDR10, and Dolby Vision profile 8 as the layer its compatibility id names). A picture whose range
// the device lists in neither way is not shown, which keeps Dolby Vision profile 5, whose base layer is no picture, away
// from a device that does not list profile 5. Only a profile 7 picture, which the test above covers, has Dolby Vision
// layers to strip from its base layer.
func TestEveryKindOfHDRIsShownInTheRangeTheDeviceLists(t *testing.T) {
	picture := func(transfer string, change func(*media.Picture)) media.Picture {
		picture := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			FrameRate: 23.976, BitDepth: 10, Transfer: transfer}
		if change != nil {
			change(&picture)
		}
		return picture
	}
	dolbyVision := func(transfer string, profile, compatibility int) media.Picture {
		return picture(transfer, func(p *media.Picture) {
			p.DolbyVision = &media.DolbyVision{Profile: profile, Level: 6, Compatibility: compatibility}
		})
	}
	const pq, hlg, sdr = "smpte2084", "arib-std-b67", "bt709"
	hdr10Plus := picture(pq, func(p *media.Picture) { p.HDR10Plus = true })
	for _, test := range []struct {
		name     string
		picture  media.Picture
		ranges   []string
		profiles []int  // The Dolby Vision profiles the device lists.
		shown    string // "" for a picture the device cannot show.
	}{
		{"sdr", picture(sdr, nil), []string{"sdr"}, nil, "sdr"},
		{"hdr10 on a device with no hdr", picture(pq, nil), []string{"sdr"}, nil, ""},
		{"hdr10", picture(pq, nil), []string{"sdr", "hdr10"}, nil, "hdr10"},
		{"hdr10+ on a device that lists it", hdr10Plus, []string{"sdr", "hdr10", "hdr10-plus"}, nil, "hdr10-plus"},
		{"hdr10+ on a device that lists hdr10", hdr10Plus, []string{"sdr", "hdr10"}, nil, "hdr10"},
		{"hdr10+ on a device with no hdr", hdr10Plus, []string{"sdr"}, nil, ""},
		{"hlg", picture(hlg, nil), []string{"sdr", "hlg"}, nil, "hlg"},
		{"hlg on a device that lists hdr10 only", picture(hlg, nil), []string{"sdr", "hdr10"}, nil, ""},
		{"dolby vision 5 on a device that lists profile 5", dolbyVision(pq, 5, 0), []string{"dolby-vision"}, []int{5}, "dolby-vision"},
		{"dolby vision 5 on a device with hdr10", dolbyVision(pq, 5, 0), []string{"sdr", "hdr10"}, nil, ""},
		{"dolby vision 5 on a device that lists profile 8", dolbyVision(pq, 5, 0), []string{"hdr10", "dolby-vision"}, []int{8}, ""},
		{"dolby vision 8.1 on a device that lists profile 8", dolbyVision(pq, 8, 1), []string{"dolby-vision"}, []int{8}, "dolby-vision"},
		{"dolby vision 8.1 on a device with hdr10", dolbyVision(pq, 8, 1), []string{"sdr", "hdr10"}, nil, "hdr10"},
		{"dolby vision 8.1 on a device with no hdr", dolbyVision(pq, 8, 1), []string{"sdr"}, nil, ""},
		{"dolby vision 8.2 on a device with no hdr", dolbyVision(sdr, 8, 2), []string{"sdr"}, nil, "sdr"},
		{"dolby vision 8.4 on a device with hlg", dolbyVision(hlg, 8, 4), []string{"sdr", "hlg"}, nil, "hlg"},
		{"dolby vision 8.4 on a device with hdr10 only", dolbyVision(hlg, 8, 4), []string{"sdr", "hdr10"}, nil, ""},
		{"dolby vision 8 whose reading gives no compatibility", dolbyVision(pq, 8, 0), []string{"sdr", "hdr10"}, nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			video := VideoCapability{Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153, MaxWidth: 3840, MaxHeight: 2160,
				MaxFrameRate: 60, Ranges: test.ranges, DolbyVisionProfiles: test.profiles}
			shown, ok := video.shows(test.picture)
			if shown != test.shown || ok != (test.shown != "") {
				t.Errorf("shown as %q, %v; want %q, %v", shown, ok, test.shown, test.shown != "")
			}
			if stripsDolbyVision(test.picture, shown) {
				t.Error("Dolby Vision layers stripped from a picture that is not profile 7")
			}
		})
	}
}
