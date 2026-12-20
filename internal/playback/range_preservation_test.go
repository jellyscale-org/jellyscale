package playback

import (
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// dolbyVisionOf is a picture whose base layer is in the transfer, with Dolby
// Vision of the profile and compatibility id on top.
func dolbyVisionOf(transfer string, profile, compatibility int) media.Picture {
	return media.Picture{Transfer: transfer, DolbyVision: &media.DolbyVision{Profile: profile, Level: 6, Compatibility: compatibility}}
}

// A delivery says what it kept of the film's own range, from the film's picture,
// the range the player is shown it in and whether it was re-encoded: the whole
// of it, only the base layer beneath its extras, or none of it because the
// range was mapped. Whatever the facts do not settle is unknown, never kept.
func TestRangePreservationSaysWhatADeliveryKeptOfTheFilmsRange(t *testing.T) {
	sdr, hdr10 := media.Picture{Transfer: "bt709"}, media.Picture{Transfer: spec.PQ}
	hlg, hdr10Plus := media.Picture{Transfer: spec.HLG}, media.Picture{Transfer: spec.PQ, HDR10Plus: true}
	for _, test := range []struct {
		name      string
		picture   media.Picture
		shown     string
		reencoded bool
		want      string
	}{
		// The film's own picture, as the file or copied into an HLS stream.
		{"SDR shown as SDR", sdr, "sdr", false, "full-preservation"},
		{"HDR10 shown as HDR10", hdr10, "hdr10", false, "full-preservation"},
		{"HLG shown as HLG", hlg, "hlg", false, "full-preservation"},
		{"HDR10+ shown as HDR10+", hdr10Plus, "hdr10-plus", false, "full-preservation"},
		{"Dolby Vision 8.1 shown as Dolby Vision", dolbyVisionOf(spec.PQ, 8, 1), "dolby-vision", false, "full-preservation"},
		{"Dolby Vision 7 shown as Dolby Vision", dolbyVisionOf(spec.PQ, 7, 6), "dolby-vision", false, "full-preservation"},
		{"Dolby Vision 10.1 shown as Dolby Vision", dolbyVisionOf(spec.PQ, 10, 1), "dolby-vision", false, "full-preservation"},
		{"Dolby Vision 5 shown as Dolby Vision", dolbyVisionOf(spec.PQ, 5, 0), "dolby-vision", false, "full-preservation"},

		{"HDR10+ shown as HDR10", hdr10Plus, "hdr10", false, "base-layer-preservation"},
		{"Dolby Vision 8.1 shown as HDR10", dolbyVisionOf(spec.PQ, 8, 1), "hdr10", false, "base-layer-preservation"},
		{"Dolby Vision 8.2 shown as SDR", dolbyVisionOf("bt709", 8, 2), "sdr", false, "base-layer-preservation"},
		{"Dolby Vision 8.4 shown as HLG", dolbyVisionOf(spec.HLG, 8, 4), "hlg", false, "base-layer-preservation"},
		{"Dolby Vision 7 stripped to its HDR10 base layer", dolbyVisionOf(spec.PQ, 7, 6), "hdr10", false, "base-layer-preservation"},

		// Facts that do not add up are not a claim of anything.
		{"an SDR picture with no range shown", sdr, "", false, "unknown"},
		{"an HDR10 picture with no range shown", hdr10, "", false, "unknown"},
		{"HDR10 shown as SDR with nothing converted", hdr10, "sdr", false, "unknown"},
		{"HDR10 shown as HLG with nothing converted", hdr10, "hlg", false, "unknown"},
		{"Dolby Vision 8.1 shown as SDR with nothing converted", dolbyVisionOf(spec.PQ, 8, 1), "sdr", false, "unknown"},
		{"Dolby Vision 5 shown as HDR10, which it has no base layer of", dolbyVisionOf(spec.PQ, 5, 0), "hdr10", false, "unknown"},
		{"Dolby Vision 10.0 shown as HDR10, which it has no base layer of", dolbyVisionOf(spec.PQ, 10, 0), "hdr10", false, "unknown"},

		// A re-encode is SDR, so what it kept depends on what the film's range was.
		{"SDR re-encoded", sdr, "sdr", true, "full-preservation"},
		{"HDR10 re-encoded and tone mapped", hdr10, "sdr", true, "range-conversion"},
		{"HLG re-encoded and tone mapped", hlg, "sdr", true, "range-conversion"},
		{"HDR10+ re-encoded and tone mapped", hdr10Plus, "sdr", true, "range-conversion"},
		{"Dolby Vision 8.1 re-encoded and tone mapped", dolbyVisionOf(spec.PQ, 8, 1), "sdr", true, "range-conversion"},
		{"Dolby Vision 8.4 re-encoded and tone mapped", dolbyVisionOf(spec.HLG, 8, 4), "sdr", true, "range-conversion"},
		{"Dolby Vision 7 re-encoded and tone mapped", dolbyVisionOf(spec.PQ, 7, 6), "sdr", true, "range-conversion"},
		{"Dolby Vision 10.1 re-encoded and tone mapped", dolbyVisionOf(spec.PQ, 10, 1), "sdr", true, "range-conversion"},
		{"Dolby Vision 8.2 re-encoded from its SDR base layer", dolbyVisionOf("bt709", 8, 2), "sdr", true, "base-layer-preservation"},
		{"Dolby Vision 10.2 re-encoded from its SDR base layer", dolbyVisionOf("bt709", 10, 2), "sdr", true, "base-layer-preservation"},
		{"Dolby Vision 5 re-encoded, with no base layer to keep", dolbyVisionOf(spec.PQ, 5, 0), "sdr", true, "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := rangePreservation(test.picture, test.shown, test.reencoded); got != test.want {
				t.Errorf("a %s picture shown as %q, re-encoded %v: %q, want %q",
					test.picture.HDR(), test.shown, test.reencoded, got, test.want)
			}
		})
	}
}

