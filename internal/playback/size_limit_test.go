package playback

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// hdrBoxDevice takes 4K 10-bit HEVC and 1080p H.264, asked to deliver no more
// than width×height.
func hdrBoxDevice(width, height int) Device {
	device := renditionDevice(renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"),
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	device.within = spec.Box{Width: width, Height: height}
	return device
}

// The operator is told the limit passed a picture over, not that the player
// can't show it.
func TestAPictureOverTheSizeLimitIsPassedOverForTheLimit(t *testing.T) {
	device := hdrBoxDevice(1920, 1080)
	device.Delivery, device.File.Containers = []string{"file", "hls"}, []string{"mkv"}
	found := collection.Copy{Container: "mkv", Reading: media.Reading{Picture: hevcPicture(3840, 2160, "")}}
	if _, _, why := device.fileFactWith(collection.Version{ID: "v"}, found, collection.Track{}, false); why != "picture-limit" {
		t.Errorf("the file is passed over for %q, want picture-limit", why)
	}
	if _, why := device.copyGate(collection.Version{ID: "v"}, found); why != "picture-limit" {
		t.Errorf("the copy is passed over for %q, want picture-limit", why)
	}
}

// Neither the file, a copy nor a re-encode may carry a picture over the box,
// which is not turned for an upright film.
func TestNoPictureIsOfferedOverTheSizeLimit(t *testing.T) {
	device := hdrBoxDevice(1920, 1080)
	over, within := *hevcPicture(3840, 2160, ""), *hevcPicture(1920, 800, "")
	if _, _, ok := device.directPlayVideo("v", "mkv", over); ok {
		t.Error("a file over the limit plays as it is")
	}
	if _, _, ok := device.directPlayVideo("v", "mkv", within); !ok {
		t.Error("a file inside the limit does not play as it is")
	}
	if shown := shownOverHLS(device, over); shown != "" {
		t.Errorf("a picture over the limit is copied, shown as %q", shown)
	}
	if shown := shownOverHLS(device, within); shown != "sdr" {
		t.Errorf("a picture inside the limit is copied shown as %q, want sdr", shown)
	}
	for _, each := range []struct {
		name          string
		box           spec.Box
		width, height int // the film
		want          string
	}{
		{"a wide film", spec.Box{Width: 1920, Height: 1080}, 3840, 1600, "1920x800"},
		{"an upright film", spec.Box{Width: 1920, Height: 1080}, 1080, 1920, "606x1080"},
		{"a box between two engine sizes", spec.Box{Width: 1279, Height: 719}, 1920, 1080, "960x540"},
		{"a box too small for any picture", spec.Box{Width: 1, Height: 1}, 1920, 1080, "none"},
	} {
		t.Run(each.name, func(t *testing.T) {
			width, height, _, ok := hdrBoxDevice(each.box.Width, each.box.Height).reencodeFrameFor(*hevcPicture(each.width, each.height, ""), 0, 0, "h264", "sdr")
			got := "none"
			if ok {
				got = fmt.Sprintf("%dx%d", width, height)
			}
			if got != each.want {
				t.Errorf("re-encodes at %s, want %s", got, each.want)
			}
		})
	}
}

// Under a size limit Play has every size to move down through, the largest
// first and HDR ahead of SDR at each.
func TestASizeLimitOffersEverySizeLargestFirst(t *testing.T) {
	for _, each := range []struct {
		name string
		box  spec.Box
		want []string
	}{
		{"an engine size", spec.Box{Width: 1920, Height: 1080}, []string{
			"hevc 1920x1080", "h264 1920x1080", "hevc 1280x720", "h264 1280x720", "hevc 960x540", "h264 960x540",
			"hevc 640x360", "h264 640x360", "hevc 426x238", "h264 426x238"}},
		{"a box between two sizes", spec.Box{Width: 1500, Height: 700}, []string{
			"hevc 960x540", "h264 960x540", "hevc 640x360", "h264 640x360",
			"hevc 426x238", "h264 426x238"}},
	} {
		t.Run(each.name, func(t *testing.T) {
			var got []string
			for _, option := range automaticReencodeOptions(hdrBoxDevice(each.box.Width, each.box.Height), *hevcPicture(3840, 2160, "smpte2084"), 0, reencodeFailures{}) {
				got = append(got, fmt.Sprintf("%s %dx%d", option.target.codec, option.width, option.height))
			}
			if !slices.Equal(got, each.want) {
				t.Errorf("options %v, want %v", got, each.want)
			}
		})
	}
}

func madeReady(each candidate) candidate {
	each.conversion.prepared = true
	return each
}

func withSound(each candidate) candidate {
	each.hintAudio = true
	return each
}

// Under a size limit the film's own picture goes before any conversion, then a
// ready copy before live work, then the largest size, HDR first at one size.
func TestBestPictureFirstUnderASizeLimit(t *testing.T) {
	sdr4k, hdr4k := hevcPicture(3840, 2160, ""), hevcPicture(3840, 2160, "smpte2084")
	sdr1080, sdr480 := hevcPicture(1920, 1080, ""), hevcPicture(854, 480, "")
	scope := hevcPicture(1280, 544, "")
	hd, small := spec.Box{Width: 1920, Height: 1080}, spec.Box{Width: 960, Height: 540}
	cases := []struct {
		name       string
		box        spec.Box
		candidates []candidate // In the order the title lists its versions.
		want       []int       // Their places, best first.
	}{
		{"the film's own picture before a better conversion", hd,
			[]candidate{reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1920, 1080), playsAsItIs(sdr1080, "sdr")}, []int{1, 0}},
		{"a ready copy before a larger live conversion", hd,
			[]candidate{reencodedCandidate(sdr4k, 1920, 1080), madeReady(reencodedCandidate(sdr4k, 1280, 720))}, []int{1, 0}},
		{"a ready HDR copy before a larger ready SDR one", hd,
			[]candidate{madeReady(reencodedCandidate(sdr4k, 1920, 1080)), madeReady(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1280, 720))}, []int{1, 0}},
		{"the larger size, though SDR", hd,
			[]candidate{reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1280, 720), reencodedCandidate(sdr4k, 1920, 1080)}, []int{1, 0}},
		{"HDR first at one size", hd,
			[]candidate{reencodedCandidate(sdr4k, 1920, 1080), reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1920, 1080)}, []int{1, 0}},
		{"a larger version in place of one below HD", hd,
			[]candidate{playsAsItIs(sdr480, "sdr"), reencodedCandidate(sdr4k, 1920, 1080)}, []int{1, 0}},
		{"but no smaller conversion than the small version", hd,
			[]candidate{playsAsItIs(sdr480, "sdr"), reencodedCandidate(sdr4k, 640, 360)}, []int{0, 1}},
		{"nor under a limit below HD", small,
			[]candidate{playsAsItIs(sdr480, "sdr"), reencodedCandidate(sdr4k, 960, 540)}, []int{0, 1}},
		{"nor where the version is as wide as HD", hd,
			[]candidate{playsAsItIs(scope, "sdr"), reencodedCandidate(sdr4k, 1920, 1080)}, []int{0, 1}},
		{"nor at the cost of the saved sound language", hd,
			[]candidate{withSound(playsAsItIs(sdr480, "sdr")), reencodedCandidate(sdr4k, 1920, 1080)}, []int{0, 1}},
	}
	for _, each := range cases {
		t.Run(each.name, func(t *testing.T) {
			if got := bestPictureFirst(hdrBoxDevice(each.box.Width, each.box.Height), each.candidates); !slices.Equal(got, each.want) {
				t.Errorf("order %v, want %v", got, each.want)
			}
		})
	}
}

