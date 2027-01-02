//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"jellyscale/internal/metrics"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

const (
	fellBehindEnded = "a conversion fell behind real time and its playback ended"
	askHeldLate     = "a segment ask was held more than 4 s after the report that warned of a fall behind"
)

// Two workers each paced at 0.8x real time make a film that a player taking it
// as fast as it is answered catches up with: it comes to the piece not made yet
// and its ask for it is held there. The stream replica that holds the ask says
// so in Postgres and the api reads it with each report. A report made before
// any ask was held says none was; the reports made while the player waits say
// one was. The warning and the end carry that on their log lines beside the film
// ahead, and every judged report is counted on the api's /metrics by the film
// ahead it found and whether an ask was held. An ask held more than 4 s after
// the report that warned, though the player's asks end at the 7 s hold and are
// asked again, and though a report repeating the warning comes between, is
// counted once, by the stream replica, and logged. The warning is answered 204
// and the end 410 conversion-stopped as ever: measuring changes neither.
func TestAHeldAskIsMeasuredAgainstTheReportsThatWarnAndEnd(t *testing.T) {
	deploy := started(t, map[string][]byte{"Held Tide (2004).mp4": hdr360(t, "navy", 80)},
		withMetrics(),
		withOptions(rigOptions{workerCores: 1.65, ffmpegRate: "0.8", segmentHold: playbacks.Hold}))
	deploy.anotherWorker(workerOptions{cores: 1.65, ffmpegRate: "0.8"})
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Held Tide"), "device": mp4Browser()})
	streamStart := *playing.StreamStartMs
	heldLateBefore := heldLate(t)

	// No ask has been held yet.
	deploy.reportedLive(playing.ID, streamStart)

	// The player is given the init piece and eight of film, then waits for the
	// ninth as the workers go on making it.
	taking := deploy.startPlayer(playing, deploy.segmentNames(playing))
	servertest.WaitUntil(t, "the player to be given the init piece and eight of film", func() bool {
		select {
		case err := <-taking.failed:
			t.Fatalf("the player: %v", err)
		default:
		}
		return taking.pieces.Load() >= 9
	})

	// Neither worker makes any more, so the player's ask is held until the check
	// lets them go. What was noted before they stopped is forgotten, as is the
	// span the first report anchored: the next report anchors it afresh.
	resume := deploy.stopMaking()
	deploy.sql(`UPDATE playbacks SET held_at = NULL, made_ms = NULL, made_at = NULL WHERE id = $1::uuid`, playing.ID)
	servertest.WaitUntil(t, "an ask held after the workers stopped", func() bool {
		return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND held_at IS NOT NULL`, playing.ID) == 1
	})
	deploy.reportedLive(playing.ID, streamStart)

	// The span is aged as the wait between a player's reports would, after an
	// ask was noted held since the report that anchored it. Film is made ahead,
	// so the report warns and the playback goes on.
	servertest.WaitUntil(t, "an ask held after the anchoring report", func() bool { return deploy.heldSinceReport(playing.ID) })
	deploy.sql(`UPDATE playbacks SET made_at = now() - interval '30 seconds' WHERE id = $1::uuid`, playing.ID)
	if got := deploy.report(deploy.credential, playing.ID, streamStart); got.status != http.StatusNoContent {
		t.Fatalf("the warning report: %d %s, want 204", got.status, got.body)
	}
	// The stall goes on, so the next report finds the warning given and warns no
	// more. It must not forget the warning, which asks still to be held are late after.
	if got := deploy.report(deploy.credential, playing.ID, streamStart); got.status != http.StatusNoContent {
		t.Fatalf("the report repeating the warning: %d %s, want 204", got.status, got.body)
	}

	// An ask is held more than 4 s after the warning, in one of the player's asks
	// that the 7 s hold ends and the player asks again: the stream replica counts
	// it, once, and logs it.
	servertest.WaitUntil(t, "an ask counted as held more than 4 s after the warning", func() bool {
		return heldLate(t) > heldLateBefore && len(deploy.recordsFor(askHeldLate, playing.ID)) > 0
	})

	// Under a piece is made ahead of the viewer after a minute with nothing
	// made: the report that finds it so leaves the playback live, the player's ask
	// is held again after it, and the next report ends the playback.
	end := streamStart + deploy.madeMsOf(playing.ID) - 2_000
	deploy.sql(`UPDATE playbacks SET position_ms = $2, reported_position_ms = $2, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID, end)
	deploy.stillLive(playing.ID, end)
	servertest.WaitUntil(t, "an ask held after the report that found the film spent", func() bool { return deploy.heldSinceReport(playing.ID) })
	deploy.ageSpan(playing.ID)
	wantRefused(t, "the report that ends the playback", deploy.report(deploy.credential, playing.ID, end),
		http.StatusGone, "conversion-stopped", "play-again")
	resume()
	servertest.WaitUntil(t, "the ended playback's jobs to finish stopping", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
	})

	servertest.WaitUntil(t, "the api's warnings and end in its log", func() bool {
		return len(deploy.records(fallingBehind)) == 2 && len(deploy.records(fellBehindEnded)) == 1
	})
	warnings, ended := deploy.records(fallingBehind), deploy.records(fellBehindEnded)[0]
	for what, line := range map[string]map[string]any{"warning": warnings[0], "ending warning": warnings[1], "end": ended} {
		if line["held"] != true {
			t.Errorf("the %s line %v, want held true: an ask was held when it was made", what, line)
		}
	}
	if ahead, _ := warnings[0]["film_ahead_s"].(float64); ahead < 4 {
		t.Errorf("the warning line %v, want a piece or more of film ahead", warnings[0])
	}
	for what, line := range map[string]map[string]any{"ending warning": warnings[1], "end": ended} {
		if ahead, _ := line["film_ahead_s"].(float64); ahead != 2 {
			t.Errorf("the %s line %v, want 2 s of film ahead", what, line)
		}
	}

	late := deploy.recordsFor(askHeldLate, playing.ID)
	if len(late) != 1 {
		t.Errorf("late-hold records %v, want one", late)
	} else if held, _ := late[0]["held_s"].(float64); held <= 4 {
		t.Errorf("the late-hold record %v, want an ask held more than 4 s", late[0])
	}
	if got := heldLate(t) - heldLateBefore; got != 1 {
		t.Errorf("asks counted held more than 4 s after a warning: %v, want 1", got)
	}

	// Every judged report is counted: the first with no ask held, the anchoring
	// report with one, the report repeating the warning (whether an ask was held
	// in the instant between it and the warning is not fixed), the report that
	// found the film spent, the warning and the end.
	body := deploy.apiMetrics()
	count := func(event, held string) float64 {
		return series(t, body, fmt.Sprintf(`jellyscale_playback_report_film_ahead_seconds_count{event=%q,held=%q}`, event, held))
	}
	if notHeld, held := count("ok", "false"), count("ok", "true"); notHeld < 1 || held < 1 || notHeld+held != 4 {
		t.Errorf("reports that brought nothing: %v with no ask held and %v with one, want four, at least one of each", notHeld, held)
	}
	for _, event := range []string{"warned", "ended"} {
		if notHeld, held := count(event, "false"), count(event, "true"); notHeld != 0 || held != 1 {
			t.Errorf("reports that brought %s: %v with no ask held and %v with one, want one, with one", event, notHeld, held)
		}
	}
	warned := series(t, body, `jellyscale_playback_report_film_ahead_seconds_sum{event="warned",held="true"}`)
	ending := series(t, body, `jellyscale_playback_report_film_ahead_seconds_sum{event="ended",held="true"}`)
	if warned < 4 || ending != 2 {
		t.Errorf("the film ahead summed %v s over the warning and %v s over the end, want at least 4 and 2", warned, ending)
	}
}

