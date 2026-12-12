//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A copy whose job fails for a reason that is not its film's (here the film
// was moved away while it played) ends its playback; Play then says the
// server can't convert now, and once the film is back and the failure memory
// has expired, tries again. The film is never refused as one the device
// can't play.
func TestACopyThatFailsForAReasonNotItsFilmsIsTriedAgain(t *testing.T) {
	const key = "Loud Tide (2004).mkv"
	deploy := started(t, map[string][]byte{key: surround(t, ".mkv", "maroon", 6)})
	titleID := deploy.filmID("Loud Tide")
	versionID := deploy.onlyVersion(titleID).ID
	request := map[string]any{"titleId": titleID, "device": mp4Browser()}
	playing := deploy.playedConverted(request)
	film := filepath.Join(deploy.films, key)
	away := filepath.Join(t.TempDir(), "away.mkv")
	if err := os.Rename(film, away); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "a segment of a film moved away", deploy.segment(playing, "p/init.mp4"), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	deploy.wantFix(deploy.wantLogged("a playback ended mid-film", map[string]any{
		"playback": playing.ID, "title": titleID, "version": versionID, "reason": "conversion-stopped"}))
	wantRefused(t, "Play again", deploy.play(deploy.credential, request), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
	deploy.wantFix(deploy.wantLogged("a Play was refused", map[string]any{"title": titleID, "version": versionID, "reason": "cannot-convert-now"}))

	if err := os.Rename(away, film); err != nil {
		t.Fatal(err)
	}
	// Age the failed job past the engine's 30 s failure memory, so Play
	// tries again without waiting on the runner's clock.
	deploy.sql(`UPDATE transcode_jobs SET ended_at = now() - interval '1 minute' WHERE state = 'failed'`)
	again := deploy.playedConverted(request)
	if got := deploy.segment(again, "p/init.mp4"); got.status != http.StatusOK {
		t.Errorf("a segment once the film is back: %d %s", got.status, got.body)
	}
}

// A converted film is made no further ahead of its viewer than the job's lead:
// the job stops and waits, and the rest of the film is not made.
func TestAConvertedFilmIsMadeOnlyItsLeadAheadOfTheViewer(t *testing.T) {
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)})
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "startMs": 0, "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	servertest.WaitUntil(t, "the job to wait at its lead or to finish the film", func() bool {
		states := ffmpegStates(t, deploy.worker)
		return (len(states) == 1 && states[0] == "T") || deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'done'`) > 0
	})
	if done := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'done'`); done > 0 {
		t.Errorf("the job made the whole film for a viewer at its first segment")
	}
}

// A conversion is offered only with room for where the playback starts: a job
// of the same film far from that start is no room for it, and another
// playback's job on the same device is not about to free its room.
// Seam: the worker counts 0.06 cores, room for one copy.
func TestAPlayIsOfferedAConversionOnlyWithRoomForItsOwnStart(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Long Tide (2004).mkv":  surround(t, ".mkv", "maroon", 150),
		"Other Tide (2004).mkv": surround(t, ".mkv", "teal", 6),
	}, withOptions(rigOptions{workerCores: 0.06}))
	longID := deploy.filmID("Long Tide")
	playing := deploy.playedConverted(map[string]any{"titleId": longID, "startMs": 0, "device": mp4Browser()})
	if got := deploy.segment(playing, deploy.segmentNames(playing)[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	second := deploy.signInSecondPerson()
	atTheEnd := deploy.play(second, map[string]any{"titleId": longID, "startMs": 140000, "device": mp4Browser()})
	wantRefused(t, "the same film far from the running job", atTheEnd, http.StatusServiceUnavailable, "machines-busy", "retry")
	deploy.wantFix(deploy.wantLogged("a Play was refused", map[string]any{
		"title": longID, "version": deploy.onlyVersion(longID).ID, "reason": "machines-busy", "cause": "every worker is busy"}))
	sameDevice := deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID("Other Tide"), "device": mp4Browser()})
	wantRefused(t, "another film on the same device", sameDevice, http.StatusServiceUnavailable, "machines-busy", "retry")
}

// Firefox plays out of step an MP4 whose picture starts after its sound, also
// one in a codec that has no keyframe index (VP9): it is never sent as it is.
// And a stream that converts nothing a device can name says so with an empty
// list of reasons, never null. The late picture needs -fps_mode vfr on ffmpeg
// 6.1, which otherwise starts it with the sound.
func TestFirefoxIsNeverSentALatePictureAsItIsAndAConversionWithNoReasonSaysNone(t *testing.T) {
	latePicture := made(t, ".mp4", "-f", "lavfi", "-i", "sine=duration=4",
		"-itsoffset", "0.5", "-f", "lavfi", "-i", "color=c=purple:size=320x180:rate=24:duration=3",
		"-map", "1:v", "-map", "0:a", "-fps_mode", "vfr", "-c:v", "libvpx-vp9", "-deadline", "realtime", "-c:a", "aac")
	deploy := started(t, map[string][]byte{
		"Slow Tide (2004).mp4": latePicture,
		"Loud Tide (2004).mkv": stereo(t, ".mkv", "maroon", 6),
	})
	vp9 := with(phone(), "video", append(phone()["video"].([]map[string]any), map[string]any{
		"codec": "vp9", "profiles": []string{"profile-0"}, "maxLevel": 62, "maxWidth": 3840, "maxHeight": 2160,
		"maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{}}))
	const firefox = "Mozilla/5.0 (X11; Linux x86_64; rv:159.0) Gecko/20100101 Firefox/159.0"
	wantRefused(t, "a VP9 MP4 whose picture starts late, in Firefox", deploy.playAs(firefox, map[string]any{"titleId": deploy.filmID("Slow Tide"), "device": vp9}),
		http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	deploy.wantLogged("a Play was refused", map[string]any{"title": deploy.filmID("Slow Tide"), "reason": "device-cannot-play"})

	// It takes this picture only over HLS, and plays Matroska and AAC.
	statement := with(phone(), "delivery", []string{"file", "hls"})
	statement["video"] = phone()["video"].([]map[string]any)[1:]
	statement["hls"] = map[string]any{"video": phone()["video"]}
	var got struct {
		How struct {
			Why []string `json:"why"`
		} `json:"how"`
		Delivery string `json:"delivery"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID("Loud Tide"), "device": statement}), http.StatusCreated, &got)
	if got.Delivery != "hls" || got.How.Why == nil || len(got.How.Why) != 0 {
		t.Errorf("a stream that converts nothing a device can name: delivery %s, why %#v, want hls and []", got.Delivery, got.How.Why)
	}
}
