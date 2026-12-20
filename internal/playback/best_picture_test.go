package playback

import (
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// hevcPicture is a Main 10 HEVC picture of the size, in the transfer ("" is SDR).
func hevcPicture(width, height int, transfer string) *media.Picture {
	return &media.Picture{Codec: "hevc", Profile: "Main 10", Level: 120, Width: width, Height: height,
		FrameRate: 24, BitDepth: 10, Transfer: transfer}
}

func dolbyVisionPicture(width, height, profile, compatibility int) *media.Picture {
	picture := hevcPicture(width, height, "smpte2084")
	picture.DolbyVision = &media.DolbyVision{Profile: profile, Level: 6, Compatibility: compatibility}
	return picture
}

func candidateOf(picture *media.Picture) candidate {
	return candidate{copy: collection.Copy{Reading: media.Reading{Picture: picture}}}
}

// playsAsItIs is a version the device plays as the file, shown in the range.
func playsAsItIs(picture *media.Picture, shown string) candidate {
	each := candidateOf(picture)
	each.shown = shown
	return each
}

// copiedCandidate is a version whose picture is copied into an HLS stream.
func copiedCandidate(picture *media.Picture) candidate {
	each := candidateOf(picture)
	each.conversion = &conversion{}
	return each
}

// reencodedCandidate is a version whose picture is re-encoded to width and height, SDR.
func reencodedCandidate(picture *media.Picture, width, height int) candidate {
	each := candidateOf(picture)
	each.conversion = &conversion{reencoded: true, picture: PictureSent{
		Codec: "h264", Width: width, Height: height, HDR: picture.HDR(), Shown: "sdr",
		FilmCodec: picture.Codec, FilmWidth: picture.Width, FilmHeight: picture.Height}}
	return each
}

// reencodedHDRCandidate is a version whose picture is re-encoded to width and height in 10-bit HDR.
func reencodedHDRCandidate(picture *media.Picture, codec, shown string, width, height int) candidate {
	each := candidateOf(picture)
	each.conversion = &conversion{reencoded: true, picture: PictureSent{
		Codec: codec, Width: width, Height: height, HDR: picture.HDR(), Shown: shown,
		FilmCodec: picture.Codec, FilmWidth: picture.Width, FilmHeight: picture.Height}}
	return each
}

// The version that delivers the best original picture plays first: the film's own
// picture before a re-encode, then HDR before SDR as the player is shown it, then
// the larger picture the player receives, then the file as it is before a
// conversion, and versions that tie in the order the title lists them. Each case
// lists the version that ranks first after another, so an order that ignored
// what the case is about would fail it.
func TestBestPictureFirst(t *testing.T) {
	device := renditionDevice(renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"))
	sdr1080, sdr720, sdr480 := hevcPicture(1920, 1080, ""), hevcPicture(1280, 720, ""), hevcPicture(854, 480, "")
	hdr720, hdr360 := hevcPicture(1280, 720, "smpte2084"), hevcPicture(640, 360, "smpte2084")
	stripped := copiedCandidate(dolbyVisionPicture(1280, 720, 7, 6))
	stripped.conversion.made = spec.Spec{StripDolbyVision: true}
	refused := playsAsItIs(sdr1080, "sdr")
	refused.refusal = MachinesTooSlow

	cases := []struct {
		name       string
		candidates []candidate // In the order the title lists its versions.
		want       []int       // Their places, best picture first.
	}{
		{"a picture kept before a re-encode, though smaller",
			[]candidate{reencodedCandidate(sdr1080, 1920, 1080), playsAsItIs(sdr720, "sdr")}, []int{1, 0}},
		{"a picture copied before a re-encode, though smaller",
			[]candidate{reencodedCandidate(sdr1080, 1920, 1080), copiedCandidate(sdr720)}, []int{1, 0}},
		{"HDR before SDR, though smaller",
			[]candidate{playsAsItIs(sdr1080, "sdr"), playsAsItIs(hdr720, "hdr10")}, []int{1, 0}},
		{"HDR copied before SDR as it is, though smaller",
			[]candidate{playsAsItIs(sdr1080, "sdr"), copiedCandidate(hdr720)}, []int{1, 0}},
		{"a re-encode of an HDR film shown as SDR loses to a larger SDR re-encode",
			[]candidate{reencodedCandidate(hdr720, 1280, 720), reencodedCandidate(sdr1080, 1920, 1080)}, []int{1, 0}},
		{"a smaller 10-bit HDR re-encode outranks a larger SDR re-encode",
			[]candidate{reencodedCandidate(sdr1080, 1920, 1080), reencodedHDRCandidate(hdr720, "av1", "hdr10", 1280, 720)}, []int{1, 0}},
		{"a kept SDR picture still outranks a larger 10-bit HDR re-encode",
			[]candidate{reencodedHDRCandidate(hdr720, "hevc", "hdr10", 1920, 1080), playsAsItIs(sdr720, "sdr")}, []int{1, 0}},
		{"Dolby Vision whose base is SDR is shown as SDR",
			[]candidate{copiedCandidate(dolbyVisionPicture(1280, 720, 8, 2)), playsAsItIs(sdr1080, "sdr")}, []int{1, 0}},
		{"Dolby Vision stripped to its HDR10 base is HDR",
			[]candidate{playsAsItIs(sdr1080, "sdr"), stripped}, []int{1, 0}},
		{"the larger picture as the file",
			[]candidate{playsAsItIs(sdr480, "sdr"), playsAsItIs(sdr720, "sdr")}, []int{1, 0}},
		{"the larger picture copied",
			[]candidate{copiedCandidate(sdr480), copiedCandidate(sdr720)}, []int{1, 0}},
		{"a re-encode weighs as the picture it delivers, not as its film",
			[]candidate{reencodedCandidate(hevcPicture(3840, 2160, ""), 640, 360), reencodedCandidate(sdr720, 1280, 720)}, []int{1, 0}},
		{"re-encodes that deliver the same size keep the title's order, whatever their films",
			[]candidate{reencodedCandidate(sdr720, 640, 360), reencodedCandidate(hevcPicture(3840, 2160, ""), 640, 360)}, []int{0, 1}},
		{"the file as it is before a conversion of the same size",
			[]candidate{copiedCandidate(sdr720), playsAsItIs(sdr720, "sdr")}, []int{1, 0}},
		{"versions that tie keep the title's order",
			[]candidate{playsAsItIs(sdr720, "sdr"), playsAsItIs(sdr720, "sdr")}, []int{0, 1}},
		{"a version that cannot play is left out",
			[]candidate{refused, playsAsItIs(sdr480, "sdr")}, []int{1}},
		{"every rank in turn",
			[]candidate{reencodedCandidate(sdr1080, 1920, 1080), copiedCandidate(sdr720), playsAsItIs(sdr720, "sdr"),
				playsAsItIs(hdr360, "hdr10"), copiedCandidate(sdr1080)}, []int{3, 4, 2, 1, 0}},
	}
	for _, each := range cases {
		t.Run(each.name, func(t *testing.T) {
			if got := bestPictureFirst(device, each.candidates); !slices.Equal(got, each.want) {
				t.Errorf("order %v, want %v", got, each.want)
			}
		})
	}
}
