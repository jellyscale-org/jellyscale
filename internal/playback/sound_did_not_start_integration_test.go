//go:build integration

package playback_test

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	playbacks "jellyscale/internal/playback"
)

// silentSound is the reason an app gives for a track whose sound never started.
const silentSound = "sound-did-not-start"

// eac3Film is a 2 s H.264 film whose one sound is E-AC-3 5.1, in an MKV.
func eac3Film(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=olive:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-ac", "6", "-c:a", "eac3", "-metadata:s:a:0", "language=eng", "-disposition:a:0", "default")
}

// formats is a list of sounds as a statement declares them, each as codec:channels.
func formats(each ...string) []map[string]any {
	declared := []map[string]any{}
	for _, format := range each {
		codec, channels, _ := strings.Cut(format, ":")
		count, err := strconv.Atoi(channels)
		if err != nil {
			panic("formats: " + format + " is not codec:channels")
		}
		declared = append(declared, map[string]any{"codec": codec, "maxChannels": count})
	}
	return declared
}

// silentBrowser plays H.264 in MKV and MP4. It plays as a file the sounds in
// file, and over HLS those in hls, or those in file when hls is nil.
func silentBrowser(file, hls []map[string]any) map[string]any {
	device := with(mp4Browser(), "file", map[string]any{"containers": []string{"mkv", "mp4"}, "choosesAudio": false, "subtitles": []string{}})
	device = with(device, "audio", file)
	if hls != nil {
		device = with(device, "hls", map[string]any{"audio": hls})
	}
	return device
}

// mp4Sound plays H.264 in MP4 only, so a film in an MKV always goes over HLS,
// and over HLS the sounds in declared.
func mp4Sound(declared []map[string]any) map[string]any {
	return with(mp4Browser(), "audio", declared)
}

// soundReport is an app's report that the sound of a track did not start.
func soundReport(versionID, trackID string) map[string]any {
	return map[string]any{"versionId": versionID, "trackId": trackID, "reason": silentSound}
}

// soundTracks are the ids of a version's audio tracks, its default first.
func soundTracks(t *testing.T, film version) []string {
	t.Helper()
	var tracks []string
	for _, track := range film.Tracks {
		switch {
		case track.Kind != "audio":
		case track.Default:
			tracks = slices.Insert(tracks, 0, track.ID)
		default:
			tracks = append(tracks, track.ID)
		}
	}
	if len(tracks) == 0 {
		t.Fatalf("the film has no sound: %+v", film.Tracks)
	}
	return tracks
}

// replay is what an app keeps of the answer to a Play that follows a report.
type replay struct {
	soundAnswer
	ID                   string `json:"id"`
	SelectedAudioTrackID string `json:"selectedAudioTrackId"`
}

// inStream is the audio track the stream carries, as the answer lists it.
func (got replay) inStream() string {
	for _, track := range got.Audio {
		if track.Delivery == "in-stream" {
			return track.TrackID
		}
	}
	return ""
}

func (deploy *rig) replayed(request map[string]any) replay {
	deploy.t.Helper()
	var got replay
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	return got
}

// expected is what a replay's answer is expected to say: how it is delivered, what
// it sends of the film's sound and why.
type expected struct {
	delivery string
	sound    string
	codec    string
	channels int
	why      []string
}

// encodedAs is a stream whose sound is the film's, converted to codec: the
// picture's reasons come first, then the silence, then what converting cost.
func encodedAs(codec string, channels int, picture ...string) expected {
	why := append(slices.Clone(picture), silentSound, "sound-not-played")
	if channels < 6 {
		why = append(why, "fewer-channels")
	}
	return expected{delivery: "hls", sound: "converted", codec: codec, channels: channels, why: why}
}

// copiedAs is a stream whose sound is a track of the film as it is.
func copiedAs(codec string, channels int, picture ...string) expected {
	return expected{delivery: "hls", sound: "as-it-is", codec: codec, channels: channels, why: picture}
}

