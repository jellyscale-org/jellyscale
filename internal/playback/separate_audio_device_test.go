package playback

import (
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

// Opting into separateAudio without restricting hls.video/hls.audio preserves
// the top-level device capabilities and changes no playback decision until
// separate-stream serving is enabled.
func TestSeparateAudioOptInPreservesCurrentDeviceDecisions(t *testing.T) {
	base := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
		Video: []VideoCapability{{
			Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42,
			MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
		}},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	optedIn := base
	optedIn.HLS = &HLSCapability{SeparateAudio: true}

	version := collection.Version{
		ID: "v1",
		Tracks: []collection.Track{
			{ID: "t.0", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true},
		},
	}
	found := collection.Copy{Container: "mkv", Reading: media.Reading{Picture: &media.Picture{
		Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080, FrameRate: 24,
	}}}
	defaultTrack := version.Tracks[0]

	baseShown, baseFileOK := base.playsAsItIs(version, found, defaultTrack)
	optShown, optFileOK := optedIn.playsAsItIs(version, found, defaultTrack)
	if baseShown != optShown || baseFileOK != optFileOK {
		t.Errorf("playsAsItIs changed with separateAudio opt-in: base=(%q,%v) opt=(%q,%v)",
			baseShown, baseFileOK, optShown, optFileOK)
	}
	if len(optedIn.videoOverHLS()) != len(base.Video) || optedIn.videoOverHLS()[0].Codec != "h264" {
		t.Errorf("videoOverHLS() with separateAudio-only HLSCapability = %+v, want fallback to top-level h264", optedIn.videoOverHLS())
	}
	baseCodec, baseCh, baseBr := base.convertedSound(defaultTrack)
	optCodec, optCh, optBr := optedIn.convertedSound(defaultTrack)
	if optCodec != baseCodec || optCh != baseCh || optBr != baseBr {
		t.Errorf("convertedSound changed with separateAudio opt-in: base=(%q,%d,%d) opt=(%q,%d,%d)",
			baseCodec, baseCh, baseBr, optCodec, optCh, optBr)
	}
}
