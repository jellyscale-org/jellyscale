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
