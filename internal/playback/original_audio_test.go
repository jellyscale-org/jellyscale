package playback

import (
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

func originalFixture() (Request, collection.Version, collection.Copy) {
	isOrig, isDub := true, false
	version := collection.Version{
		ID:    "version-orig",
		State: "read",
		Tracks: []collection.Track{
			{ID: "list.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true, Original: &isDub, OriginalSource: "file"},
			{ID: "list.1", Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", Original: &isOrig, OriginalSource: "file"},
			{ID: "list.2", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		},
	}
	found := collection.Copy{
		ID:            "copy-orig",
		VersionID:     version.ID,
		TrackList:     "list",
		Container:     "mkv",
		Keyframes:     []int64{0, 40_000_000},
		VideoEndTicks: 80_000_000,
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "h264", Width: 1280, Height: 720, FrameRate: 24},
			Tracks: []media.Track{
				{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Language: "eng", Default: true, Original: &isDub},
				{Index: 2, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Language: "jpn", Original: &isOrig},
				{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
			},
		},
	}
	device := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mkv": {"subrip"}}},
		Video:    []VideoCapability{{Codec: "h264", MaxLevel: 52, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	request := Request{TitleID: "title", Versions: []collection.Version{version}, Device: device}
	return request, version, found
}

func TestOriginalDefaultDirectPlay(t *testing.T) {
	t.Run("picks non-English original over English default", func(t *testing.T) {
		request, version, found := originalFixture()
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.refusal != "" || each.conversion != nil {
			t.Fatalf("unexpected refusal %q or conversion %v", each.refusal, each.conversion)
		}
		if each.picks.audio.ID != "list.1" {
			t.Fatalf("picked %q, want original list.1", each.picks.audio.ID)
		}
		if each.hintAudio {
			t.Errorf("original default must not set hintAudio=true")
		}
		started := answer(request, each, nil, 0)
		if started.SelectedAudioTrackID != "list.1" {
			t.Errorf("SelectedAudioTrackID = %q, want list.1", started.SelectedAudioTrackID)
		}
	})

	t.Run("unplayable original with no same-language track forces HLS instead of falling back to dub", func(t *testing.T) {
		request, version, found := originalFixture()
		version.Tracks[1].Codec = "dts"
		found.Reading.Tracks[1].Codec = "dts"
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != DeviceCannotPlay {
			t.Fatalf("refusal = %q, want %q so Play copies video over HLS with original audio", each.refusal, DeviceCannotPlay)
		}
	})

	t.Run("unplayable original selects same-language playable in-file track when available", func(t *testing.T) {
		isDub := false
		request, version, found := originalFixture()
		version.Tracks[1].Codec = "dts"
		found.Reading.Tracks[1].Codec = "dts"
		version.Tracks = append(version.Tracks, collection.Track{
			ID: "list.3", Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", Original: &isDub, OriginalSource: "file",
		})
		found.Reading.Tracks = append(found.Reading.Tracks, media.Track{
			Index: 4, Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", Original: &isDub,
		})
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" {
			t.Fatalf("unexpected refusal %q when same-language playable track exists", each.refusal)
		}
		if each.picks.audio.ID != "list.3" {
			t.Fatalf("picked %q, want same-language playable list.3", each.picks.audio.ID)
		}
	})

	t.Run("default-only player leaves Direct Play for HLS when original is non-default", func(t *testing.T) {
		request, version, found := originalFixture()
		request.Device.File.ChoosesAudio = false
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != DeviceCannotPlay {
			t.Fatalf("default-only player refusal = %q, want %q so Play copies video over HLS with original audio", each.refusal, DeviceCannotPlay)
		}
	})

	t.Run("explicit audioTrackId wins over original", func(t *testing.T) {
		request, version, found := originalFixture()
		explicit := "list.0"
		request.AudioTrackID = &explicit
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "list.0" {
			t.Fatalf("explicit pick got refusal %q pick %q, want list.0", each.refusal, each.picks.audio.ID)
		}
	})

	t.Run("matching preferredAudioLanguage hint wins over original without forcing HLS", func(t *testing.T) {
		request, version, found := originalFixture()
		request.PreferredAudioLanguage = "eng"
		request.Device.File.ChoosesAudio = false
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != "" {
			t.Fatalf("default-only player with matching eng hint got refusal %q", each.refusal)
		}
		request.Device.File.ChoosesAudio = true
		each = assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.picks.audio.ID != "list.0" || !each.hintAudio {
			t.Fatalf("matched hint got %q (hintAudio=%v), want list.0 (hintAudio=true)", each.picks.audio.ID, each.hintAudio)
		}
	})

	t.Run("matching preferredAudioLanguage under data cap keeps file default", func(t *testing.T) {
		request, version, found := originalFixture()
		request.PreferredAudioLanguage = "eng"
		request.MaxBitrate = 4_000_000
		each := assess(request, version, []collection.Copy{found})
		if !each.picks.skipOriginal {
			t.Fatalf("skipOriginal = false under data cap with matching eng hint, want true")
		}
		originalDefault(request, &each)
		if each.picks.audio.ID != "" {
			t.Fatalf("capped matching hint switched track to %q", each.picks.audio.ID)
		}
		choice := request.Device.soundToSend(version, found, each.picks, 1, 640)
		if choice.track.ID != "list.0" || choice.index != 1 {
			t.Fatalf("capped soundToSend with matching eng hint = {track:%q index:%d}, want default {list.0, 1}", choice.track.ID, choice.index)
		}
	})

	t.Run("unmet preferredAudioLanguage hint keeps original default without setting hintAudio", func(t *testing.T) {
		request, version, found := originalFixture()
		request.PreferredAudioLanguage = "deu"
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.picks.audio.ID != "list.1" || each.hintAudio {
			t.Fatalf("unmet hint got %q (hintAudio=%v), want list.1 (hintAudio=false)", each.picks.audio.ID, each.hintAudio)
		}
	})

	t.Run("sound-did-not-start on original or default forces HLS without swapping language", func(t *testing.T) {
		// choosesAudio=true reporting silent original track.
		request, version, found := originalFixture()
		origID := "list.1"
		request.Device.CannotPlay = []CannotPlay{{VersionID: version.ID, TrackID: &origID, Reason: soundDidNotStart}}
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != DeviceCannotPlay {
			t.Fatalf("silent original refusal = %q, want %q", each.refusal, DeviceCannotPlay)
		}
		choice := request.Device.soundToSend(version, found, each.picks, 1, 0)
		if choice.track.ID != "list.1" || !choice.silent || choice.copied {
			t.Fatalf("silent original soundToSend = {track:%q silent:%v copied:%v}, want {list.1, true, false}",
				choice.track.ID, choice.silent, choice.copied)
		}

		// Default-only player reporting silent default track keeps default language.
		request, version, found = originalFixture()
		request.Device.File.ChoosesAudio = false
		defID := "list.0"
		request.Device.CannotPlay = []CannotPlay{{VersionID: version.ID, TrackID: &defID, Reason: soundDidNotStart}}
		each = assess(request, version, []collection.Copy{found})
		if each.refusal != DeviceCannotPlay || !each.picks.skipOriginal {
			t.Fatalf("silent default assess = {refusal:%q skipOriginal:%v}, want {%q, true}", each.refusal, each.picks.skipOriginal, DeviceCannotPlay)
		}
		choice = request.Device.soundToSend(version, found, each.picks, 1, 0)
		if choice.track.ID != "list.0" || !choice.silent || choice.copied {
			t.Fatalf("silent default soundToSend = {track:%q silent:%v copied:%v}, want {list.0, true, false}",
				choice.track.ID, choice.silent, choice.copied)
		}

		// choosesAudio=true player reporting silent default still picks playable original in-file.
		request, version, found = originalFixture()
		request.Device.CannotPlay = []CannotPlay{{VersionID: version.ID, TrackID: &defID, Reason: soundDidNotStart}}
		each = assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.picks.skipOriginal || each.picks.audio.ID != "list.1" {
			t.Fatalf("choosesAudio=true silent default = {refusal:%q skipOriginal:%v pick:%q}, want {\"\", false, list.1}",
				each.refusal, each.picks.skipOriginal, each.picks.audio.ID)
		}
	})

	t.Run("file-only player and uncopyable video keep Direct Play on file default", func(t *testing.T) {
		// File-only player with choosesAudio=false stays on file default.
		request, version, found := originalFixture()
		request.Device.Delivery = []string{"file"}
		request.Device.File.ChoosesAudio = false
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "" {
			t.Fatalf("file-only default-only got refusal %q pick %q, want Direct Play default", each.refusal, each.picks.audio.ID)
		}

		// Uncopyable video (no keyframe index) stays on file default without forcing re-encode.
		request, version, found = originalFixture()
		request.Device.File.ChoosesAudio = false
		found.Keyframes = nil
		found.VideoEndTicks = 0
		each = assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "" {
			t.Fatalf("uncopyable video got refusal %q pick %q, want Direct Play default", each.refusal, each.picks.audio.ID)
		}

		// Silent original on file-only or uncopyable video falls back to file default instead of refusing.
		origID := "list.1"
		request, version, found = originalFixture()
		request.Device.Delivery = []string{"file"}
		request.Device.CannotPlay = []CannotPlay{{VersionID: version.ID, TrackID: &origID, Reason: soundDidNotStart}}
		each = assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "" {
			t.Fatalf("silent original on file-only got refusal %q pick %q, want Direct Play default", each.refusal, each.picks.audio.ID)
		}

		request, version, found = originalFixture()
		found.Keyframes = nil
		found.VideoEndTicks = 0
		request.Device.CannotPlay = []CannotPlay{{VersionID: version.ID, TrackID: &origID, Reason: soundDidNotStart}}
		each = assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "" {
			t.Fatalf("silent original on uncopyable video got refusal %q pick %q, want Direct Play default", each.refusal, each.picks.audio.ID)
		}

		// AV1 under a data cap stays on Direct Play file default instead of re-encoding for audio.
		request, version, found = originalFixture()
		request.Device.File.ChoosesAudio = false
		request.Device.Video = []VideoCapability{{Codec: "av1", Profiles: []string{"main"}, MaxLevel: 31, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}}
		found.Reading.Picture = &media.Picture{Codec: "av1", Profile: "Main", Level: 8, Width: 1280, Height: 720, FrameRate: 24}
		request.MaxBitrate = 20_000_000
		each = assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "" {
			t.Fatalf("AV1 under data cap got refusal %q pick %q, want Direct Play default", each.refusal, each.picks.audio.ID)
		}
	})

	t.Run("default-only player with matching audio and subtitle hints keeps subtitle", func(t *testing.T) {
		request, version, found := originalFixture()
		request.Device.File.ChoosesAudio = false
		request.PreferredAudioLanguage = "eng"
		request.PreferredSubtitleLanguage = "eng"
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.refusal != "" || each.picks.subtitle.ID != "list.2" {
			t.Fatalf("got refusal %q subtitle %q, want list.2 kept", each.refusal, each.picks.subtitle.ID)
		}
	})

	t.Run("unknown original leaves behavior unchanged", func(t *testing.T) {
		isDub := false
		for _, mark := range []*bool{nil, &isDub} {
			request, version, found := originalFixture()
			version.Tracks[1].Original, version.Tracks[1].OriginalSource = mark, ""
			found.Reading.Tracks[1].Original = mark
			if mark == nil {
				version.Tracks[0].Original, version.Tracks[0].OriginalSource = nil, ""
				found.Reading.Tracks[0].Original = nil
			}
			each := assess(request, version, []collection.Copy{found})
			originalDefault(request, &each)
			if each.refusal != "" || each.picks.audio.ID != "" {
				t.Fatalf("unknown original got refusal %q pick %q", each.refusal, each.picks.audio.ID)
			}
			started := answer(request, each, nil, 0)
			if started.SelectedAudioTrackID != "" {
				t.Errorf("SelectedAudioTrackID = %q, want empty", started.SelectedAudioTrackID)
			}
		}
	})

	t.Run("leaves SelectedAudioTrackID empty when original is already the default", func(t *testing.T) {
		request, version, found := originalFixture()
		version.Tracks[0].Default, version.Tracks[1].Default = false, true
		found.Reading.Tracks[0].Default, found.Reading.Tracks[1].Default = false, true
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "" {
			t.Fatalf("already-default original got refusal %q pick %q", each.refusal, each.picks.audio.ID)
		}
	})

	t.Run("multiple originals pick playable or default-marked track", func(t *testing.T) {
		isOrig := true
		request, version, found := originalFixture()
		version.Tracks = append(version.Tracks, collection.Track{
			ID: "list.3", Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", Original: &isOrig, OriginalSource: "file",
		})
		found.Reading.Tracks = append(found.Reading.Tracks, media.Track{
			Index: 4, Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", Original: &isOrig,
		})
		version.Tracks[1].Codec = "dts"
		found.Reading.Tracks[1].Codec = "dts"
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "list.3" {
			t.Fatalf("got refusal %q pick %q, want playable second original list.3", each.refusal, each.picks.audio.ID)
		}

		version.Tracks[1].Codec = "aac"
		found.Reading.Tracks[1].Codec = "aac"
		version.Tracks[3].Default = true
		found.Reading.Tracks[3].Default = true
		each = assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.picks.audio.ID != "list.3" {
			t.Fatalf("got %q, want default-marked original list.3", each.picks.audio.ID)
		}
	})

	t.Run("skips commentary, audio-description, and beside originals", func(t *testing.T) {
		isOrig := true
		cases := []struct {
			name   string
			mutate func(*collection.Track)
		}{
			{"commentary flag", func(tr *collection.Track) { tr.Commentary = true }},
			{"audio-description flag", func(tr *collection.Track) { tr.AudioDescription = true }},
			{"commentary title", func(tr *collection.Track) { tr.Title = "Director Commentary" }},
			{"audio-description title", func(tr *collection.Track) { tr.Title = "Audio Description" }},
			{"beside track", func(tr *collection.Track) { tr.Beside = true }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				request, version, found := originalFixture()
				version.Tracks[1].Original, version.Tracks[1].OriginalSource = &isOrig, "file"
				tc.mutate(&version.Tracks[1])
				each := assess(request, version, []collection.Copy{found})
				originalDefault(request, &each)
				if each.refusal != "" || each.picks.audio.ID != "" {
					t.Fatalf("special original track got refusal %q pick %q", each.refusal, each.picks.audio.ID)
				}
			})
		}
	})
}

func TestOriginalDefaultConversionAndPrepared(t *testing.T) {
	t.Run("soundToSend picks original track stream index", func(t *testing.T) {
		request, version, found := originalFixture()
		choice := request.Device.soundToSend(version, found, trackPicks{}, 1, 0)
		if choice.track.ID != "list.1" || choice.index != 2 || !choice.copied {
			t.Fatalf("soundToSend = {track:%q index:%d copied:%v}, want {list.1, 2, true}",
				choice.track.ID, choice.index, choice.copied)
		}
		track, idx, ok := selectedAudio(version, found, trackPicks{}, 1)
		if !ok || track.ID != "list.1" || idx != 2 {
			t.Fatalf("selectedAudio = {%q, %d, %v}, want {list.1, 2, true}", track.ID, idx, ok)
		}
	})

	t.Run("soundToSend preserves original language when substituting a copyable track", func(t *testing.T) {
		isOrig, isDub := true, false
		request, version, found := originalFixture()
		version.Tracks = []collection.Track{
			{ID: "list.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true, Original: &isDub, OriginalSource: "file"},
			{ID: "list.1", Kind: "audio", Codec: "dts", Channels: 6, Language: "jpn", Original: &isOrig, OriginalSource: "file"},
			{ID: "list.2", Kind: "audio", Codec: "ac3", Channels: 6, Language: "jpn", Original: &isDub, OriginalSource: "file"},
		}
		found.Reading.Tracks = []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true, Original: &isDub},
			{Index: 2, Kind: "audio", Codec: "dts", Channels: 6, Language: "jpn", Original: &isOrig},
			{Index: 3, Kind: "audio", Codec: "ac3", Channels: 6, Language: "jpn", Original: &isDub},
		}
		request.Device.Audio = []AudioCapability{{Codec: "ac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}
		choice := request.Device.soundToSend(version, found, trackPicks{}, 1, 0)
		if choice.track.ID != "list.2" || choice.index != 3 || !choice.copied {
			t.Fatalf("soundToSend = {track:%q index:%d copied:%v}, want same-language copy {list.2, 3, true}",
				choice.track.ID, choice.index, choice.copied)
		}
	})

	t.Run("soundToSend keeps original under data cap without matching hint", func(t *testing.T) {
		request, version, found := originalFixture()
		version.Tracks[1].Codec = "ac3"
		version.Tracks[1].Channels = 6
		found.Reading.Tracks[1].Codec = "ac3"
		found.Reading.Tracks[1].Channels = 6
		request.Device.Audio = []AudioCapability{{Codec: "ac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}
		choice := request.Device.soundToSend(version, found, trackPicks{}, 1, 640)
		if choice.track.ID != "list.1" || choice.index != 2 {
			t.Fatalf("capped soundToSend = {track:%q index:%d}, want original {list.1, 2}",
				choice.track.ID, choice.index)
		}
	})

	t.Run("answer sets SelectedAudioTrackID for non-default original over HLS unless skipped", func(t *testing.T) {
		request, version, found := originalFixture()
		each := candidate{
			version: version,
			copy:    found,
			conversion: &conversion{
				sound:   SoundSent{Sent: "as-it-is", Codec: "aac", Channels: 2},
				soundID: "list.1",
				why:     []string{"container-not-played"},
			},
		}
		started := answer(request, each, nil, 0)
		if started.SelectedAudioTrackID != "list.1" {
			t.Fatalf("HLS SelectedAudioTrackID = %q, want list.1", started.SelectedAudioTrackID)
		}
		each.picks.skipOriginal = true
		each.conversion.soundID = "list.0"
		started = answer(request, each, nil, 0)
		if started.SelectedAudioTrackID != "" {
			t.Errorf("skipOriginal HLS SelectedAudioTrackID = %q, want empty", started.SelectedAudioTrackID)
		}
	})
}

func TestOriginalHintOnDefaultOnlyAndUnplayableTracks(t *testing.T) {
	t.Run("default-only player asking for original language keeps original path", func(t *testing.T) {
		for _, capRate := range []int64{0, 20_000_000} {
			name := "uncapped"
			if capRate > 0 {
				name = "capped"
			}
			t.Run(name, func(t *testing.T) {
				request, version, found := originalFixture()
				request.Device.File.ChoosesAudio = false
				request.PreferredAudioLanguage = "jpn"
				request.MaxBitrate = capRate
				each := assess(request, version, []collection.Copy{found})
				if each.picks.skipOriginal {
					t.Fatalf("skipOriginal = true, want false when hint matches non-default original on choosesAudio=false")
				}
				if each.refusal != DeviceCannotPlay {
					t.Fatalf("refusal = %q, want %q so Play copies video over HLS with original audio", each.refusal, DeviceCannotPlay)
				}
				hinted := each
				hinted.refusal = ""
				softPicksConverted(request, &hinted)
				if !hinted.hintAudio || hinted.picks.audio.ID != "list.1" {
					t.Fatalf("softPicksConverted = {hintAudio:%v audio:%q}, want {true, list.1}", hinted.hintAudio, hinted.picks.audio.ID)
				}
				hinted.conversion = &conversion{
					sound:   SoundSent{Sent: "as-it-is", Codec: "aac", Channels: 2},
					soundID: "list.1",
					why:     []string{"sound-not-played"},
				}
				started := answer(request, hinted, nil, 0)
				if started.SelectedAudioTrackID != "list.1" {
					t.Errorf("SelectedAudioTrackID = %q, want list.1", started.SelectedAudioTrackID)
				}
			})
		}
	})

	t.Run("default-only player asking for default dub keeps Direct Play", func(t *testing.T) {
		for _, capRate := range []int64{0, 20_000_000} {
			request, version, found := originalFixture()
			request.Device.File.ChoosesAudio = false
			request.PreferredAudioLanguage = "eng"
			request.MaxBitrate = capRate
			each := assess(request, version, []collection.Copy{found})
			if !each.picks.skipOriginal || each.refusal != "" {
				t.Fatalf("cap=%d assess = {skipOriginal:%v refusal:%q}, want {true, \"\"}", capRate, each.picks.skipOriginal, each.refusal)
			}
			softPicks(request, &each)
			started := answer(request, each, nil, 0)
			if !each.hintAudio || started.SelectedAudioTrackID != "list.0" {
				t.Fatalf("cap=%d got hintAudio=%v selected=%q, want {true, list.0}", capRate, each.hintAudio, started.SelectedAudioTrackID)
			}
		}
	})

	t.Run("default-only player with unmet hint keeps original path", func(t *testing.T) {
		isDub := false
		for _, tc := range []struct {
			name   string
			mutate func(*Request, *collection.Version, *collection.Copy)
		}{
			{"language not present", func(req *Request, _ *collection.Version, _ *collection.Copy) {
				req.PreferredAudioLanguage = "fra"
			}},
			{"non-default declared cannotPlay track", func(req *Request, ver *collection.Version, found *collection.Copy) {
				req.PreferredAudioLanguage = "fra"
				ver.Tracks = append(ver.Tracks, collection.Track{ID: "list.3", Kind: "audio", Codec: "aac", Channels: 2, Language: "fra", Original: &isDub})
				found.Reading.Tracks = append(found.Reading.Tracks, media.Track{Index: 4, Kind: "audio", Codec: "aac", Channels: 2, Language: "fra", Original: &isDub})
				fraID := "list.3"
				req.Device.CannotPlay = []CannotPlay{{VersionID: ver.ID, TrackID: &fraID}}
			}},
			{"default track is commentary", func(req *Request, ver *collection.Version, found *collection.Copy) {
				req.PreferredAudioLanguage = "eng"
				ver.Tracks[0].Commentary = true
				found.Reading.Tracks[0].Commentary = true
			}},
			{"default track is unplayable codec", func(req *Request, ver *collection.Version, found *collection.Copy) {
				req.PreferredAudioLanguage = "eng"
				ver.Tracks[0].Codec = "dts"
				found.Reading.Tracks[0].Codec = "dts"
			}},
			{"default track is reported cannotPlay", func(req *Request, ver *collection.Version, _ *collection.Copy) {
				req.PreferredAudioLanguage = "eng"
				engID := "list.0"
				req.Device.CannotPlay = []CannotPlay{{VersionID: ver.ID, TrackID: &engID}}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request, version, found := originalFixture()
				request.Device.File.ChoosesAudio = false
				tc.mutate(&request, &version, &found)
				each := assess(request, version, []collection.Copy{found})
				if each.picks.skipOriginal || each.refusal != DeviceCannotPlay {
					t.Fatalf("assess = {skipOriginal:%v refusal:%q}, want {false, %q}", each.picks.skipOriginal, each.refusal, DeviceCannotPlay)
				}
			})
		}
	})

	t.Run("default-only player with third-language hint delivers it over HLS copy", func(t *testing.T) {
		isDub := false
		for _, codec := range []string{"aac", "dts"} {
			t.Run(codec, func(t *testing.T) {
				request, version, found := originalFixture()
				request.Device.File.ChoosesAudio = false
				request.PreferredAudioLanguage = "fra"
				version.Tracks = append(version.Tracks, collection.Track{ID: "list.3", Kind: "audio", Codec: codec, Channels: 2, Language: "fra", Original: &isDub})
				found.Reading.Tracks = append(found.Reading.Tracks, media.Track{Index: 4, Kind: "audio", Codec: codec, Channels: 2, Language: "fra", Original: &isDub})
				each := assess(request, version, []collection.Copy{found})
				if each.picks.skipOriginal || each.refusal != DeviceCannotPlay {
					t.Fatalf("assess = {skipOriginal:%v refusal:%q}, want {false, %q}", each.picks.skipOriginal, each.refusal, DeviceCannotPlay)
				}
				hinted := each
				hinted.refusal = ""
				softPicksConverted(request, &hinted)
				if !hinted.hintAudio || hinted.picks.audio.ID != "list.3" {
					t.Fatalf("softPicksConverted = {hintAudio:%v audio:%q}, want {true, list.3}", hinted.hintAudio, hinted.picks.audio.ID)
				}
				hinted.conversion = &conversion{
					sound:   SoundSent{Sent: "converted", Codec: "aac", Channels: 2},
					soundID: "list.3",
					why:     []string{"sound-not-played"},
				}
				if started := answer(request, hinted, nil, 0); started.SelectedAudioTrackID != "list.3" {
					t.Errorf("SelectedAudioTrackID = %q, want list.3", started.SelectedAudioTrackID)
				}
			})
		}
	})

	t.Run("default-only player with original hint on file-only or uncopyable video stays Direct Play on default", func(t *testing.T) {
		request, version, found := originalFixture()
		request.Device.Delivery = []string{"file"}
		request.Device.File.ChoosesAudio = false
		request.PreferredAudioLanguage = "jpn"
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "" || each.hintAudio {
			t.Fatalf("file-only got refusal=%q pick=%q hintAudio=%v, want Direct Play default", each.refusal, each.picks.audio.ID, each.hintAudio)
		}

		request, version, found = originalFixture()
		request.Device.File.ChoosesAudio = false
		request.PreferredAudioLanguage = "jpn"
		found.Keyframes = nil
		found.VideoEndTicks = 0
		each = assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "" || each.hintAudio {
			t.Fatalf("uncopyable got refusal=%q pick=%q hintAudio=%v, want Direct Play default", each.refusal, each.picks.audio.ID, each.hintAudio)
		}
	})

	t.Run("choosesAudio true with unplayable non-original hint never replaces with original", func(t *testing.T) {
		isDub := false
		for _, tc := range []struct {
			name    string
			capRate int64
			mutate  func(*Request, *collection.Version, *collection.Copy)
		}{
			{"unplayable fra codec uncapped", 0, func(req *Request, ver *collection.Version, found *collection.Copy) {
				req.PreferredAudioLanguage = "fra"
				ver.Tracks = append(ver.Tracks, collection.Track{ID: "list.3", Kind: "audio", Codec: "ac3", Channels: 6, Language: "fra", Original: &isDub})
				found.Reading.Tracks = append(found.Reading.Tracks, media.Track{Index: 4, Kind: "audio", Codec: "ac3", Channels: 6, Language: "fra", Original: &isDub})
			}},
			{"unplayable fra codec capped", 20_000_000, func(req *Request, ver *collection.Version, found *collection.Copy) {
				req.PreferredAudioLanguage = "fra"
				ver.Tracks = append(ver.Tracks, collection.Track{ID: "list.3", Kind: "audio", Codec: "ac3", Channels: 6, Language: "fra", Original: &isDub})
				found.Reading.Tracks = append(found.Reading.Tracks, media.Track{Index: 4, Kind: "audio", Codec: "ac3", Channels: 6, Language: "fra", Original: &isDub})
			}},
			{"cannotPlay fra track", 0, func(req *Request, ver *collection.Version, found *collection.Copy) {
				req.PreferredAudioLanguage = "fra"
				ver.Tracks = append(ver.Tracks, collection.Track{ID: "list.3", Kind: "audio", Codec: "aac", Channels: 2, Language: "fra", Original: &isDub})
				found.Reading.Tracks = append(found.Reading.Tracks, media.Track{Index: 4, Kind: "audio", Codec: "aac", Channels: 2, Language: "fra", Original: &isDub})
				fraID := "list.3"
				req.Device.CannotPlay = []CannotPlay{{VersionID: ver.ID, TrackID: &fraID}}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request, version, found := originalFixture()
				request.MaxBitrate = tc.capRate
				tc.mutate(&request, &version, &found)
				each := assess(request, version, []collection.Copy{found})
				if !each.picks.skipOriginal || each.refusal != "" {
					t.Fatalf("assess = {skipOriginal:%v refusal:%q}, want {true, \"\"} so hint is not replaced with marked original", each.picks.skipOriginal, each.refusal)
				}
				originalDefault(request, &each)
				softPicks(request, &each)
				if each.refusal != "" || each.picks.audio.ID != "" || each.hintAudio {
					t.Fatalf("got refusal=%q pick=%q hintAudio=%v, want default eng without swapping to original", each.refusal, each.picks.audio.ID, each.hintAudio)
				}
			})
		}
	})

	t.Run("choosesAudio true with unplayable default matching hint forces HLS instead of original", func(t *testing.T) {
		for _, capRate := range []int64{0, 20_000_000} {
			request, version, found := originalFixture()
			version.Tracks[0].Codec = "ac3"
			version.Tracks[0].Channels = 6
			found.Reading.Tracks[0].Codec = "ac3"
			found.Reading.Tracks[0].Channels = 6
			request.PreferredAudioLanguage = "eng"
			request.MaxBitrate = capRate
			each := assess(request, version, []collection.Copy{found})
			if !each.picks.skipOriginal || each.refusal != DeviceCannotPlay {
				t.Fatalf("cap=%d assess = {skipOriginal:%v refusal:%q}, want {true, %q}", capRate, each.picks.skipOriginal, each.refusal, DeviceCannotPlay)
			}
			hinted := each
			hinted.refusal = ""
			softPicksConverted(request, &hinted)
			if !hinted.hintAudio || hinted.picks.audio.ID != "list.0" {
				t.Fatalf("cap=%d softPicksConverted = {hintAudio:%v audio:%q}, want {true, list.0}", capRate, hinted.hintAudio, hinted.picks.audio.ID)
			}
		}
	})

	t.Run("choosesAudio true matching original keeps skipOriginal false", func(t *testing.T) {
		request, version, found := originalFixture()
		request.PreferredAudioLanguage = "jpn"
		each := assess(request, version, []collection.Copy{found})
		if each.picks.skipOriginal {
			t.Fatalf("skipOriginal = true, want false when hint matches original track itself")
		}
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.refusal != "" || each.picks.audio.ID != "list.1" || !each.hintAudio {
			t.Fatalf("got refusal=%q pick=%q hintAudio=%v, want list.1 (true)", each.refusal, each.picks.audio.ID, each.hintAudio)
		}
	})

	t.Run("explicit audioTrackId wins over original hint on default-only player", func(t *testing.T) {
		request, version, found := originalFixture()
		request.Device.File.ChoosesAudio = false
		explicit := "list.0"
		request.AudioTrackID = &explicit
		request.PreferredAudioLanguage = "jpn"
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != "" || each.picks.audio.ID != "list.0" {
			t.Fatalf("got refusal=%q pick=%q, want Direct Play explicit list.0", each.refusal, each.picks.audio.ID)
		}
		softPicks(request, &each)
		if each.hintAudio {
			t.Fatalf("explicit pick must not set hintAudio=true")
		}
	})

	t.Run("unplayable original codec with matching hint on choosesAudio true forces HLS instead of dub", func(t *testing.T) {
		request, version, found := originalFixture()
		version.Tracks[1].Codec = "dts"
		found.Reading.Tracks[1].Codec = "dts"
		request.PreferredAudioLanguage = "jpn"
		each := assess(request, version, []collection.Copy{found})
		if each.picks.skipOriginal || each.refusal != DeviceCannotPlay {
			t.Fatalf("got skipOriginal=%v refusal=%q, want {false, %q}", each.picks.skipOriginal, each.refusal, DeviceCannotPlay)
		}
	})
}

func TestPreferredAudioHintNeverTurnsPlayableFilmIntoRefusal(t *testing.T) {
	engAC3Fixture := func() (Request, collection.Version, collection.Copy) {
		request, version, found := originalFixture()
		version.Tracks[0].Codec, version.Tracks[0].Channels = "ac3", 6
		found.Reading.Tracks[0].Codec, found.Reading.Tracks[0].Channels = "ac3", 6
		request.PreferredAudioLanguage = "eng"
		return request, version, found
	}

	t.Run("file-only with jpn AAC original uncapped and capped stays Direct Play", func(t *testing.T) {
		for _, capRate := range []int64{0, 20_000_000} {
			request, version, found := engAC3Fixture()
			request.Device.Delivery = []string{"file"}
			request.MaxBitrate = capRate
			each := assess(request, version, []collection.Copy{found})
			if each.refusal != "" {
				t.Fatalf("cap=%d refusal = %q, want empty (Direct Play)", capRate, each.refusal)
			}
			originalDefault(request, &each)
			softPicks(request, &each)
			if each.hintAudio {
				t.Fatalf("cap=%d hintAudio = true, want false (hint unmet)", capRate)
			}
			if started := answer(request, each, nil, 0); started.SelectedAudioTrackID != "list.1" {
				t.Fatalf("cap=%d SelectedAudioTrackID = %q, want original list.1", capRate, started.SelectedAudioTrackID)
			}
		}
	})

	t.Run("AV1 under data cap keeps Direct Play on jpn AAC original", func(t *testing.T) {
		request, version, found := engAC3Fixture()
		request.Device.Video = []VideoCapability{{Codec: "av1", Profiles: []string{"main"}, MaxLevel: 31, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}}
		found.Reading.Picture = &media.Picture{Codec: "av1", Profile: "Main", Level: 8, Width: 1280, Height: 720, FrameRate: 24}
		request.MaxBitrate = 20_000_000
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != "" {
			t.Fatalf("AV1 capped refusal = %q, want empty (Direct Play)", each.refusal)
		}
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.hintAudio || each.picks.audio.ID != "list.1" {
			t.Fatalf("got hintAudio=%v pick=%q, want {false, list.1}", each.hintAudio, each.picks.audio.ID)
		}
	})

	t.Run("AV1 file-only keeps Direct Play on jpn AAC original", func(t *testing.T) {
		request, version, found := engAC3Fixture()
		request.Device.Delivery = []string{"file"}
		request.Device.Video = []VideoCapability{{Codec: "av1", Profiles: []string{"main"}, MaxLevel: 31, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}}
		found.Reading.Picture = &media.Picture{Codec: "av1", Profile: "Main", Level: 8, Width: 1280, Height: 720, FrameRate: 24}
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != "" {
			t.Fatalf("AV1 file-only refusal = %q, want empty (Direct Play)", each.refusal)
		}
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.hintAudio || each.picks.audio.ID != "list.1" {
			t.Fatalf("got hintAudio=%v pick=%q, want {false, list.1}", each.hintAudio, each.picks.audio.ID)
		}
	})

	t.Run("uncopyable video keeps Direct Play on jpn AAC original", func(t *testing.T) {
		request, version, found := engAC3Fixture()
		found.Keyframes = nil
		found.VideoEndTicks = 0
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != "" {
			t.Fatalf("uncopyable video refusal = %q, want empty (Direct Play)", each.refusal)
		}
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.hintAudio || each.picks.audio.ID != "list.1" {
			t.Fatalf("got hintAudio=%v pick=%q, want {false, list.1}", each.hintAudio, each.picks.audio.ID)
		}
	})

	t.Run("eng AAC marked original plays as-is without refusal or HLS conversion", func(t *testing.T) {
		for _, delivery := range [][]string{{"file"}, {"file", "hls"}} {
			request, version, found := engAC3Fixture()
			request.Device.Delivery = delivery
			version.Tracks[1].Language = "eng"
			found.Reading.Tracks[1].Language = "eng"
			each := assess(request, version, []collection.Copy{found})
			if each.refusal != "" {
				t.Fatalf("delivery=%v refusal = %q, want empty (Direct Play)", delivery, each.refusal)
			}
			originalDefault(request, &each)
			softPicks(request, &each)
			if !each.hintAudio || each.picks.audio.ID != "list.1" {
				t.Fatalf("delivery=%v got hintAudio=%v pick=%q, want {true, list.1}", delivery, each.hintAudio, each.picks.audio.ID)
			}
			started := answer(request, each, nil, 0)
			if started.SelectedAudioTrackID != "list.1" {
				t.Fatalf("delivery=%v SelectedAudioTrackID = %q, want list.1", delivery, started.SelectedAudioTrackID)
			}
		}
	})

	t.Run("playable eng AAC alternate beats unplayable eng AC3 default", func(t *testing.T) {
		isDub := false
		for _, tc := range []struct {
			name     string
			delivery []string
			noOrig   bool
		}{
			{"file-only with jpn original", []string{"file"}, false},
			{"file+hls with jpn original", []string{"file", "hls"}, false},
			{"file+hls without original", []string{"file", "hls"}, true},
			{"file-only without original", []string{"file"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request, version, found := engAC3Fixture()
				request.Device.Delivery = tc.delivery
				if tc.noOrig {
					version.Tracks[1].Original, found.Reading.Tracks[1].Original = &isDub, &isDub
				}
				version.Tracks = append(version.Tracks, collection.Track{
					ID: "list.3", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Original: &isDub, OriginalSource: "file",
				})
				found.Reading.Tracks = append(found.Reading.Tracks, media.Track{
					Index: 4, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Original: &isDub,
				})
				each := assess(request, version, []collection.Copy{found})
				if each.refusal != "" {
					t.Fatalf("refusal = %q, want empty (Direct Play)", each.refusal)
				}
				originalDefault(request, &each)
				softPicks(request, &each)
				if !each.hintAudio || each.picks.audio.ID != "list.3" {
					t.Fatalf("got hintAudio=%v pick=%q, want {true, list.3}", each.hintAudio, each.picks.audio.ID)
				}
				if started := answer(request, each, nil, 0); started.SelectedAudioTrackID != "list.3" {
					t.Fatalf("SelectedAudioTrackID = %q, want list.3", started.SelectedAudioTrackID)
				}
			})
		}
	})

	t.Run("eng AAC beats eng AC3 on converted HLS playback", func(t *testing.T) {
		isDub := false
		request, version, found := engAC3Fixture()
		version.Tracks = append(version.Tracks, collection.Track{
			ID: "list.3", Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Language: "eng", Original: &isDub, OriginalSource: "file",
		})
		found.Reading.Tracks = append(found.Reading.Tracks, media.Track{
			Index: 4, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Language: "eng", Original: &isDub,
		})
		each := assess(request, version, []collection.Copy{found})
		each.refusal = ""
		softPicksConverted(request, &each)
		if !each.hintAudio || each.picks.audio.ID != "list.3" {
			t.Fatalf("softPicksConverted got hintAudio=%v pick=%q, want {true, list.3}", each.hintAudio, each.picks.audio.ID)
		}
	})

	t.Run("explicit unplayable audioTrackId still refuses on file-only player", func(t *testing.T) {
		request, version, found := engAC3Fixture()
		request.Device.Delivery = []string{"file"}
		explicit := "list.0"
		request.AudioTrackID = &explicit
		each := assess(request, version, []collection.Copy{found})
		if each.refusal != DeviceCannotPlay {
			t.Fatalf("explicit unplayable pick refusal = %q, want %q", each.refusal, DeviceCannotPlay)
		}
	})

	t.Run("preserves surround channels when HLS copy is available", func(t *testing.T) {
		isDub := false
		for _, isOrig := range []bool{true, false} {
			name := "alternate"
			if isOrig {
				name = "original"
			}
			t.Run(name, func(t *testing.T) {
				makeCase := func(delivery []string, maxCh int, altCh int) (Request, collection.Version, collection.Copy) {
					req, ver, found := engAC3Fixture()
					req.Device.Delivery = delivery
					req.Device.Audio = []AudioCapability{{Codec: "aac", MaxChannels: maxCh}}
					if isOrig {
						ver.Tracks[1].Language, ver.Tracks[1].Channels = "eng", altCh
						found.Reading.Tracks[1].Language, found.Reading.Tracks[1].Channels = "eng", altCh
					} else {
						ver.Tracks = append(ver.Tracks, collection.Track{
							ID: "list.3", Kind: "audio", Codec: "aac", Channels: altCh, Language: "eng", Original: &isDub, OriginalSource: "file",
						})
						found.Reading.Tracks = append(found.Reading.Tracks, media.Track{
							Index: 4, Kind: "audio", Codec: "aac", Channels: altCh, Language: "eng", Original: &isDub,
						})
					}
					return req, ver, found
				}

				// HLS player with 6ch AAC: stereo substitute must NOT beat 5.1 AC3.
				req, ver, found := makeCase([]string{"file", "hls"}, 6, 2)
				each := assess(req, ver, []collection.Copy{found})
				if each.refusal != DeviceCannotPlay {
					t.Fatalf("6ch HLS player got refusal=%q, want %q so 5.1 AC3 converts to 5.1 AAC", each.refusal, DeviceCannotPlay)
				}
				each.refusal = ""
				softPicksConverted(req, &each)
				if each.picks.audio.ID != "list.0" {
					t.Fatalf("6ch HLS softPicksConverted picked %q, want 5.1 AC3 list.0", each.picks.audio.ID)
				}

				// HLS player with 2ch AAC: stereo substitute keeps all deliverable channels.
				req, ver, found = makeCase([]string{"file", "hls"}, 2, 2)
				each = assess(req, ver, []collection.Copy{found})
				if each.refusal != "" {
					t.Fatalf("2ch HLS player got refusal=%q, want Direct Play", each.refusal)
				}
				softPicks(req, &each)
				wantID := "list.3"
				if isOrig {
					wantID = "list.1"
				}
				if each.picks.audio.ID != wantID {
					t.Fatalf("2ch HLS player picked %q, want %q", each.picks.audio.ID, wantID)
				}

				// File-only player with 6ch AAC: stereo substitute avoids refusal.
				req, ver, found = makeCase([]string{"file"}, 6, 2)
				each = assess(req, ver, []collection.Copy{found})
				if each.refusal != "" {
					t.Fatalf("file-only 6ch player got refusal=%q, want Direct Play", each.refusal)
				}
				softPicks(req, &each)
				if each.picks.audio.ID != wantID {
					t.Fatalf("file-only 6ch player picked %q, want %q", each.picks.audio.ID, wantID)
				}

				// HLS player with 6ch AAC and 5.1 AAC substitute: Direct Plays 5.1 AAC.
				req, ver, found = makeCase([]string{"file", "hls"}, 6, 6)
				each = assess(req, ver, []collection.Copy{found})
				if each.refusal != "" {
					t.Fatalf("6ch HLS player with 5.1 AAC got refusal=%q, want Direct Play", each.refusal)
				}
				softPicks(req, &each)
				if each.picks.audio.ID != wantID {
					t.Fatalf("6ch HLS player with 5.1 AAC picked %q, want %q", each.picks.audio.ID, wantID)
				}
			})
		}
	})

	t.Run("exact language beats base-language in-file track when HLS copy is available", func(t *testing.T) {
		isDub := false
		for _, isOrig := range []bool{true, false} {
			name := "alternate"
			if isOrig {
				name = "original"
			}
			t.Run(name, func(t *testing.T) {
				makeCase := func(delivery []string) (Request, collection.Version, collection.Copy) {
					req, ver, found := engAC3Fixture()
					req.PreferredAudioLanguage = "por-BR"
					req.Device.Delivery = delivery
					ver.Tracks[0].Language = "por-BR"
					found.Reading.Tracks[0].Language = "por-BR"
					if isOrig {
						ver.Tracks[1].Language = "por"
						found.Reading.Tracks[1].Language = "por"
					} else {
						ver.Tracks = append(ver.Tracks, collection.Track{
							ID: "list.3", Kind: "audio", Codec: "aac", Channels: 2, Language: "por", Original: &isDub, OriginalSource: "file",
						})
						found.Reading.Tracks = append(found.Reading.Tracks, media.Track{
							Index: 4, Kind: "audio", Codec: "aac", Channels: 2, Language: "por", Original: &isDub,
						})
					}
					return req, ver, found
				}

				// HLS-capable player keeps exact por-BR over HLS.
				req, ver, found := makeCase([]string{"file", "hls"})
				each := assess(req, ver, []collection.Copy{found})
				if each.refusal != DeviceCannotPlay {
					t.Fatalf("HLS player got refusal=%q, want %q so por-BR plays over HLS", each.refusal, DeviceCannotPlay)
				}
				each.refusal = ""
				softPicksConverted(req, &each)
				if each.picks.audio.ID != "list.0" {
					t.Fatalf("HLS softPicksConverted picked %q, want exact por-BR list.0", each.picks.audio.ID)
				}

				// File-only player falls back to base-language por AAC.
				req, ver, found = makeCase([]string{"file"})
				each = assess(req, ver, []collection.Copy{found})
				if each.refusal != "" {
					t.Fatalf("file-only player got refusal=%q, want Direct Play on por AAC", each.refusal)
				}
				softPicks(req, &each)
				wantID := "list.3"
				if isOrig {
					wantID = "list.1"
				}
				if each.picks.audio.ID != wantID {
					t.Fatalf("file-only player picked %q, want %q", each.picks.audio.ID, wantID)
				}
			})
		}
	})
}
