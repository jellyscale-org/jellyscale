//go:build integration

package playback

import (
	"context"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/transcode"
)

// An HEVC picture, which these H.264-only devices are sent re-encoded.
var reencodedPicture = media.Picture{Codec: "hevc", Profile: "Main", Level: 120, Width: 1920, Height: 1080,
	BitDepth: 8, FrameRate: 24, LengthMs: seededLengthMs}

func heardTrack(index int, codec string, channels int, language string) media.Track {
	zero := int64(0)
	return media.Track{Index: index, Kind: "audio", Codec: codec, Channels: channels, SampleRate: 48000,
		Language: language, Default: index == 1, StartTicks: &zero}
}

// splitDevice takes H.264 only and the given sound, over HLS as from a file.
func splitDevice(separate bool, audio ...AudioCapability) Device {
	device := sepAACDevice()
	device.Audio = audio
	device.HLS = &HLSCapability{SeparateAudio: separate, Audio: audio}
	return device
}

var (
	takesEAC3    = AudioCapability{Codec: "eac3", MaxChannels: 6}
	takesAC3     = AudioCapability{Codec: "ac3", MaxChannels: 6}
	takesStereo  = AudioCapability{Codec: "aac", MaxChannels: 2}
	takesAAC51   = AudioCapability{Codec: "aac", MaxChannels: 6}
	stereoEAC3   = AudioCapability{Codec: "eac3", MaxChannels: 2}
	surroundSent = []AudioCapability{takesEAC3, takesAC3, takesStereo}
)

// Beside a re-encoded picture with sound apart and no data limit, a surround
// sound that must be converted is sent as 5.1 first and as the device's AAC
// second, and Play, the track list and the playlist plan all name the first.
func TestReencodedPictureSendsConvertedSurroundFirst(t *testing.T) {
	french := heardTrack(2, "ac3", 6, "fra")
	for name, film := range map[string]struct {
		tracks []media.Track
		audio  []AudioCapability
		codec  string
		groups []string
	}{
		"TrueHD alone": {[]media.Track{heardTrack(1, "truehd", 6, "eng")}, surroundSent,
			"eac3", []string{"audio-eac3", "audio-aac"}},
		"TrueHD beside an AC-3 track": {[]media.Track{heardTrack(1, "truehd", 6, "eng"), french}, surroundSent,
			"eac3", []string{"audio-eac3", "audio-ac3", "audio-aac"}},
		"TrueHD beside a stereo AC-3 track of its language": {[]media.Track{heardTrack(1, "truehd", 6, "eng"), heardTrack(2, "ac3", 2, "eng")}, surroundSent,
			"eac3", []string{"audio-eac3", "audio-ac3", "audio-aac"}},
		"a device that takes 5.1 as AAC alone": {[]media.Track{heardTrack(1, "truehd", 6, "eng")}, []AudioCapability{takesAAC51},
			"aac", []string{"audio-aac"}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			seedWorker(t, pool)
			ctx := context.Background()
			title, versions := seedFilm(t, pool, reencodedPicture, film.tracks...)
			service := explainService(pool)
			request := Request{TitleID: title, Versions: versions, Device: splitDevice(true, film.audio...)}

			simulated, err := service.Simulate(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if sound := simulated.Delivery.Sound; sound.Codec != film.codec || sound.Channels != 6 {
				t.Errorf("simulated sound = %+v, want %s 6ch", sound, film.codec)
			}

			started, err := service.Start(ctx, seedViewer(t, pool), request)
			if err != nil {
				t.Fatal(err)
			}
			if sound := started.Sound; sound.Sent != "converted" || sound.Codec != film.codec || sound.Channels != 6 {
				t.Errorf("how.sound = %+v, want converted %s 6ch", sound, film.codec)
			}
			if slices.Contains(started.Why, "fewer-channels") {
				t.Errorf("how.why = %v says channels were lost from a 5.1 sound sent as 5.1", started.Why)
			}
			selected := versions[0].Tracks[0].ID
			at := slices.IndexFunc(started.Audio, func(each TrackSent) bool { return each.TrackID == selected })
			if first := started.Audio[at].HLSRenditions[0]; first.Codec != film.codec || first.Channels != 6 {
				t.Errorf("the selected track's first delivery = %+v, want %s 6ch", first, film.codec)
			}

			plan := readPlanFor(t, pool, started.ID)
			groups := []string{}
			for _, group := range plan.AudioGroups {
				groups = append(groups, group.GroupID)
				for _, member := range group.Members {
					source := film.tracks[slices.IndexFunc(versions[0].Tracks[:len(film.tracks)], func(track collection.Track) bool { return track.ID == member.TrackID })]
					if source.Channels <= 2 && member.Channels > 2 {
						t.Errorf("%s turned a stereo track into %d channels", group.GroupID, member.Channels)
					}
					if member.TrackID != selected {
						continue
					}
					want := 6
					if group.GroupID == "audio-aac" && film.codec != "aac" {
						want = 2
					}
					if member.Channels != want {
						t.Errorf("%s sends the selected sound as %dch, want %dch", group.GroupID, member.Channels, want)
					}
				}
			}
			if !slices.Equal(groups, film.groups) {
				t.Errorf("audio groups = %v, want %v", groups, film.groups)
			}
		})
	}
}

