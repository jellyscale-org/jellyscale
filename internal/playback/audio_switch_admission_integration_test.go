//go:build integration

package playback_test

import (
	"fmt"
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

func dualAudioSDR360(t *testing.T, color string, seconds int) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=640x360:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=880:duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "keyint=48:log-level=error",
		"-c:a", "aac", "-disposition:a:0", "default", "-disposition:a:1", "0")
}

func dualAudioHDR360(t *testing.T, color string, seconds int) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=640x360:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=880:duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-c:a", "aac", "-disposition:a:0", "default", "-disposition:a:1", "0")
}

// A viewer who switches audio on a title that is playing is admitted on
// unchanged workers even after learned capacity figures fall below the job's
// cost, and actually receives the alternate audio stream. When real capacity
// drops (a worker leaves or starts smaller), the switch is refused honestly
// with machines-too-slow and the playing title keeps running untouched.
func TestAudioSwitchOnPlayingTitleSurvivesLearnedCapacityFallAndRefusesRealCapacityLoss(t *testing.T) {
	filmBytes := dualAudioSDR360(t, "teal", 12)
	deploy := started(t, map[string][]byte{
		"Switch Tide (2004).mkv": filmBytes,
		"Other Tide (2004).mkv":  dualAudioSDR360(t, "olive", 12),
	}, withOptions(rigOptions{workerCores: 1.0, maxProcs: 4}))
	secondWorker := deploy.anotherWorker(workerOptions{cores: 1.0, maxProcs: 4})

	titleID := deploy.filmID("Switch Tide")
	otherID := deploy.filmID("Other Tide")
	film := deploy.onlyVersion(titleID)
	var alternate string
	for _, track := range film.Tracks {
		if track.Kind == "audio" && !track.Default {
			alternate = track.ID
			break
		}
	}
	if alternate == "" {
		t.Fatalf("fixture missing alternate audio track: %+v", film.Tracks)
	}

	// 1. First Play is admitted shared across the two 1.0-core workers (cost 1.4, share 0.91 <= 1.0).
	first := deploy.playedConverted(map[string]any{
		"titleId": titleID,
		"device":  mp4Browser(),
		"startMs": 0,
	})
	firstNames := deploy.segmentNames(first)
	if got := deploy.segment(first, firstNames[1]); got.status != http.StatusOK {
		t.Fatalf("first playback segment: %d %s", got.status, got.body)
	}

	// 2. Learned capacity falls on both workers below 1.4 * 0.65 = 0.91 while
	// start_cores remains 1.0 (learned capacity fall after optimistic admission).
	deploy.sql(`UPDATE transcode_nodes SET cores = 0.8, slots = 1, class_cores = '{"live-sdr-hd": 0.8}'::jsonb WHERE roles = 'worker'`)

	// A different title on the same device is NOT a replacement and is refused machines-too-slow.
	wantRefused(t, "different title after learned capacity fell",
		deploy.play(deploy.credential, map[string]any{"titleId": otherID, "device": mp4Browser()}),
		http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

	// 3. Switching audio on the playing title while the first playback is live
	// succeeds on the unchanged workers, ends the old playback, and plays the
	// alternate audio track (880 Hz vs default 440 Hz).
	switched := deploy.playedConverted(map[string]any{
		"titleId":      titleID,
		"audioTrackId": alternate,
		"device":       mp4Browser(),
		"startMs":      4000,
	})
	if ended := deploy.end(deploy.credential, first.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end first playback: %d %s", ended.status, ended.body)
	}
	servertest.WaitUntil(t, "first playback's jobs to stop", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state IN ('queued','running')`, first.ID) == 0
	})
	if crossings := soundCrossings(t, deploy.whole(switched)); crossings < 700 {
		t.Fatalf("switched stream played the wrong tone: %d positive crossings/s, want alternate 880 Hz", crossings)
	}

	// 4. Real capacity loss: stop the second worker so only one 0.8-core
	// (start 1.0) worker remains, which cannot hold 1.4 alone.
	secondWorker.Terminate()
	servertest.WaitUntil(t, "only one worker left", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_nodes WHERE roles = 'worker'`) == 1
	})
	wantRefused(t, "audio switch after a worker died",
		deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  mp4Browser(),
			"startMs": 4000,
		}),
		http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

	// The refused switch leaves the current playback live and reporting.
	if report := deploy.report(deploy.credential, switched.ID, 4500); report.status != http.StatusNoContent {
		t.Fatalf("report on running playback after refused switch: %d %s, want 204", report.status, report.body)
	}
}