// A refusal restated for the size limit still names the version in the
// operator's line, with what kept that version from playing.
func TestARefusalForTheSizeLimitNamesItsVersion(t *testing.T) {
	const title = "10000000-0000-4000-8000-000000000001"
	const first, asked = "10000000-0000-4000-8000-000000000002", "10000000-0000-4000-8000-000000000003"
	all := []candidate{
		{version: collection.Version{ID: first}, refusal: DeviceCannotPlay},
		{version: collection.Version{ID: asked}, refusal: CannotConvertNow, cause: noWorker},
	}
	for name, each := range map[string]struct{ asked, version, cause string }{
		"the version asked for": {asked, asked, noWorker.why},
		"no version asked for":  {"", first, string(PictureLimitNotMet)},
	} {
		lines := logged(t, func() {
			(&Service{}).logRefused(context.Background(), Request{TitleID: title, VersionID: each.asked}, all,
				LimitRefusal{Refusal: PictureLimitNotMet, PlaysWithout: []string{"maxPicture"}})
		})
		if len(lines) != 1 || lines[0]["reason"] != "picture-limit-not-met" || lines[0]["version"] != each.version || lines[0]["cause"] != each.cause {
			t.Errorf("%s: lines %v, want version %s, cause %q", name, lines, each.version, each.cause)
		}
	}
}