// Nothing else gains 5.1: a compatible surround track is still copied ahead of
// a conversion, stereo and mono stay stereo, as does a device that declares no
// 5.1, a combined stream, and a Play under a data limit.
func TestReencodedPictureKeepsOtherSound(t *testing.T) {
	trueHD := heardTrack(1, "truehd", 6, "eng")
	for name, play := range map[string]struct {
		tracks []media.Track
		device Device
		cap    int64
		want   SoundSent
	}{
		"a compatible surround track is copied": {[]media.Track{trueHD, heardTrack(2, "ac3", 6, "eng")},
			splitDevice(true, surroundSent...), 0, SoundSent{Sent: "as-it-is", Codec: "ac3", Channels: 6}},
		"stereo": {[]media.Track{heardTrack(1, "truehd", 2, "eng")},
			splitDevice(true, surroundSent...), 0, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
		"mono": {[]media.Track{heardTrack(1, "truehd", 1, "eng")},
			splitDevice(true, surroundSent...), 0, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
		"no 5.1 declared": {[]media.Track{trueHD},
			splitDevice(true, stereoEAC3, takesStereo), 0, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
		"a combined stream": {[]media.Track{trueHD},
			splitDevice(false, surroundSent...), 0, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
		"a data limit": {[]media.Track{trueHD},
			splitDevice(true, takesEAC3, takesAAC51), 10_000_000, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			seedWorker(t, pool)
			title, versions := seedFilm(t, pool, reencodedPicture, play.tracks...)
			started, err := explainService(pool).Start(context.Background(), seedViewer(t, pool),
				Request{TitleID: title, Versions: versions, Device: play.device, MaxBitrate: play.cap})
			if err != nil {
				t.Fatal(err)
			}
			if got := (SoundSent{Sent: started.Sound.Sent, Codec: started.Sound.Codec, Channels: started.Sound.Channels}); got != play.want {
				t.Errorf("how.sound = %+v, want %+v", got, play.want)
			}
		})
	}
}

// A worker with scratch room for the stereo Play and no more still plays the
// film, in stereo: the larger 5.1 sound never costs a viewer the Play.
func TestConvertedSurroundNeverRefusesAPlayStereoWouldStart(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	title, versions := seedFilm(t, pool, reencodedPicture, heardTrack(1, "truehd", 6, "eng"))
	service := explainService(pool)
	who := seedViewer(t, pool)
	if _, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: splitDevice(false, takesStereo)}); err != nil {
		t.Fatal(err)
	}
	var stereoScratch int64
	if err := pool.QueryRow(ctx, `SELECT scratch FROM transcode_jobs`).Scan(&stereoScratch); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM playbacks`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM transcode_jobs`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET scratch_budget = $1`, stereoScratch); err != nil {
		t.Fatal(err)
	}
	service.Making = &transcode.Jobs{Pool: pool}

	started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: splitDevice(true, surroundSent...)})
	if err != nil {
		t.Fatalf("Play was refused where stereo plays: %v", err)
	}
	if sound := started.Sound; sound.Codec != "aac" || sound.Channels != 2 {
		t.Errorf("how.sound = %+v, want stereo aac", sound)
	}
}
