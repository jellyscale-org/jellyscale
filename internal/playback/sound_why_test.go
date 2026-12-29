package playback

import (
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func TestHLSConversionAudioWhyDistinguishesStreamFromDevice(t *testing.T) {
	trueHD := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	eac3 := collection.Track{ID: "tl.0", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}

	dv7Copy := func(t *testing.T, container string, sound collection.Track) (collection.Version, collection.Copy, *copySource) {
		t.Helper()
		version, found, source := soundFixture(sound)
		found.Container = container
		source.Container = container
		picture := media.Picture{
			Index: 0, Codec: "hevc", Profile: "Main 10", Level: 153,
			Width: 3840, Height: 2160, FrameRate: 24, BitDepth: 10, Transfer: spec.PQ,
			DolbyVision: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6},
		}
		found.Reading.Picture = &picture
		source.Streams[0] = picture.Stream()
		cut := &copySource{
			source:    source,
			keyframes: source.Keyframes,
			end:       source.VideoEnd,
			layout:    spec.Layout{Starts: []int64{0}, End: source.VideoEnd},
			picture:   picture,
			shown:     "hdr10",
		}
		return version, found, cut
	}

	tvWithTrueHD := func() Device {
		return Device{
			Delivery: []string{"file", "hls"},
			File:     FileCapability{Containers: []string{"mp4"}},
			Video: []VideoCapability{{
				Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60,
				Ranges: []string{"sdr", "hdr10", "hlg"},
			}},
			Audio: []AudioCapability{
				{Codec: "truehd", MaxChannels: 8},
				{Codec: "eac3", MaxChannels: 6},
				{Codec: "aac", MaxChannels: 2},
			},
		}
	}

	for _, tc := range []struct {
		name      string
		container string
		sound     collection.Track
		device    func(versionID, trackID string) Device
		wantWhy   []string
	}{
		{
			name:      "device declares truehd and DV P7 forces HLS copy",
			container: "mp4",
			sound:     trueHD,
			device: func(_, _ string) Device {
				return tvWithTrueHD()
			},
			wantWhy: []string{streamCannotCarrySound, "fewer-channels"},
		},
		{
			name:      "device declares truehd and mkv forces HLS repackaging",
			container: "mkv",
			sound:     trueHD,
			device: func(_, _ string) Device {
				return tvWithTrueHD()
			},
			wantWhy: []string{"container-not-played", streamCannotCarrySound, "fewer-channels"},
		},
		{
			name:      "device declares truehd in audio and omits it from hls audio without cannotPlay",
			container: "mp4",
			sound:     trueHD,
			device: func(_, _ string) Device {
				d := tvWithTrueHD()
				d.HLS = &HLSCapability{Audio: []AudioCapability{
					{Codec: "eac3", MaxChannels: 6},
					{Codec: "aac", MaxChannels: 2},
				}}
				return d
			},
			wantWhy: []string{streamCannotCarrySound, "fewer-channels"},
		},
		{
			name:      "device does not declare truehd",
			container: "mkv",
			sound:     trueHD,
			device: func(_, _ string) Device {
				d := tvWithTrueHD()
				d.Audio = []AudioCapability{
					{Codec: "eac3", MaxChannels: 6},
					{Codec: "aac", MaxChannels: 2},
				}
				return d
			},
			wantWhy: []string{"container-not-played", "sound-not-played", "fewer-channels"},
		},
		{
			name:      "device declares truehd and reports sound-did-not-start",
			container: "mp4",
			sound:     trueHD,
			device: func(versionID, trackID string) Device {
				d := tvWithTrueHD()
				d.CannotPlay = []CannotPlay{{VersionID: versionID, TrackID: &trackID, Reason: soundDidNotStart}}
				return d
			},
			wantWhy: []string{soundDidNotStart, "sound-not-played", "fewer-channels"},
		},
		{
			name:      "device declares truehd and reports cannotPlay without reason",
			container: "mp4",
			sound:     trueHD,
			device: func(versionID, trackID string) Device {
				d := tvWithTrueHD()
				d.CannotPlay = []CannotPlay{{VersionID: versionID, TrackID: &trackID}}
				return d
			},
			wantWhy: []string{"sound-not-played", "fewer-channels"},
		},
		{
			name:      "device omits HLS-copyable eac3 from hls audio",
			container: "mkv",
			sound:     eac3,
			device: func(_, _ string) Device {
				d := tvWithTrueHD()
				d.HLS = &HLSCapability{Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}}
				return d
			},
			wantWhy: []string{"container-not-played", "sound-not-played", "fewer-channels"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version, found, cut := dv7Copy(t, tc.container, tc.sound)
			device := tc.device(version.ID, tc.sound.ID)
			choice := device.soundToSend(version, found, trackPicks{}, cut.source.DefaultAudio(), 0)
			got, err := cut.conversion(device, version, found, choice, 0)
			if err != nil {
				t.Fatalf("conversion error: %v", err)
			}
			if !slices.Equal(got.why, tc.wantWhy) {
				t.Errorf("why = %v, want %v", got.why, tc.wantWhy)
			}
		})
	}
}

func TestSoundWhyDataCapAndPreparedWithDeclaredTrueHD(t *testing.T) {
	version := collection.Version{ID: "11111111-2222-3333-4444-555555555555"}
	trueHD := collection.Track{ID: "tl.0", Codec: "truehd", Channels: 8}
	sent := SoundSent{Sent: "converted", Codec: "aac", Channels: 2}
	device := Device{
		Delivery: []string{"hls"},
		Audio:    []AudioCapability{{Codec: "truehd", MaxChannels: 8}, {Codec: "aac", MaxChannels: 2}},
	}

	if got := soundWhy([]string{"data-cap"}, false, trueHD, "", sent, 1280, false, device, version); !slices.Equal(got, []string{"data-cap", "fewer-channels"}) {
		t.Errorf("capped why = %v, want [data-cap fewer-channels]", got)
	}
	if got := soundWhy(nil, false, trueHD, "", sent, 0, true, device, version); !slices.Equal(got, []string{"fewer-channels"}) {
		t.Errorf("prepared why = %v, want [fewer-channels]", got)
	}
	if got := soundWhy(nil, false, trueHD, "", sent, 0, false, device, version); !slices.Equal(got, []string{streamCannotCarrySound, "fewer-channels"}) {
		t.Errorf("live why = %v, want [%s fewer-channels]", got, streamCannotCarrySound)
	}
}