// wantReplay fails unless the answer is the one wanted and, for a stream, the
// sound in the stream itself is what the answer says. It then ends the
// playback, as an app does when it replays.
func (deploy *rig) wantReplay(what string, got replay, want expected) {
	deploy.t.Helper()
	defer deploy.end(deploy.credential, got.ID)
	if got.Delivery != want.delivery || !slices.Equal(got.How.Why, want.why) {
		deploy.t.Errorf("%s: sent as %s because %v, want %s because %v", what, got.Delivery, got.How.Why, want.delivery, want.why)
	}
	if want.delivery == "file" {
		return
	}
	if sound := got.How.Sound; sound.Sent != want.sound || sound.Codec != want.codec || sound.Channels != want.channels {
		deploy.t.Errorf("%s: how.sound is %+v, want %s %s %d", what, sound, want.sound, want.codec, want.channels)
	}
	heard := probed(deploy.t, deploy.whole(converted{Link: got.Link}), "a:0", "stream=codec_name,channels")
	if want := fmt.Sprintf("%s,%d", want.codec, want.channels); heard != want {
		deploy.t.Errorf("%s: the stream's sound is %s, want %s", what, heard, want)
	}
}

// wantIdentityOffers fails unless identity names each field among the optional
// fields of startPlayback, as an app checks before it sends one.
func (deploy *rig) wantIdentityOffers(fields ...string) {
	deploy.t.Helper()
	var identity struct {
		Versions []struct {
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api", "", nil), http.StatusOK, &identity)
	if len(identity.Versions) == 0 {
		deploy.t.Fatal("identity names no version")
	}
	offered := identity.Versions[0].OptionalFields["startPlayback"]
	for _, field := range fields {
		if !slices.Contains(offered, field) {
			deploy.t.Errorf("identity offers %v for startPlayback, want %s", offered, field)
		}
	}
}

// An app that reports a track whose sound never started, and drops the format
// from what it declares, is sent the next declared format on each replay: the
// file's own sound as a file, copied over HLS, then converted to E-AC-3, AC-3,
// AAC surround and stereo AAC, each answer giving the reason and each stream
// carrying the sound it says. With nothing left to drop it is sent stereo AAC
// again, as asked: the server keeps nothing of the report.
func TestReplayAfterSilentSoundMovesDownTheDeclaredFormats(t *testing.T) {
	deploy := started(t, map[string][]byte{"Lone Tide (2004).mkv": eac3Film(t)})
	titleID := deploy.filmID("Lone Tide")
	film := deploy.onlyVersion(titleID)
	track := soundTracks(t, film)[0]
	silent := []map[string]any{soundReport(film.ID, track)}
	deploy.wantIdentityOffers("device.cannotPlay.picture", "device.cannotPlay.reason")

	type step struct {
		name     string
		device   map[string]any
		reported bool
		want     expected
	}
	every := formats("eac3:6", "ac3:6", "aac:6", "aac:2")
	for name, steps := range map[string][]step{
		"from a file": {
			{"as a file", silentBrowser(every, nil), false, expected{delivery: "file", why: []string{}}},
			{"silent, no format dropped", silentBrowser(every, nil), true, encodedAs("eac3", 6)},
			{"E-AC-3 dropped", silentBrowser(formats("ac3:6", "aac:6", "aac:2"), nil), true, encodedAs("ac3", 6)},
			{"AC-3 dropped", silentBrowser(formats("aac:6", "aac:2"), nil), true, encodedAs("aac", 6)},
			{"AAC surround dropped", silentBrowser(formats("aac:2"), nil), true, encodedAs("aac", 2)},
			{"nothing left to drop", silentBrowser(formats("aac:2"), nil), true, encodedAs("aac", 2)},
			{"every format dropped", silentBrowser(formats(), nil), true, encodedAs("aac", 2)},
		},
		"from copied sound": {
			{"copied over HLS", silentBrowser(formats("ac3:6", "aac:6", "aac:2"), every), false, copiedAs("eac3", 6)},
			{"E-AC-3 dropped from the HLS list", silentBrowser(formats("ac3:6", "aac:6", "aac:2"), formats("ac3:6", "aac:6", "aac:2")), true, encodedAs("ac3", 6)},
			// The HLS list is the declaration, even empty: the file's still names AAC surround.
			{"the HLS list emptied", silentBrowser(formats("ac3:6", "aac:6", "aac:2"), formats()), true, encodedAs("aac", 2)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			deploy := *deploy
			deploy.t = t
			for _, each := range steps {
				device := each.device
				if each.reported {
					device = with(device, "cannotPlay", silent)
				}
				got := deploy.replayed(map[string]any{"titleId": titleID, "device": device})
				deploy.wantReplay(each.name, got, each.want)
				if got.SelectedAudioTrackID != "" || (each.want.delivery == "hls" && got.inStream() != track) {
					t.Errorf("%s: selected %q and in-stream %q, want no pick and the film's one sound %s", each.name, got.SelectedAudioTrackID, got.inStream(), track)
				}
			}
		})
	}

	// A player that plays no stream has nothing to be sent instead: it is told so.
	t.Run("a player of files only", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		device := with(phone(), "audio", formats("eac3:6", "aac:2"))
		deploy.wantReplay("plays the file", deploy.replayed(map[string]any{"titleId": titleID, "device": device}), expected{delivery: "file", why: []string{}})
		wantRefused(t, "told its sound did not start", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": with(device, "cannotPlay", silent)}),
			http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	})
}

// A report that gives no reason, an empty or null one, or one this server does
// not know, is read as such reports always were: the same delivery, with no
// silence among its reasons. So is a report of the version, whatever its reason,
// and a body whose reason is not a string is refused like any wrong type. A long
// list of reports, the realistic browser's, changes none of it.
func TestAReportWithoutTheReasonIsReadAsBefore(t *testing.T) {
	deploy := started(t, map[string][]byte{"Lone Tide (2004).mkv": eac3Film(t)})
	titleID := deploy.filmID("Lone Tide")
	film := deploy.onlyVersion(titleID)
	track := soundTracks(t, film)[0]
	device := mp4Sound(formats("eac3:6", "ac3:6", "aac:2"))
	play := func(cannotPlay ...map[string]any) map[string]any {
		return map[string]any{"titleId": titleID, "device": with(device, "cannotPlay", cannotPlay)}
	}
	plain := map[string]any{"versionId": film.ID, "trackId": track}
	asBefore := expected{delivery: "hls", sound: "converted", codec: "eac3", channels: 6, why: []string{"container-not-played", "sound-not-played"}}

	deploy.wantReplay("a report with no reason", deploy.replayed(play(plain)), asBefore)
	for name, reason := range map[string]any{"a null reason": nil, "an empty reason": "", "a reason from a later server": "a-reason-from-a-later-server"} {
		deploy.wantReplay(name, deploy.replayed(play(with(plain, "reason", reason))), asBefore)
	}

	// The version named with the reason is the version named, as without it: its picture is re-encoded and the
	// device's failure told, and its sound is not said to have been silent.
	failed := deploy.replayed(play(map[string]any{"versionId": film.ID, "trackId": nil, "reason": silentSound}))
	if why := failed.How.Why; failed.How.Picture.Sent != "re-encoded" || !slices.Contains(why, "failed-on-device") || slices.Contains(why, silentSound) {
		t.Errorf("a report of the version with the reason: picture %q because %v, want it re-encoded, failed on the device and not silent", failed.How.Picture.Sent, why)
	}
	deploy.end(deploy.credential, failed.ID)

	wantRefused(t, "a reason that is not a string", deploy.play(deploy.credential, play(with(plain, "reason", 5))),
		http.StatusBadRequest, "invalid-request", "update-app")

	reports := make([]map[string]any, 0, 301)
	for index := range 300 {
		reports = append(reports, map[string]any{
			"versionId": fmt.Sprintf("5eb97db7-0e14-4f7e-a883-%012d", index), "trackId": fmt.Sprintf("track-%d", index), "reason": silentSound})
	}
	long := play(append(reports, soundReport(film.ID, track))...)
	if size := len(asJSON(t, long)); size < 16<<10 || size >= 64<<10 {
		t.Fatalf("the long list's body is %d bytes, want between 16 KiB and 64 KiB", size)
	}
	deploy.wantReplay("a long list", deploy.replayed(long), encodedAs("eac3", 6, "container-not-played"))
}

// getTitlePlayability reads the report as Play does: a track whose sound did not
// start is not the one sent as it is, so a player that can stream is told the
// film plays over HLS, and one that cannot is told it does not. A reason this
// server does not know is no reason.
func TestPlayabilityFollowsAReportOfSilentSound(t *testing.T) {
	deploy := started(t, map[string][]byte{"Lone Tide (2004).mkv": eac3Film(t)})
	titleID := deploy.filmID("Lone Tide")
	film := deploy.onlyVersion(titleID)
	track := soundTracks(t, film)[0]
	silent := []map[string]any{soundReport(film.ID, track)}
	other := []map[string]any{{"versionId": film.ID, "trackId": track, "reason": "a-reason-from-a-later-server"}}
	plain := []map[string]any{{"versionId": film.ID, "trackId": track}}
	browser := silentBrowser(formats("eac3:6", "aac:2"), nil)
	fileOnly := with(phone(), "audio", formats("eac3:6", "aac:2"))

	original := func(device map[string]any, cannotPlay []map[string]any) map[string]any {
		deploy.t.Helper()
		return deploy.playability(titleID, with(device, "cannotPlay", cannotPlay)).entry(t, film.ID)
	}
	delivery := func(entry map[string]any) string {
		renditions, _ := entry["renditions"].([]any)
		if len(renditions) == 0 {
			return ""
		}
		first, _ := renditions[0].(map[string]any)
		delivery, _ := first["delivery"].(string)
		return delivery
	}
	if got := delivery(original(browser, nil)); got != "file" {
		t.Errorf("the browser is told the film plays as %q, want a file", got)
	}
	if got := delivery(original(browser, silent)); got != "hls" {
		t.Errorf("after its sound did not start the browser is told the film plays as %q, want HLS", got)
	}
	same(t, "a reason this server does not know", original(browser, other), asJSON(t, original(browser, plain)))
	same(t, "a player of files only", original(fileOnly, silent), `{"playable":false,"reason":"device-cannot-play","action":"choose-another"}`)
}

// A playback that carries the film's other sound, copied because the default
// cannot be, is the one the app reports: the next replay then converts the
// default and says why although the default itself was never named, and the
// next converts it again once it is. A viewer's own pick is never swapped for
// another track: it is converted to the next format, and refused when nothing
// declared takes it. Another track's report is not why a pick is converted.
func TestReplayAfterSilentSoundKeepsTheTrackTheViewerPicked(t *testing.T) {
	deploy := started(t, map[string][]byte{"Double Tide (2004).mkv": dualSound(t)})
	titleID := deploy.filmID("Double Tide")
	film := deploy.onlyVersion(titleID)
	tracks := soundTracks(t, film)
	def, alt := tracks[0], tracks[1]
	const pictureReason = "container-not-played"

	t.Run("no pick", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		for _, each := range []struct {
			name     string
			declared []map[string]any
			reported []string
			want     expected
			sounding string
		}{
			{"the alternate is copied", formats("eac3:6", "ac3:6", "aac:2"), nil, copiedAs("eac3", 6, pictureReason), alt},
			{"the alternate was reported", formats("ac3:6", "aac:2"), []string{alt}, encodedAs("ac3", 6, pictureReason), def},
			{"the default was reported too", formats("aac:2"), []string{alt, def}, encodedAs("aac", 2, pictureReason), def},
			{"nothing left to drop", formats("aac:2"), []string{alt, def}, encodedAs("aac", 2, pictureReason), def},
		} {
			var cannotPlay []map[string]any
			for _, reported := range each.reported {
				cannotPlay = append(cannotPlay, soundReport(film.ID, reported))
			}
			got := deploy.replayed(map[string]any{"titleId": titleID, "device": with(mp4Sound(each.declared), "cannotPlay", cannotPlay)})
			deploy.wantReplay(each.name, got, each.want)
			if got.SelectedAudioTrackID != "" || got.inStream() != each.sounding {
				t.Errorf("%s: selected %q and in-stream %q, want no pick and %s", each.name, got.SelectedAudioTrackID, got.inStream(), each.sounding)
			}
		}
	})

	t.Run("a pick", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		pick := func(declared []map[string]any, reported ...string) map[string]any {
			var cannotPlay []map[string]any
			for _, track := range reported {
				cannotPlay = append(cannotPlay, soundReport(film.ID, track))
			}
			return map[string]any{"titleId": titleID, "audioTrackId": alt, "device": with(mp4Sound(declared), "cannotPlay", cannotPlay)}
		}
		for _, each := range []struct {
			name    string
			request map[string]any
			want    expected
		}{
			{"the pick is copied", pick(formats("eac3:6", "ac3:6", "aac:2")), copiedAs("eac3", 6, pictureReason)},
			{"another track was reported", pick(formats("eac3:6", "ac3:6", "aac:2"), def), copiedAs("eac3", 6, pictureReason)},
			{"the pick was reported", pick(formats("ac3:6", "aac:2"), alt), encodedAs("ac3", 6, pictureReason)},
			{"the pick was reported again", pick(formats("aac:2"), alt), encodedAs("aac", 2, pictureReason)},
		} {
			got := deploy.replayed(each.request)
			deploy.wantReplay(each.name, got, each.want)
			if got.SelectedAudioTrackID != alt || got.inStream() != alt {
				t.Errorf("%s: selected %q and in-stream %q, want the pick %s", each.name, got.SelectedAudioTrackID, got.inStream(), alt)
			}
		}
		wantRefused(t, "the pick was reported and nothing declared takes it", deploy.play(deploy.credential, pick(formats(), alt)),
			http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
	})
}

// A viewer's data cap re-encodes the picture and encodes the sound whatever the
// app reports, so the report changes nothing of what is sent. The answer still
// says the sound did not start: after the cap, before what encoding cost.
func TestReplayAfterSilentSoundUnderADataCapSaysSo(t *testing.T) {
	deploy := started(t, map[string][]byte{"Lone Tide (2004).mkv": eac3Film(t)})
	titleID := deploy.filmID("Lone Tide")
	film := deploy.onlyVersion(titleID)
	track := soundTracks(t, film)[0]
	device := with(silentBrowser(formats("eac3:6", "ac3:6", "aac:6", "aac:2"), nil), "cannotPlay", []map[string]any{soundReport(film.ID, track)})

	got := deploy.replayed(map[string]any{"titleId": titleID, "device": device, "maxBitrate": 2_000_000})
	defer deploy.end(deploy.credential, got.ID)
	if sound := got.How.Sound; got.Delivery != "hls" || got.How.Picture.Sent != "re-encoded" || sound.Sent != "converted" || sound.Codec != "aac" || sound.Channels != 2 {
		t.Errorf("under a cap: %s, picture %s, sound %+v, want an HLS re-encode with the sound converted to stereo AAC", got.Delivery, got.How.Picture.Sent, sound)
	}
	if want := []string{"data-cap", silentSound, "sound-not-played", "fewer-channels"}; !slices.Equal(got.How.Why, want) {
		t.Errorf("under a cap: because %v, want %v", got.How.Why, want)
	}
}

// wantRenditionToldOnlyOfItsOwnTrack plays the film whose default sound is FLAC 5.1, with an AC-3 5.1 track of the same
// language beside it, as a device that takes AC-3 over HLS and not FLAC. A live conversion would copy the AC-3 track in
// the default's place, but the prepared rendition carries the default as stereo AAC whatever the app reports, so a
// report of the AC-3 track changes nothing of its answer, and only a report of the default says the sound did not
// start, after the picture's reasons and before what converting cost.
func (deploy *rig) wantRenditionToldOnlyOfItsOwnTrack() {
	t := deploy.t
	t.Helper()
	titleID := deploy.filmID("Copper Ridge")
	film := deploy.onlyVersion(titleID)
	tracks := soundTracks(t, film)
	def, alt := tracks[0], tracks[1]
	device := mp4Sound(formats("aac:2", "ac3:6", "eac3:6"))
	play := func(what string, reported ...string) replay {
		t.Helper()
		var cannotPlay []map[string]any
		for _, track := range reported {
			cannotPlay = append(cannotPlay, soundReport(film.ID, track))
		}
		got := deploy.replayed(map[string]any{"titleId": titleID, "device": with(device, "cannotPlay", cannotPlay)})
		defer deploy.end(deploy.credential, got.ID)
		if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->'streams'->'p'->'spec'->>'Prepared')::boolean`, got.ID) != 1 {
			t.Errorf("%s: the Play was not sent the prepared rendition", what)
		}
		if sound := got.How.Sound; got.inStream() != def || sound.Sent != "converted" || sound.Codec != "aac" || sound.Channels != 2 {
			t.Errorf("%s: the stream carries %s as %+v, want the default %s converted to stereo AAC", what, got.inStream(), sound, def)
		}
		return got
	}

	plain := play("no report")
	cost := []string{"sound-not-played", "fewer-channels"}
	picture := len(plain.How.Why) - len(cost)
	if picture < 0 || !slices.Equal(plain.How.Why[picture:], cost) {
		t.Fatalf("with no report: because %v, want the picture's reasons then %v", plain.How.Why, cost)
	}
	if got := play("the AC-3 track was reported", alt); !slices.Equal(got.How.Why, plain.How.Why) {
		t.Errorf("the AC-3 track was reported: because %v, want %v, as when nothing was reported", got.How.Why, plain.How.Why)
	}
	want := slices.Concat(plain.How.Why[:picture], []string{silentSound}, cost)
	if got := play("the default was reported", def); !slices.Equal(got.How.Why, want) {
		t.Errorf("the default was reported: because %v, want %v", got.How.Why, want)
	}
}

// A whole prepared rendition is told of the report of the track it carries and of no other.
func TestAPreparedRenditionIsToldOnlyOfItsOwnTracksReport(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Copper Ridge (2004).mkv": hdrWithCompatAndDub(t, "maroon", 9),
	}, withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond}), preparing)
	waitFor(t, "every in-file audio track to be prepared", func() bool {
		return deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 3
	})
	// With no worker, a Play that falls back to a live re-encode fails.
	deploy.worker.Terminate()
	deploy.wantRenditionToldOnlyOfItsOwnTrack()
}

// The rendition Play makes on demand while the viewer watches is told the same way. The worker is paced so that it
// is not whole before the last Play: each is answered by the on-demand rendition, never by a whole one or the live
// conversion.
func TestAnOnDemandRenditionIsToldOnlyOfItsOwnTracksReport(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Copper Ridge (2004).mkv": hdrWithCompatAndDub(t, "maroon", 9),
	}, withOptions(rigOptions{silence: playbacks.Silence, workerCores: 3, maxProcs: 4, sweepEvery: time.Hour, ffmpegRate: "0.25"}))
	optInOnDemand(deploy)
	deploy.wantRenditionToldOnlyOfItsOwnTrack()
	if n := deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL"); n != 0 {
		t.Errorf("%d renditions were whole before the last Play, so it was not told by the on-demand one", n)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND NOT helper AND (spec->>'Prepared')::boolean`); n == 0 {
		t.Error("no on-demand rendition was made for the Plays")
	}
}