// An ask for a copy of the film's own picture that waits is noted nowhere: no
// report judges a copy, so a note would only write to the playback's row for
// nothing. A copy reads its film at five times its speed and this film has a
// keyframe every 12 s, so its first piece takes 2.3 s at least to be made, longer
// than the second after which an ask counts as held.
func TestAnAskThatWaitsForACopyIsNotNotedAsHeld(t *testing.T) {
	film := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=maroon:size=320x180:rate=24:duration=30",
		"-f", "lavfi", "-i", "sine=duration=30", "-ac", "6", "-c:a", "ac3",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "288", "-keyint_min", "288", "-sc_threshold", "0")
	deploy := started(t, map[string][]byte{"Slow Tide (2004).mkv": film})
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Slow Tide"), "device": mp4Browser()})
	if got := deploy.segment(playing, deploy.segmentNames(playing)[1]); got.status != http.StatusOK {
		t.Fatalf("the first piece: %d %s", got.status, got.body)
	}
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND held_at IS NOT NULL`, playing.ID); got != 0 {
		t.Error("an ask for a copy that waited for its piece left a time on its playback, want none")
	}
}

// withMetrics has the api and the stream serve /metrics, as an operator's scraper reads them.
func withMetrics() rigOption {
	return func(deploy *rig) {
		deploy.lines = append(deploy.lines, "metricsListen = 127.0.0.1:0")
	}
}

var servingMetrics = regexp.MustCompile(`"msg":"serving metrics","addr":"([^"]+)"`)