// ranged is a ready 4K HEVC film in the transfer, with HDR10+ and Dolby Vision
// when given.
func ranged(transfer string, hdr10Plus bool, dolbyVision *media.DolbyVision) (collection.Version, collection.Copy) {
	version, found := renditionFilm(3840, 2160, "hevc", "Main 10", 153, transfer)
	found.Reading.Picture.HDR10Plus, found.Reading.Picture.DolbyVision = hdr10Plus, dolbyVision
	return version, found
}

// Every rendition a device is offered says what it keeps of the film's range,
// beside how it is sent: the film's own picture keeps all of it, or its base
// layer when the screen lacks the extras, and a re-encode keeps it only where
// there was no HDR to map.
func TestRenditionsSayWhatEachChoiceKeepsOfTheRange(t *testing.T) {
	h264 := renditionVideo("h264", []string{"high"}, 52, 3840, 2160, "sdr")
	hevc := func(ranges ...string) Device {
		return renditionDevice(renditionVideo("hevc", []string{"main", "main-10"}, 153, 3840, 2160, ranges...), h264)
	}
	dolbyVision := func(profile, compatibility int) *media.DolbyVision {
		return &media.DolbyVision{Profile: profile, Level: 6, Compatibility: compatibility}
	}
	for _, test := range []struct {
		name        string
		transfer    string
		hdr10Plus   bool
		dolbyVision *media.DolbyVision
		device      Device
		over        string // How the film's own picture is delivered.
		hdr, shown  string // What it names, as before the fact.
		asItIs      string // What it keeps.
		reencoded   string // What every re-encode of it keeps.
	}{
		{name: "an SDR film an SDR screen plays", device: hevc("sdr"), over: "file", hdr: "sdr", shown: "sdr",
			asItIs: "full-preservation", reencoded: "full-preservation"},
		{name: "an HDR10 film an HDR10 screen plays", transfer: spec.PQ, device: hevc("sdr", "hdr10"), over: "file", hdr: "hdr10", shown: "hdr10",
			asItIs: "full-preservation", reencoded: "range-conversion"},
		{name: "an HDR10+ film an HDR10 screen plays", transfer: spec.PQ, hdr10Plus: true, device: hevc("sdr", "hdr10"), over: "file", hdr: "hdr10-plus", shown: "hdr10",
			asItIs: "base-layer-preservation", reencoded: "range-conversion"},
		{name: "a Dolby Vision 8.1 film an HDR10 screen plays", transfer: spec.PQ, dolbyVision: dolbyVision(8, 1), device: hevc("sdr", "hdr10"), over: "file", hdr: "dolby-vision", shown: "hdr10",
			asItIs: "base-layer-preservation", reencoded: "range-conversion"},
		{name: "a Dolby Vision 8.2 film an SDR screen plays", transfer: "bt709", dolbyVision: dolbyVision(8, 2), device: hevc("sdr"), over: "file", hdr: "dolby-vision", shown: "sdr",
			asItIs: "base-layer-preservation", reencoded: "base-layer-preservation"},
		{name: "a Dolby Vision 8.4 film an HLG screen plays", transfer: spec.HLG, dolbyVision: dolbyVision(8, 4), device: hevc("sdr", "hlg"), over: "file", hdr: "dolby-vision", shown: "hlg",
			asItIs: "base-layer-preservation", reencoded: "range-conversion"},
		// The file's Dolby Vision markers would make a client without profile 7
		// pick a Dolby Vision decoder, so its base layer goes over HLS with them
		// stripped, and is named as the HDR10 it is.
		{name: "a Dolby Vision 7 film an HDR10 screen plays", transfer: spec.PQ, dolbyVision: dolbyVision(7, 6), device: hevc("sdr", "hdr10"), over: "hls", hdr: "hdr10", shown: "hdr10",
			asItIs: "base-layer-preservation", reencoded: "range-conversion"},
	} {
		t.Run(test.name, func(t *testing.T) {
			version, found := ranged(test.transfer, test.hdr10Plus, test.dolbyVision)
			var original, reencodes int
			for _, each := range renditionsFor(test.device, version, found) {
				switch each.Picture.Sent {
				case "as-it-is":
					original++
					if each.Delivery != test.over || each.Picture.HDR != test.hdr || each.Picture.Shown != test.shown {
						t.Errorf("the film's own picture is %+v, want %s naming hdr %s shown %s", each, test.over, test.hdr, test.shown)
					}
					if each.Picture.RangePreservation != test.asItIs {
						t.Errorf("rendition %s sent as it is keeps %q, want %q", each.ID, each.Picture.RangePreservation, test.asItIs)
					}
				case "re-encoded":
					reencodes++
					want := test.reencoded
					if each.Picture.Shown != "sdr" {
						want = test.asItIs
					}
					if each.Picture.RangePreservation != want {
						t.Errorf("rendition %s re-encoded keeps %q, want %q", each.ID, each.Picture.RangePreservation, want)
					}
				}
			}
			if original != 1 || reencodes == 0 {
				t.Errorf("%d renditions of the film's own picture and %d re-encodes, want one and some", original, reencodes)
			}
		})
	}
}

