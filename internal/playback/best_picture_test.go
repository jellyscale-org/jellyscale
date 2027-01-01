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

// fromReadyCopy is a re-encode candidate whose picture is a rendition already made.
func fromReadyCopy(each candidate) candidate {
	each.conversion.prepared = true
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

func withBitRate(picture *media.Picture, bps int64) *media.Picture {
	copied := *picture
	copied.BitRate = bps
	return &copied
}

func h264Picture(width, height int, transfer string) *media.Picture {
	return &media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: width, Height: height,
		FrameRate: 24, BitDepth: 8, Transfer: transfer}
}

func withAudio(each candidate, tracks []collection.Track, sent SoundSent, soundID string) candidate {
	each.version.Tracks = tracks
	if each.conversion != nil {
		each.conversion.sound = sent
		each.conversion.soundID = soundID
	}
	return each
}

func TestAutomaticFidelityRanking(t *testing.T) {
	device := renditionDevice(renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"))
	sdr480, sdr720, sdr1080, sdr4k := hevcPicture(852, 480, ""), hevcPicture(1280, 720, ""), hevcPicture(1920, 1080, ""), hevcPicture(3840, 2160, "")
	h264SDR1080 := h264Picture(1920, 1080, "")
	h264PQ4k := h264Picture(3840, 2160, "smpte2084")
	hdr720, hdr1080, hdr1440, hdr4k := hevcPicture(1280, 720, "smpte2084"), hevcPicture(1920, 1080, "smpte2084"), hevcPicture(2560, 1440, "smpte2084"), hevcPicture(3840, 2160, "smpte2084")

	cases := []struct {
		name       string
		candidates []candidate
		want       []int
		wantReason string
	}{
		{"HDR10 1080p re-encode beats untouched 720p SDR",
			[]candidate{playsAsItIs(sdr720, "sdr"), reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1920, 1080)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"HDR10 1080p re-encode beats untouched 1080p SDR",
			[]candidate{playsAsItIs(sdr1080, "sdr"), reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1920, 1080)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"HDR10 4K re-encode beats untouched 1080p SDR",
			[]candidate{playsAsItIs(sdr1080, "sdr"), reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"HDR10 720p re-encode loses to untouched 1080p SDR",
			[]candidate{reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1280, 720), playsAsItIs(sdr1080, "sdr")},
			[]int{1, 0}, "marginal-fidelity"},
		{"HDR10 1080p re-encode loses to untouched 4K SDR",
			[]candidate{reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1920, 1080), playsAsItIs(sdr4k, "sdr")},
			[]int{1, 0}, "marginal-fidelity"},
		{"upscaled HDR10 re-encode never beats untouched SDR",
			[]candidate{reencodedHDRCandidate(hdr720, "hevc", "hdr10", 1920, 1080), playsAsItIs(sdr720, "sdr")},
			[]int{1, 0}, "marginal-fidelity"},
		{"same-range 1080p SDR re-encode beats untouched 480p SDR (5x pixels)",
			[]candidate{playsAsItIs(sdr480, "sdr"), reencodedCandidate(sdr4k, 1920, 1080)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"same-range 4K SDR re-encode beats untouched 1080p SDR (4x pixels)",
			[]candidate{playsAsItIs(sdr1080, "sdr"), reencodedCandidate(sdr4k, 3840, 2160)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"same-range 1080p SDR re-encode loses to untouched 720p SDR (2.25x marginal)",
			[]candidate{reencodedCandidate(sdr1080, 1920, 1080), playsAsItIs(sdr720, "sdr")},
			[]int{1, 0}, "marginal-fidelity"},
		{"same-range 720p SDR re-encode loses to untouched 480p SDR (2.25x marginal)",
			[]candidate{reencodedCandidate(sdr720, 1280, 720), playsAsItIs(sdr480, "sdr")},
			[]int{1, 0}, "marginal-fidelity"},
		{"same-range 1080p SDR re-encode loses to untouched 1080p SDR",
			[]candidate{reencodedCandidate(sdr1080, 1920, 1080), playsAsItIs(sdr1080, "sdr")},
			[]int{1, 0}, "kept-picture"},
		{"same-range 4K HDR10 re-encode beats untouched 1080p HDR10 (4x pixels)",
			[]candidate{playsAsItIs(hdr1080, "hdr10"), reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"same-range 4K HDR10 re-encode loses to untouched 1440p HDR10 (2.25x marginal)",
			[]candidate{reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160), playsAsItIs(hdr1440, "hdr10")},
			[]int{1, 0}, "marginal-fidelity"},
		{"starved 4K SDR source defers to untouched 1080p SDR",
			[]candidate{reencodedCandidate(withBitRate(sdr4k, 5_000_000), 3840, 2160), playsAsItIs(withBitRate(sdr1080, 15_000_000), "sdr")},
			[]int{1, 0}, "uncertain-fidelity"},
		{"starved 4K HDR10 source defers to untouched 1080p SDR",
			[]candidate{reencodedHDRCandidate(withBitRate(hdr4k, 4_000_000), "hevc", "hdr10", 3840, 2160), playsAsItIs(withBitRate(h264SDR1080, 25_000_000), "sdr")},
			[]int{1, 0}, "uncertain-fidelity"},
		{"healthy 4K HEVC HDR10 WEB-DL beats higher-bitrate untouched 1080p H.264 SDR",
			[]candidate{playsAsItIs(withBitRate(h264SDR1080, 30_000_000), "sdr"), reencodedHDRCandidate(withBitRate(hdr4k, 18_000_000), "hevc", "hdr10", 3840, 2160)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"5 Mbps H.264 PQ source does not get 2x allowance over 10 Mbps HEVC SDR",
			[]candidate{reencodedHDRCandidate(withBitRate(h264PQ4k, 5_000_000), "hevc", "hdr10", 3840, 2160), playsAsItIs(withBitRate(sdr1080, 10_000_000), "sdr")},
			[]int{1, 0}, "uncertain-fidelity"},
		{"18 Mbps HEVC HDR10 does not get 2x allowance over 30 Mbps HEVC SDR",
			[]candidate{reencodedHDRCandidate(withBitRate(hdr4k, 18_000_000), "hevc", "hdr10", 3840, 2160), playsAsItIs(withBitRate(sdr1080, 30_000_000), "sdr")},
			[]int{1, 0}, "uncertain-fidelity"},
		{"unknown re-encode bitrate does not block qualifying HDR10 upgrade",
			[]candidate{playsAsItIs(withBitRate(h264SDR1080, 30_000_000), "sdr"), reencodedHDRCandidate(withBitRate(hdr4k, 0), "hevc", "hdr10", 3840, 2160)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"unknown untouched bitrate does not block qualifying HDR10 upgrade",
			[]candidate{playsAsItIs(withBitRate(h264SDR1080, 0), "sdr"), reencodedHDRCandidate(withBitRate(hdr4k, 10_000_000), "hevc", "hdr10", 3840, 2160)},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"SDR re-encode loses to untouched HDR10 picture",
			[]candidate{reencodedCandidate(sdr4k, 3840, 2160), playsAsItIs(hdr720, "hdr10")},
			[]int{1, 0}, "hdr-before-sdr"},
		{"5.1 E-AC-3 untouched beats 4K HDR10 re-encode downgraded to stereo AAC",
			[]candidate{
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160),
					[]collection.Track{{ID: "a2", Kind: "audio", Codec: "aac", Channels: 2, Default: true}},
					SoundSent{Sent: "converted", Codec: "aac", Channels: 2}, "a2"),
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "eac3", Channels: 6, Default: true}},
					SoundSent{}, ""),
			},
			[]int{1, 0}, "preserves-audio"},
		{"4K HDR10 re-encode keeping 5.1 E-AC-3 beats untouched 5.1 E-AC-3",
			[]candidate{
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "eac3", Channels: 6, Default: true}},
					SoundSent{}, ""),
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160),
					[]collection.Track{{ID: "a2", Kind: "audio", Codec: "eac3", Channels: 6, Default: true}},
					SoundSent{Sent: "as-it-is", Codec: "eac3", Channels: 6}, "a2"),
			},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"stereo AAC untouched does not block 4K HDR10 re-encode with stereo AAC",
			[]candidate{
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "aac", Channels: 2, Default: true}},
					SoundSent{}, ""),
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160),
					[]collection.Track{{ID: "a2", Kind: "audio", Codec: "aac", Channels: 2, Default: true}},
					SoundSent{Sent: "converted", Codec: "aac", Channels: 2}, "a2"),
			},
			[]int{1, 0}, "higher-fidelity-reencode"},
		{"TrueHD Atmos untouched beats 4K HDR10 re-encode with lossy 5.1 E-AC-3",
			[]candidate{
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160),
					[]collection.Track{{ID: "a2", Kind: "audio", Codec: "eac3", Channels: 6, Default: true}},
					SoundSent{Sent: "as-it-is", Codec: "eac3", Channels: 6}, "a2"),
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Channels: 8, Default: true}},
					SoundSent{}, ""),
			},
			[]int{1, 0}, "preserves-audio"},
		{"FLAC 2.0 untouched beats 4K HDR10 re-encode with lossy stereo AAC",
			[]candidate{
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160),
					[]collection.Track{{ID: "a2", Kind: "audio", Codec: "aac", Channels: 2, Default: true}},
					SoundSent{Sent: "converted", Codec: "aac", Channels: 2}, "a2"),
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "flac", Channels: 2, Default: true}},
					SoundSent{}, ""),
			},
			[]int{1, 0}, "preserves-audio"},
		{"E-AC-3 Atmos untouched beats 4K HDR10 re-encode with plain 5.1 E-AC-3",
			[]candidate{
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160),
					[]collection.Track{{ID: "a2", Kind: "audio", Codec: "eac3", Channels: 6, Default: true}},
					SoundSent{Sent: "as-it-is", Codec: "eac3", Channels: 6}, "a2"),
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Channels: 6, Default: true}},
					SoundSent{}, ""),
			},
			[]int{1, 0}, "preserves-audio"},
		{"DTS:X untouched beats 4K HDR10 re-encode with lossy 5.1 E-AC-3",
			[]candidate{
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160),
					[]collection.Track{{ID: "a2", Kind: "audio", Codec: "eac3", Channels: 6, Default: true}},
					SoundSent{Sent: "as-it-is", Codec: "eac3", Channels: 6}, "a2"),
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "dts", Profile: "DTS-HD MA + DTS:X", Channels: 8, Default: true}},
					SoundSent{}, ""),
			},
			[]int{1, 0}, "preserves-audio"},
		{"silent 4K HDR10 re-encode loses to untouched copy with audio",
			[]candidate{
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160), nil, SoundSent{Sent: "as-it-is"}, ""),
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "aac", Channels: 2, Default: true}},
					SoundSent{}, ""),
			},
			[]int{1, 0}, "preserves-audio"},
		{"a 1080p version's ready HDR copy beats a 4K version's ready SDR copy",
			[]candidate{fromReadyCopy(reencodedCandidate(hdr4k, 1920, 1080)),
				fromReadyCopy(reencodedHDRCandidate(hdr1080, "hevc", "hdr10", 1920, 1080))},
			[]int{1, 0}, "hdr-before-sdr"},
		{"marginal picture downgrade reports marginal-fidelity rather than preserves-audio",
			[]candidate{
				withAudio(reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1280, 720),
					[]collection.Track{{ID: "a2", Kind: "audio", Codec: "aac", Channels: 2, Default: true}},
					SoundSent{Sent: "converted", Codec: "aac", Channels: 2}, "a2"),
				withAudio(playsAsItIs(sdr1080, "sdr"),
					[]collection.Track{{ID: "a1", Kind: "audio", Codec: "eac3", Channels: 6, Default: true}},
					SoundSent{}, ""),
			},
			[]int{1, 0}, "marginal-fidelity"},
	}
	for _, each := range cases {
		t.Run(each.name, func(t *testing.T) {
			got := bestPictureFirst(device, each.candidates)
			if !slices.Equal(got, each.want) {
				t.Fatalf("order %v, want %v", got, each.want)
			}
			winner, loser := deliveredBy(device, each.candidates[got[0]]), deliveredBy(device, each.candidates[got[1]])
			if reason := winner.decidedBy(loser); reason != each.wantReason {
				t.Errorf("decidedBy = %q, want %q", reason, each.wantReason)
			}
		})
	}

	// Deterministic across all input permutations even with kept 4K SDR + kept 480p HDR + re-encoded 1080p HDR.
	kept4kSDR := playsAsItIs(sdr4k, "sdr")
	kept4kSDR.version.ID = "kept-4k-sdr"
	kept480HDR := playsAsItIs(hevcPicture(852, 480, "smpte2084"), "hdr10")
	kept480HDR.version.ID = "kept-480-hdr"
	reenc1080HDR := reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 1920, 1080)
	reenc1080HDR.version.ID = "reenc-1080-hdr"
	perms := [][]candidate{
		{kept4kSDR, kept480HDR, reenc1080HDR},
		{kept4kSDR, reenc1080HDR, kept480HDR},
		{kept480HDR, kept4kSDR, reenc1080HDR},
		{kept480HDR, reenc1080HDR, kept4kSDR},
		{reenc1080HDR, kept4kSDR, kept480HDR},
		{reenc1080HDR, kept480HDR, kept4kSDR},
	}
	for i, perm := range perms {
		order := bestPictureFirst(device, perm)
		var ids []string
		for _, idx := range order {
			ids = append(ids, perm[idx].version.ID)
		}
		want := []string{"reenc-1080-hdr", "kept-480-hdr", "kept-4k-sdr"}
		if !slices.Equal(ids, want) {
			t.Errorf("perm %d: order %v, want %v", i, ids, want)
		}
	}

	// A starved 4K HDR10 re-encode sorting ahead of a healthy 1080p HDR10
	// re-encode must not mask the healthy 1080p HDR10 from beating untouched 1080p SDR.
	kept1080SDR := playsAsItIs(withBitRate(h264SDR1080, 25_000_000), "sdr")
	kept1080SDR.version.ID = "kept-1080-sdr"
	starved4kHDR := reencodedHDRCandidate(withBitRate(hdr4k, 4_000_000), "hevc", "hdr10", 3840, 2160)
	starved4kHDR.version.ID = "starved-4k-hdr"
	healthy1080HDR := reencodedHDRCandidate(withBitRate(hdr1080, 18_000_000), "hevc", "hdr10", 1920, 1080)
	healthy1080HDR.version.ID = "healthy-1080-hdr"
	maskedCandidatePerms := [][]candidate{
		{kept1080SDR, starved4kHDR, healthy1080HDR},
		{kept1080SDR, healthy1080HDR, starved4kHDR},
		{starved4kHDR, kept1080SDR, healthy1080HDR},
		{starved4kHDR, healthy1080HDR, kept1080SDR},
		{healthy1080HDR, kept1080SDR, starved4kHDR},
		{healthy1080HDR, starved4kHDR, kept1080SDR},
	}
	for i, perm := range maskedCandidatePerms {
		order := bestPictureFirst(device, perm)
		var ids []string
		for _, idx := range order {
			ids = append(ids, perm[idx].version.ID)
		}
		want := []string{"healthy-1080-hdr", "kept-1080-sdr", "starved-4k-hdr"}
		if !slices.Equal(ids, want) {
			t.Errorf("masked candidate perm %d: order %v, want %v", i, ids, want)
		}
	}
	// Verify language hint preservation prevents an optional re-encode upgrade from dropping an honored track.
	keptAudioHint := playsAsItIs(sdr1080, "sdr")
	keptAudioHint.hintAudio = true
	reencNoAudioHint := reencodedHDRCandidate(hdr4k, "hevc", "hdr10", 3840, 2160)
	if got := bestPictureFirst(device, []candidate{reencNoAudioHint, keptAudioHint}); !slices.Equal(got, []int{1, 0}) {
		t.Errorf("audio hint preservation order %v, want [1 0]", got)
	}
	if reason := deliveredBy(device, keptAudioHint).decidedBy(deliveredBy(device, reencNoAudioHint)); reason != "preserves-language" {
		t.Errorf("audio hint preservation reason = %q, want preserves-language", reason)
	}
	keptSubHint := playsAsItIs(sdr1080, "sdr")
	keptSubHint.hintSubtitle = true
	if got := bestPictureFirst(device, []candidate{reencNoAudioHint, keptSubHint}); !slices.Equal(got, []int{1, 0}) {
		t.Errorf("subtitle hint preservation order %v, want [1 0]", got)
	}
	if reason := deliveredBy(device, keptSubHint).decidedBy(deliveredBy(device, reencNoAudioHint)); reason != "preserves-language" {
		t.Errorf("subtitle hint preservation reason = %q, want preserves-language", reason)
	}
	// Same-range 4x resolution upgrade is also skipped to preserve an honored language hint.
	kept480Hint := playsAsItIs(sdr480, "sdr")
	kept480Hint.hintAudio = true
	reenc1080SDRNoHint := reencodedCandidate(sdr4k, 1920, 1080)
	if got := bestPictureFirst(device, []candidate{reenc1080SDRNoHint, kept480Hint}); !slices.Equal(got, []int{1, 0}) {
		t.Errorf("same-range language preservation order %v, want [1 0]", got)
	}
	if reason := deliveredBy(device, kept480Hint).decidedBy(deliveredBy(device, reenc1080SDRNoHint)); reason != "preserves-language" {
		t.Errorf("same-range language preservation reason = %q, want preserves-language", reason)
	}
}

