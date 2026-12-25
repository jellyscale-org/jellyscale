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
		ID:        "copy-orig",
		VersionID: version.ID,
		TrackList: "list",
		Container: "mkv",
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "h264", Width: 1280, Height: 720, FrameRate: 24},
			Tracks: []media.Track{
				{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true, Original: &isDub},
				{Index: 2, Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", Original: &isOrig},
				{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
			},
		},
	}
	device := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true, Subtitles: []string{"subrip"}},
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

	t.Run("does not trigger conversion when original is unplayable in-file", func(t *testing.T) {
		request, version, found := originalFixture()
		version.Tracks[1].Codec = "dts"
		found.Reading.Tracks[1].Codec = "dts"
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.conversion != nil {
			t.Fatalf("unexpected refusal %q or conversion %v", each.refusal, each.conversion)
		}
		if each.picks.audio.ID != "" {
			t.Fatalf("unplayable original was selected: %q", each.picks.audio.ID)
		}
		started := answer(request, each, nil, 0)
		if started.SelectedAudioTrackID != "" {
			t.Errorf("SelectedAudioTrackID = %q, want empty", started.SelectedAudioTrackID)
		}
	})

	t.Run("keeps default-only players on Direct Play without breaking them", func(t *testing.T) {
		request, version, found := originalFixture()
		request.Device.File.ChoosesAudio = false
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.refusal != "" || each.conversion != nil {
			t.Fatalf("default-only player got refusal %q or conversion %v", each.refusal, each.conversion)
		}
		if each.picks.audio.ID != "" {
			t.Fatalf("default-only player switched track to %q", each.picks.audio.ID)
		}
		started := answer(request, each, nil, 0)
		if started.SelectedAudioTrackID != "" {
			t.Errorf("SelectedAudioTrackID = %q, want empty for default-only player", started.SelectedAudioTrackID)
		}
	})

	t.Run("explicit audioTrackId wins over original", func(t *testing.T) {
		request, version, found := originalFixture()
		explicit := "list.0"
		request.AudioTrackID = &explicit
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.picks.audio.ID != "list.0" {
			t.Fatalf("explicit pick overridden: got %q, want list.0", each.picks.audio.ID)
		}
	})

	t.Run("preferredAudioLanguage hint wins over original when matched", func(t *testing.T) {
		request, version, found := originalFixture()
		request.PreferredAudioLanguage = "eng"
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		softPicks(request, &each)
		if each.picks.audio.ID != "list.0" || !each.hintAudio {
			t.Fatalf("matched hint got %q (hintAudio=%v), want list.0 (hintAudio=true)", each.picks.audio.ID, each.hintAudio)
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
			if each.picks.audio.ID != "" {
				t.Fatalf("unknown original picked %q", each.picks.audio.ID)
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
		if each.picks.audio.ID != "" {
			t.Fatalf("already-default original set pick %q", each.picks.audio.ID)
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
		// Make first original unplayable so the second playable original is picked.
		version.Tracks[1].Codec = "dts"
		found.Reading.Tracks[1].Codec = "dts"
		each := assess(request, version, []collection.Copy{found})
		originalDefault(request, &each)
		if each.picks.audio.ID != "list.3" {
			t.Fatalf("got %q, want playable second original list.3", each.picks.audio.ID)
		}

		// When both are playable and the second is marked default, prefer it.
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
				if each.picks.audio.ID != "" {
					t.Fatalf("special original track %q was picked", each.picks.audio.ID)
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
		// selectedAudio resolves original stream index for prepared renditions too.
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

	t.Run("soundToSend keeps original under data cap", func(t *testing.T) {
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

	t.Run("answer sets SelectedAudioTrackID for non-default original over HLS", func(t *testing.T) {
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
		if started.Audio[1].Delivery != "in-stream" {
			t.Fatalf("audio[1].Delivery = %q, want in-stream", started.Audio[1].Delivery)
		}

		// When original matches the file's default, SelectedAudioTrackID stays empty.
		version.Tracks[0].Default, version.Tracks[1].Default = false, true
		each.version = version
		started = answer(request, each, nil, 0)
		if started.SelectedAudioTrackID != "" {
			t.Errorf("already-default original HLS SelectedAudioTrackID = %q, want empty", started.SelectedAudioTrackID)
		}
	})

	t.Run("explicit pick and hint win in soundToSend", func(t *testing.T) {
		request, version, found := originalFixture()
		picks := trackPicks{audio: version.Tracks[0], audioIndex: 1}
		choice := request.Device.soundToSend(version, found, picks, 1, 0)
		if choice.track.ID != "list.0" || choice.index != 1 {
			t.Fatalf("soundToSend with pick = {track:%q index:%d}, want {list.0, 1}", choice.track.ID, choice.index)
		}
	})

	t.Run("sound-did-not-start on original stays in original language", func(t *testing.T) {
		request, version, found := originalFixture()
		trackID := "list.1"
		request.Device.CannotPlay = []CannotPlay{{VersionID: version.ID, TrackID: &trackID, Reason: soundDidNotStart}}
		choice := request.Device.soundToSend(version, found, trackPicks{}, 1, 0)
		if choice.track.ID != "list.1" || !choice.silent || choice.copied {
			t.Fatalf("silent original soundToSend = {track:%q silent:%v copied:%v}, want {list.1, true, false}",
				choice.track.ID, choice.silent, choice.copied)
		}
	})
}