// A Dolby Vision profile 7 picture a screen shows as its HDR10 base layer is
// sent with the Dolby Vision layers removed, and is then named HDR10, shown HDR10.
// What it kept is read from the film's own picture, which was Dolby Vision, and
// not from the HDR10 it is named: that is the base layer, not all of it.
func TestAStrippedDolbyVisionFilmSaysOnlyItsBaseLayerWasKept(t *testing.T) {
	version, found := ranged(spec.PQ, false, &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	device := renditionDevice(renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "hdr10"))
	chosen := candidate{version: version, copy: found, conversion: &conversion{made: spec.Spec{StripDolbyVision: true}}}

	sent := pictureSent(device, chosen)
	if sent.HDR != "hdr10" || sent.Shown != "hdr10" {
		t.Errorf("the stripped picture is named %q shown %q, want hdr10 for both", sent.HDR, sent.Shown)
	}
	if sent.RangePreservation != "base-layer-preservation" {
		t.Errorf("the stripped picture keeps %q, want base-layer-preservation", sent.RangePreservation)
	}

	started := answer(Request{TitleID: "title", Device: device}, chosen, nil, 0)
	if started.Picture.RangePreservation != "base-layer-preservation" ||
		started.Rendition.Picture.RangePreservation != "base-layer-preservation" {
		t.Errorf("the answer says the picture keeps %q and the rendition %q, want base-layer-preservation for both",
			started.Picture.RangePreservation, started.Rendition.Picture.RangePreservation)
	}
	if started.Rendition.Delivery != "hls" || started.Rendition.Picture.Sent != "as-it-is" {
		t.Errorf("the stripped film is %+v, want its own picture over HLS", started.Rendition)
	}
}

// A re-encode that tone maps names the loss of range, and the rendition the
// answer confirms says the same as the picture.
func TestAToneMappedReEncodeSaysItsRangeWasConverted(t *testing.T) {
	version, found := ranged(spec.PQ, false, nil)
	device := renditionDevice(renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	chosen := candidate{version: version, copy: found, conversion: &conversion{
		reencoded: true,
		picture: PictureSent{Codec: "h264", Width: 1920, Height: 1080, HDR: "hdr10", Shown: "sdr",
			FilmCodec: "hevc", FilmWidth: 3840, FilmHeight: 2160},
	}}
	started := answer(Request{TitleID: "title", Device: device}, chosen, nil, 0)
	if started.Picture.RangePreservation != "range-conversion" || started.Rendition.Picture.RangePreservation != "range-conversion" {
		t.Errorf("the answer says the picture keeps %q and the rendition %q, want range-conversion for both",
			started.Picture.RangePreservation, started.Rendition.Picture.RangePreservation)
	}
}

// A film sent as it is with no range shown is no claim of preservation: the
// fact is unknown, never full.
func TestAPictureWithNoRangeShownIsNotSaidToBeKept(t *testing.T) {
	version, found := renditionFilm(1920, 1080, "h264", "High", 40, "")
	started := answer(Request{TitleID: "title", Device: renditionDevice()}, candidate{version: version, copy: found}, nil, 0)
	if started.Picture.RangePreservation != "unknown" || started.Rendition.Picture.RangePreservation != "unknown" {
		t.Errorf("the answer says the picture keeps %q and the rendition %q, want unknown for both",
			started.Picture.RangePreservation, started.Rendition.Picture.RangePreservation)
	}
}