// Mid-film GPU restart pricing (2.628 -> 3.276) and a disabled GPU profile do
// not refuse an audio track switch on unchanged workers, nor does losing
// configured start_cores while the picture is still running. Once nothing is
// playing, the same loss refuses machines-too-slow honestly.
func TestAudioSwitchOnPlayingTitleSurvivesGPURestartPricingAndDisabledGPUProfile(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"GPU Tide (2004).mkv": dualAudioHDR360(t, "navy", 16),
	}, withOptions(rigOptions{workerCores: 3.0, maxProcs: 4}))

	titleID := deploy.filmID("GPU Tide")
	film := deploy.onlyVersion(titleID)
	var alternate, defaultAudio string
	for _, track := range film.Tracks {
		if track.Kind == "audio" {
			if track.Default {
				defaultAudio = track.ID
			} else {
				alternate = track.ID
			}
		}
	}
	if defaultAudio == "" || alternate == "" {
		t.Fatalf("fixture missing audio tracks: %+v", film.Tracks)
	}
	// Price the 10-bit HEVC PQ film as 4K (cost 3.6 CPU, 2.628 GPU from start,
	// 3.276 GPU mid-film restart) and advertise hevc10 on the 3.0-core worker.
	deploy.sql(`UPDATE readings SET tracks = jsonb_set(
			jsonb_set(tracks, '{picture,height}', '2160'),
			'{picture,width}', '3840')
		WHERE id = $1::uuid`, film.ID)
	deploy.sql(`UPDATE transcode_nodes SET gpu_decode_profiles = ARRAY['hevc10'] WHERE roles = 'worker'`)

	// 1. Initial Play at startMs=0 is admitted at GPUCost 2.628 <= 3.0.
	first := deploy.playedConverted(map[string]any{
		"titleId": titleID,
		"device":  mp4Browser(),
		"startMs": 0,
	})

	// 2. Mid-film audio switch (startMs=8000 -> Start=2 != 0, RestartGPUCost
	// 3.276 > 3.0) is admitted on the unchanged GPU worker.
	second := deploy.playedConverted(map[string]any{
		"titleId":      titleID,
		"audioTrackId": alternate,
		"device":       mp4Browser(),
		"startMs":      8000,
	})
	if ended := deploy.end(deploy.credential, first.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end first playback: %d %s", ended.status, ended.body)
	}

	// 3. A failed GPU-decoded job disables hevc10 on the worker (CPU cost 3.6 > 3.0).
	// Switching audio back on the playing title still succeeds.
	deploy.sql(`UPDATE transcode_nodes SET gpu_decode_profiles = '{}' WHERE roles = 'worker'`)
	third := deploy.playedConverted(map[string]any{
		"titleId":      titleID,
		"audioTrackId": defaultAudio,
		"device":       mp4Browser(),
		"startMs":      12000,
	})
	if ended := deploy.end(deploy.credential, second.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end second playback: %d %s", ended.status, ended.body)
	}

	// 4. The worker's start_cores drops to 2.0 under the live playback: a switch
	// shares the running picture and asks only for its sound, so it is admitted.
	deploy.sql(`UPDATE transcode_nodes SET start_cores = 2.0, cores = 2.0, slots = 2 WHERE roles = 'worker'`)
	fourth := deploy.playedConverted(map[string]any{
		"titleId":      titleID,
		"audioTrackId": alternate,
		"device":       mp4Browser(),
		"startMs":      12000,
	})
	if report := deploy.report(deploy.credential, third.ID, 12500); report.status != http.StatusNoContent {
		t.Fatalf("report on third playback after the switch: %d %s, want 204", report.status, report.body)
	}
	if ended := deploy.end(deploy.credential, fourth.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end fourth playback: %d %s", ended.status, ended.body)
	}

	// 5. After ending the playback (no longer playing), a fresh Play on the
	// disabled-GPU 3.0-core worker steps down from 1080p SDR (3.6) to live
	// 720p SDR (2.8), while a 2.0-core worker refuses machines-too-slow honestly.
	deploy.sql(`UPDATE transcode_nodes SET start_cores = 3.0, cores = 3.0, slots = 3 WHERE roles = 'worker'`)
	if ended := deploy.end(deploy.credential, third.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end third playback: %d %s", ended.status, ended.body)
	}
	var stepDown deliveryPlay
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID,
		"device":  mp4Browser(),
		"startMs": 0,
	}), http.StatusCreated, &stepDown)
	if stepDown.RenditionID != "re-encoded-1280x720" {
		t.Fatalf("fresh Play on disabled-GPU 3.0-core worker: renditionId=%q, want re-encoded-1280x720", stepDown.RenditionID)
	}
	if ended := deploy.end(deploy.credential, stepDown.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end step-down playback: %d %s", ended.status, ended.body)
	}
	deploy.sql(`UPDATE transcode_nodes SET start_cores = 2.0, cores = 2.0, slots = 2 WHERE roles = 'worker'`)
	wantRefused(t, "fresh Play after ending on disabled-GPU 2.0-core worker",
		deploy.play(deploy.credential, map[string]any{
			"titleId": titleID,
			"device":  mp4Browser(),
			"startMs": 0,
		}),
		http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
}