// The server's limit and the viewer's make one box, the smaller side by side.
func TestTheSmallerSideOfEachSizeLimitBinds(t *testing.T) {
	none := spec.Box{}
	for name, each := range map[string]struct {
		viewer, server, within spec.Box
		names                  []string
	}{
		"only the viewer's":      {viewer: spec.Box{Width: 1280, Height: 720}, within: spec.Box{Width: 1280, Height: 720}, names: []string{"picture-limit"}},
		"only the server's":      {server: spec.Box{Width: 1920, Height: 1080}, within: spec.Box{Width: 1920, Height: 1080}, names: []string{"server-picture-limit"}},
		"a smaller viewer limit": {viewer: spec.Box{Width: 1280, Height: 720}, server: spec.Box{Width: 1920, Height: 1080}, within: spec.Box{Width: 1280, Height: 720}, names: []string{"picture-limit"}},
		"a larger viewer limit":  {viewer: spec.Box{Width: 3840, Height: 2160}, server: spec.Box{Width: 1920, Height: 1080}, within: spec.Box{Width: 1920, Height: 1080}, names: []string{"server-picture-limit"}},
		"the same limit":         {viewer: spec.Box{Width: 1920, Height: 1080}, server: spec.Box{Width: 1920, Height: 1080}, within: spec.Box{Width: 1920, Height: 1080}, names: []string{"server-picture-limit"}},
		"each sets one side":     {viewer: spec.Box{Width: 1920, Height: 720}, server: spec.Box{Width: 1280, Height: 1080}, within: spec.Box{Width: 1280, Height: 720}, names: []string{"picture-limit", "server-picture-limit"}},
		"neither":                {viewer: none, server: none, within: none},
	} {
		t.Run(name, func(t *testing.T) {
			request := Request{MaxPicture: each.viewer}.limited(each.server)
			if request.Device.within != each.within {
				t.Errorf("within %v, want %v", request.Device.within, each.within)
			}
			if each.names == nil {
				return
			}
			got := namedLimits(each.viewer, each.server, []string{"data-cap", "picture-limit", "standard-range"})
			want := append(append([]string{"data-cap"}, each.names...), "standard-range")
			if !slices.Equal(got, want) {
				t.Errorf("why %v, want %v", got, want)
			}
		})
	}
}

// A listed way to play is one Play can send, so none is over the limit; a box
// between two engine sizes still lists the size Play fits into it.
func TestNoRenditionIsListedOverTheSizeLimit(t *testing.T) {
	for _, box := range []spec.Box{{Width: 1920, Height: 1080}, {Width: 100, Height: 100}} {
		device := hdrBoxDevice(box.Width, box.Height)
		device.Delivery, device.File.Containers = []string{"file", "hls"}, []string{"mkv"}
		version := collection.Version{ID: "v"}
		found := collection.Copy{Container: "mkv", VideoEndTicks: 60 * 1000 * ticksPerMs,
			Reading: media.Reading{Picture: hevcPicture(3840, 2160, "")}}
		listed := renditionsForWithFailures(device, version, found, reencodeFailures{})
		if len(listed) == 0 {
			t.Errorf("within %v nothing is listed", box)
		}
		for _, each := range listed {
			if each.Picture.Width > box.Width || each.Picture.Height > box.Height {
				t.Errorf("within %v lists %dx%d", box, each.Picture.Width, each.Picture.Height)
			}
		}
	}
}

// A conversion is the limit's doing only where the film's own picture would
// otherwise have been sent.
func TestTheLimitAloneKeepsAPictureOut(t *testing.T) {
	over := spec.Box{Width: 1920, Height: 1080}
	for name, each := range map[string]struct {
		codec      string
		box        spec.Box
		maxBitrate int64
		want       bool
	}{
		"only the limit stands in its way": {codec: "h264", box: over, want: true},
		"under a data cap it holds":        {codec: "h264", box: over, maxBitrate: 60_000_000, want: true},
		"over the data cap too":            {codec: "h264", box: over, maxBitrate: 8_000_000},
		"a codec the device can't play":    {codec: "hevc", box: over},
		"inside the limit":                 {codec: "h264", box: spec.Box{Width: 3840, Height: 2160}},
	} {
		t.Run(name, func(t *testing.T) {
			device := renditionDevice(renditionVideo("h264", []string{"high"}, 52, 3840, 3840, "sdr"))
			device.File.Containers = []string{"mp4"}
			device.within = each.box
			found := collection.Copy{Container: "mp4", Peak: media.Peak{Bps: 40_000_000, VideoBps: 39_000_000},
				Reading: media.Reading{Picture: &media.Picture{Codec: each.codec, Profile: "High", Level: 51,
					Width: 3840, Height: 2160, FrameRate: 24}}}
			if got := device.keepsOwnOut(collection.Version{ID: "one"}, found, true, each.maxBitrate); got != each.want {
				t.Errorf("keepsOwnOut = %v, want %v", got, each.want)
			}
		})
	}
}