// Upscaling detection compares delivered pixel area against the source's
// displayed area (accounting for sample aspect ratio), not raw coded size.
func TestUpscalingUsesDisplayedDimensions(t *testing.T) {
	device := renditionDevice(renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"))
	anamorphic := hevcPicture(720, 480, "smpte2084")
	anamorphic.SampleAspectRatio = 32.0 / 27.0 // displayed area ~409,600 (853x480)
	sameDisplayed := deliveredBy(device, reencodedHDRCandidate(anamorphic, "hevc", "hdr10", 852, 480))
	if sameDisplayed.upscaled {
		t.Errorf("852x480 from anamorphic 720x480 (SAR 32/27) wrongly flagged upscaled")
	}
	bigger := deliveredBy(device, reencodedHDRCandidate(anamorphic, "hevc", "hdr10", 1280, 720))
	if !bigger.upscaled {
		t.Errorf("1280x720 from anamorphic 720x480 (SAR 32/27) was not flagged upscaled")
	}
}

// Language hints must never change degradesAudio ranking in either direction:
// unhinted audio quality decides preserves-audio, leaving preserves-language
// as the sole hint veto.
func TestAudioHintDoesNotChangeDegradesAudioRanking(t *testing.T) {
	device := renditionDevice(
		renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"),
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	device.Audio = []AudioCapability{{Codec: "truehd", MaxChannels: 8}, {Codec: "aac", MaxChannels: 2}}

	t.Run("hinted lossy alternate does not trigger a 4K HDR re-encode", func(t *testing.T) {
		engTrueHD := collection.Track{ID: "a.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
		fraAAC := collection.Track{ID: "a.1", Kind: "audio", Codec: "aac", Channels: 2, Language: "fra"}
		kept := playsAsItIs(h264Picture(854, 480, ""), "sdr")
		kept.version.ID = "kept-480"
		kept.version.Tracks = []collection.Track{engTrueHD, fraAAC}
		kept.copy.TrackList = "a"
		kept.copy.Reading.Tracks = []media.Track{
			{Index: 1, Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true},
			{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, Language: "fra"},
		}
		recordUnhintedDirectAudio(device, &kept)
		kept.picks.audio = fraAAC
		kept.hintAudio = true

		reenc := reencodedHDRCandidate(hevcPicture(3840, 2160, "smpte2084"), "hevc", "hdr10", 3840, 2160)
		reenc.version.ID = "reenc-4k-hdr"
		reenc.version.Tracks = []collection.Track{
			{ID: "b.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
			{ID: "b.1", Kind: "audio", Codec: "aac", Channels: 2, Language: "fra"},
		}
		reenc.copy.TrackList = "b"
		reenc.copy.Reading.Tracks = []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
			{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, Language: "fra"},
		}
		reenc.conversion.sound = SoundSent{Sent: "converted", Codec: "aac", Channels: 2}
		reenc.conversion.soundID = "b.1"
		reenc.hintAudio = true

		if got := bestPictureFirst(device, []candidate{reenc, kept}); !slices.Equal(got, []int{1, 0}) {
			t.Fatalf("order = %v, want [1 0] (keep 480p lossless default)", got)
		}
		if reason := deliveredBy(device, kept).decidedBy(deliveredBy(device, reenc)); reason != "preserves-audio" {
			t.Errorf("decidedBy = %q, want preserves-audio", reason)
		}
	})

	t.Run("hinted lossless alternate does not drop a 1080p re-encode to 480p", func(t *testing.T) {
		engAAC := collection.Track{ID: "a.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true}
		fraTrueHD := collection.Track{ID: "a.1", Kind: "audio", Codec: "truehd", Channels: 8, Language: "fra"}
		kept := playsAsItIs(h264Picture(854, 480, ""), "sdr")
		kept.version.ID = "kept-480"
		kept.version.Tracks = []collection.Track{engAAC, fraTrueHD}
		kept.copy.TrackList = "a"
		kept.copy.Reading.Tracks = []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
			{Index: 2, Kind: "audio", Codec: "truehd", Channels: 8, Language: "fra"},
		}
		recordUnhintedDirectAudio(device, &kept)
		kept.picks.audio = fraTrueHD
		kept.hintAudio = true

		reenc := reencodedCandidate(h264Picture(3840, 2160, ""), 1920, 1080)
		reenc.version.ID = "reenc-1080"
		reenc.version.Tracks = []collection.Track{
			{ID: "b.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
			{ID: "b.1", Kind: "audio", Codec: "aac", Channels: 2, Language: "fra"},
		}
		reenc.copy.TrackList = "b"
		reenc.copy.Reading.Tracks = []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
			{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, Language: "fra"},
		}
		reenc.conversion.sound = SoundSent{Sent: "converted", Codec: "aac", Channels: 2}
		reenc.conversion.soundID = "b.1"
		reenc.hintAudio = true

		if got := bestPictureFirst(device, []candidate{kept, reenc}); !slices.Equal(got, []int{1, 0}) {
			t.Fatalf("order = %v, want [1 0] (upgrade to 1080p re-encode)", got)
		}
		if reason := deliveredBy(device, reenc).decidedBy(deliveredBy(device, kept)); reason != "higher-fidelity-reencode" {
			t.Errorf("decidedBy = %q, want higher-fidelity-reencode", reason)
		}
	})
}

// Mutation guards for explain.go's versionRanked cross-version decision reason.
func TestExplainVersionRankedGuards(t *testing.T) {
	device := renditionDevice(
		renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"),
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	device.File.Containers = []string{"mp4"}
	sdr720 := hevcPicture(1280, 720, "")
	sdr1080 := hevcPicture(1920, 1080, "")
	hdr4k := hevcPicture(3840, 2160, "smpte2084")

	makeSent := func(id string, pic *media.Picture) candidate {
		c := playsAsItIs(pic, "sdr")
		c.version.ID = id
		c.copy.ID = "copy-" + id
		c.copy.Container = "mp4"
		return c
	}
	makeReenc := func(id string, pic *media.Picture, w, h int, shown string, refusal Refusal) candidate {
		var c candidate
		if shown == "sdr" {
			c = reencodedCandidate(pic, w, h)
		} else {
			c = reencodedHDRCandidate(pic, "hevc", shown, w, h)
		}
		c.version.ID = id
		c.copy.ID = "copy-" + id
		c.copy.Container = "mkv"
		c.refusal = refusal
		return c
	}

	sent1080 := makeSent("v-sent", sdr1080)
	sent720 := makeSent("v-sent-720", sdr720)
	started := Started{VersionID: sent1080.version.ID, Delivery: "file",
		Picture: PictureSent{Codec: "hevc", Width: 1920, Height: 1080, Shown: "sdr"}}

	t.Run("explicit asked version does not receive cross-version marginal-fidelity", func(t *testing.T) {
		marg := makeReenc("v-reenc", sdr1080, 1920, 1080, "sdr", "")
		seen := &notes{passed: map[[2]string]string{}, failures: map[string]reencodeFailures{}, capacityRefused: map[string][]delivered{}}
		req := Request{VersionID: sent720.version.ID, Device: device}
		d := seen.delivery(req, sent720, []candidate{sent720, marg}, Started{VersionID: sent720.version.ID, Delivery: "file",
			Picture: PictureSent{Codec: "hevc", Width: 1280, Height: 720, Shown: "sdr"}})
		if d.Ranked == "marginal-fidelity" {
			t.Errorf("asked version received cross-version ranked=%q", d.Ranked)
		}
	})

	t.Run("non-capacity refusal does not count as unsustainable-reencode", func(t *testing.T) {
		hdr := makeReenc("v-hdr", hdr4k, 3840, 2160, "hdr10", TrackUnavailable)
		seen := &notes{passed: map[[2]string]string{}, failures: map[string]reencodeFailures{}, capacityRefused: map[string][]delivered{}}
		if got := seen.versionRanked(Request{Device: device}, sent1080, []candidate{sent1080, hdr}); got == "unsustainable-reencode" {
			t.Errorf("TrackUnavailable refusal returned %q", got)
		}
	})

	t.Run("refused copy conversion does not count as unsustainable-reencode", func(t *testing.T) {
		copyCand := copiedCandidate(hdr4k)
		copyCand.version.ID = "v-copy"
		copyCand.copy.ID = "copy-v-copy"
		copyCand.refusal = MachinesBusy
		seen := &notes{passed: map[[2]string]string{}, failures: map[string]reencodeFailures{}, capacityRefused: map[string][]delivered{}}
		if got := seen.versionRanked(Request{Device: device}, sent1080, []candidate{sent1080, copyCand}); got == "unsustainable-reencode" {
			t.Errorf("refused copy conversion returned %q", got)
		}
	})

	t.Run("refused re-encode that does not beat untouched copy does not count as unsustainable-reencode", func(t *testing.T) {
		marg := makeReenc("v-marg", sdr1080, 1920, 1080, "sdr", MachinesBusy)
		seen := &notes{passed: map[[2]string]string{}, failures: map[string]reencodeFailures{}, capacityRefused: map[string][]delivered{}}
		if got := seen.versionRanked(Request{Device: device}, sent720, []candidate{sent720, marg}); got == "unsustainable-reencode" {
			t.Errorf("refused marginal re-encode returned %q", got)
		}
	})

	t.Run("kept-picture does not leak into delivery.ranked as a mixed reason", func(t *testing.T) {
		equal := makeReenc("v-equal", sdr1080, 1920, 1080, "sdr", "")
		seen := &notes{passed: map[[2]string]string{}, failures: map[string]reencodeFailures{}, capacityRefused: map[string][]delivered{}}
		d := seen.delivery(Request{Device: device}, sent1080, []candidate{sent1080, equal}, started)
		if d.Ranked == "kept-picture" {
			t.Errorf("kept-picture leaked into delivery.ranked: %+v", d)
		}
	})
}