// apiMetrics is what the api's /metrics serves now. The api is the rig's first subprocess.
func (deploy *rig) apiMetrics() string {
	deploy.t.Helper()
	return deploy.metricsOf(0)
}

// streamMetrics is the same of the stream, which ends a playback for what its
// link found. It is the rig's second subprocess.
func (deploy *rig) streamMetrics() string {
	deploy.t.Helper()
	return deploy.metricsOf(1)
}

func (deploy *rig) metricsOf(process int) string {
	deploy.t.Helper()
	var line []string
	servertest.WaitUntil(deploy.t, "a role's metrics address", func() bool {
		line = servingMetrics.FindStringSubmatch(deploy.outputs[process].String())
		return line != nil
	})
	got := servertest.Get(deploy.t, "http://"+line[1], "/metrics")
	if got.Status != http.StatusOK {
		deploy.t.Fatalf("GET /metrics: %d %s", got.Status, got.Body)
	}
	return string(got.Body)
}

// heldLate is the count of asks held more than 4 s after the report that warned,
// as the roles running in this process serve it.
func heldLate(t *testing.T) float64 {
	t.Helper()
	recorder := httptest.NewRecorder()
	metrics.Handler(playbacks.Collectors(nil, playbacks.Silence)...).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return series(t, recorder.Body.String(), "jellyscale_playback_held_after_warning_total")
}

// series is the value of one series of a /metrics body, 0 while it has none.
func series(t *testing.T, body, name string) float64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if value, ok := strings.CutPrefix(line, name+" "); ok {
			got, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatalf("%s reads %q: %v", name, value, err)
			}
			return got
		}
	}
	return 0
}

// heldSinceReport is whether an ask was noted held since the playback's last report.
func (deploy *rig) heldSinceReport(playbackID string) bool {
	deploy.t.Helper()
	return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND held_at > reported_at`, playbackID) == 1
}

// stopMaking stops every ffmpeg the workers run, so no more of the film is made,
// and returns what lets them go. The check lets them go as it ends too.
func (deploy *rig) stopMaking() (resume func()) {
	deploy.t.Helper()
	pids := childFFmpegPIDs(deploy.worker.PID())
	if len(pids) == 0 {
		deploy.t.Fatal("no ffmpeg is running to stop")
	}
	signal := func(sig syscall.Signal) {
		for _, pid := range pids {
			_ = syscall.Kill(pid, sig)
		}
	}
	signal(syscall.SIGSTOP)
	resume = func() { signal(syscall.SIGCONT) }
	deploy.t.Cleanup(resume)
	return resume
}

// records is every record of the message that any role wrote, in the order written.
func (deploy *rig) records(message string) []map[string]any {
	deploy.t.Helper()
	var found []map[string]any
	for _, text := range strings.Split(deploy.logs(), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(text), &record) == nil && record["msg"] == message {
			found = append(found, record)
		}
	}
	return found
}

// player takes a stream as fast as it is answered, as an app that buffers ahead
// of its playhead does, so it comes to the film not made yet and waits there.
type player struct {
	pieces atomic.Int32
	failed chan error
}

func (deploy *rig) startPlayer(playing converted, names []string) *player {
	deploy.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	taking := &player{failed: make(chan error, 1)}
	finished := make(chan struct{})
	deploy.t.Cleanup(func() {
		stop()
		<-finished
	})
	// A player takes the sound beside the picture, and no film is made ahead until it does.
	sound := deploy.defaultSound(playing)
	go func() {
		defer close(finished)
		for i, name := range names {
			asked := []string{name}
			if i < len(sound) {
				asked = append(asked, sound[i])
			}
			for _, piece := range asked {
				if err := take(ctx, deploy.base+playing.in(piece)); err != nil {
					if ctx.Err() == nil {
						taking.failed <- err
					}
					return
				}
			}
			taking.pieces.Add(1)
		}
	}()
	return taking
}

// take asks for one piece and reads it whole. A piece answered unavailable is
// asked for again after the seconds the answer says to wait, as a player does.
func take(ctx context.Context, address string) error {
	for {
		wait, err := takeOnce(ctx, address)
		if err != nil || wait == 0 {
			return err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// takeOnce asks once, and says how long to wait before asking again when the
// answer is unavailable.
func takeOnce(ctx context.Context, address string) (wait time.Duration, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, err
	}
	response, err := appClient.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return 0, err
	}
	switch response.StatusCode {
	case http.StatusOK:
		return 0, nil
	case http.StatusServiceUnavailable:
		seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return time.Duration(max(1, seconds)) * time.Second, nil
	}
	return 0, fmt.Errorf("%s answered %d", address, response.StatusCode)
}
