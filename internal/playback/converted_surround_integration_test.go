//go:build integration

package playback

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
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
func splitDevice(audio ...AudioCapability) Device {
	device := sepAACDevice()
	device.Audio = audio
	device.HLS = &HLSCapability{Audio: audio}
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
			request := Request{TitleID: title, Versions: versions, Device: splitDevice(film.audio...)}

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
// 5.1, and a Play under a data limit.
func TestReencodedPictureKeepsOtherSound(t *testing.T) {
	trueHD := heardTrack(1, "truehd", 6, "eng")
	for name, play := range map[string]struct {
		tracks []media.Track
		device Device
		cap    int64
		want   SoundSent
	}{
		"a compatible surround track is copied": {[]media.Track{trueHD, heardTrack(2, "ac3", 6, "eng")},
			splitDevice(surroundSent...), 0, SoundSent{Sent: "as-it-is", Codec: "ac3", Channels: 6}},
		"stereo": {[]media.Track{heardTrack(1, "truehd", 2, "eng")},
			splitDevice(surroundSent...), 0, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
		"mono": {[]media.Track{heardTrack(1, "truehd", 1, "eng")},
			splitDevice(surroundSent...), 0, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
		"no 5.1 declared": {[]media.Track{trueHD},
			splitDevice(stereoEAC3, takesStereo), 0, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
		"a data limit": {[]media.Track{trueHD},
			splitDevice(takesEAC3, takesAAC51), 10_000_000, SoundSent{Sent: "converted", Codec: "aac", Channels: 2}},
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
// film, in stereo with its sound apart: the larger 5.1 sound never costs a
// viewer the Play, or the choice of sound track.
func TestConvertedSurroundNeverRefusesAPlayStereoWouldStart(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	title, versions := seedFilm(t, pool, reencodedPicture, heardTrack(1, "truehd", 6, "eng"))
	service := explainService(pool)
	who := seedViewer(t, pool)
	if _, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: splitDevice(takesStereo)}); err != nil {
		t.Fatal(err)
	}
	var stereoScratch int64
	if err := pool.QueryRow(ctx, `SELECT sum(scratch)::bigint FROM transcode_jobs`).Scan(&stereoScratch); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{`DELETE FROM playbacks`, `DELETE FROM transcode_jobs`} {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET scratch_budget = $1`, stereoScratch); err != nil {
		t.Fatal(err)
	}

	started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: splitDevice(surroundSent...)})
	if err != nil {
		t.Fatalf("Play was refused where stereo plays: %v", err)
	}
	assertSeparateStereo(t, pool, started)
}

// Where no sound can be made apart, here because the worker already holds all
// the sound jobs it may, the film still plays as one stereo stream.
func TestConvertedSurroundStillFallsBackToOneStereoStream(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	for i := range 8 {
		if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, worker, lease_expires_at, cost, memory, scratch, kind)
			VALUES ($1, '{"AudioOnly":true,"AudioCopy":"aac"}', $1, 0, 0, $2, 'running', 'worker-1', now() + interval '1 hour', 0.02, 1, 1, 'audio')`,
			"other-sound-"+strconv.Itoa(i), spec.OutputVersion); err != nil {
			t.Fatal(err)
		}
	}
	title, versions := seedFilm(t, pool, reencodedPicture, heardTrack(1, "truehd", 6, "eng"))

	started, err := explainService(pool).Start(ctx, seedViewer(t, pool),
		Request{TitleID: title, Versions: versions, Device: splitDevice(surroundSent...)})
	if err != nil {
		t.Fatalf("Play was refused where one stream plays: %v", err)
	}
	if sound := started.Sound; sound.Codec != "aac" || sound.Channels != 2 {
		t.Errorf("how.sound = %+v, want stereo aac", sound)
	}
	if plan := readPlanFor(t, pool, started.ID); len(plan.AudioGroups) != 0 {
		t.Errorf("audio groups = %+v, want one combined stream", plan.AudioGroups)
	}
}

// assertSeparateStereo checks that the Play has sound apart, says stereo AAC,
// and reserved exactly that for its selected sound.
func assertSeparateStereo(t *testing.T, pool *pgxpool.Pool, started Started) {
	t.Helper()
	if sound := started.Sound; sound.Sent != "converted" || sound.Codec != "aac" || sound.Channels != 2 {
		t.Errorf("how.sound = %+v, want converted stereo aac", sound)
	}
	if !slices.Contains(started.Why, "fewer-channels") {
		t.Errorf("how.why = %v, want fewer-channels for a 5.1 sound sent as stereo", started.Why)
	}
	plan := readPlanFor(t, pool, started.ID)
	if len(plan.AudioGroups) == 0 {
		t.Fatal("the Play is one combined stream, want sound apart")
	}
	// Neither film has a sound to copy, so stereo AAC is the only group.
	if len(plan.AudioGroups) != 1 {
		t.Fatalf("audio groups = %+v, want stereo aac alone", plan.AudioGroups)
	}
	for _, member := range plan.AudioGroups[0].Members {
		if !member.Default {
			continue
		}
		reserved := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, plan.Streams[member.Stream].Hash)
		if sent := plan.Streams[member.Stream].Spec; reserved != 1 || sent.AudioEncode != "aac" || sent.AudioEncodeChannels != 2 {
			t.Errorf("selected sound = %s %dch with %d jobs, want one aac 2ch job", sent.AudioEncode, sent.AudioEncodeChannels, reserved)
		}
		return
	}
	t.Error("the first audio group has no default member")
}

// A viewer who joins a picture already being made, and needs a sound nobody is
// making, gets it in stereo on a worker with room for no more than that.
func TestConvertedSurroundJoiningAPictureTakesStereoWhereOnlyThatFits(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	title, versions := seedFilm(t, pool, reencodedPicture, heardTrack(1, "truehd", 6, "eng"), heardTrack(2, "truehd", 6, "fra"))
	service := explainService(pool)
	french := versions[0].Tracks[1].ID
	other := seedViewer(t, pool)
	if _, err := service.Start(ctx, other, Request{TitleID: title, Versions: versions, Device: splitDevice(takesStereo), AudioTrackID: &french}); err != nil {
		t.Fatal(err)
	}
	// Every seeded viewer signs in with the same credential, which only one device may hold.
	if _, err := pool.Exec(ctx, `UPDATE devices SET credential_hash = '\\x08' WHERE id = $1::uuid`, other.DeviceID); err != nil {
		t.Fatal(err)
	}
	// Both tracks are as long as each other, so the French stereo job measures the English one.
	if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET scratch_budget =
		(SELECT sum(scratch) + min(scratch) FROM transcode_jobs)`); err != nil {
		t.Fatal(err)
	}

	started, err := service.Start(ctx, seedViewer(t, pool), Request{TitleID: title, Versions: versions, Device: splitDevice(surroundSent...)})
	if err != nil {
		t.Fatalf("Play was refused where stereo plays: %v", err)
	}
	assertSeparateStereo(t, pool, started)
	if jobs := countSQL(t, pool, `SELECT count(*) FROM transcode_jobs`); jobs != 3 {
		t.Errorf("jobs = %d, want one picture shared and one sound for each viewer", jobs)
	}
}
