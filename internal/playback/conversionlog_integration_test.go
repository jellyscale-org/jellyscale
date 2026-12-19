//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

// recordsOf is every record of the message the in-process roles logged.
func (deploy *rig) recordsOf(message string) []map[string]any {
	deploy.t.Helper()
	var found []map[string]any
	for _, buf := range deploy.inProcessLogs {
		for _, line := range strings.Split(buf.String(), "\n") {
			var record map[string]any
			if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == message {
				found = append(found, record)
			}
		}
	}
	return found
}

// recordsFor is recordsOf of one playback.
func (deploy *rig) recordsFor(message, playbackID string) []map[string]any {
	var found []map[string]any
	for _, record := range deploy.recordsOf(message) {
		if record["playback"] == playbackID {
			found = append(found, record)
		}
	}
	return found
}

const (
	newConversion    = "a playback needs a new conversion"
	reusedMade       = "a playback reuses a delivery already made"
	reusedInProgress = "a playback reuses a conversion in progress"
	fallingBehind    = "a conversion is falling behind real time; its playback ends if it stays behind"
	jobQueued        = "a conversion job was queued"
	jobActive        = "transcode started"
)

// A playback that needs conversion logs why, its version, item and spec; its job
// logs queued by the stream replica and active on the worker that holds it. The
// next playback of the made film logs reuse and queues no job, and the made film
// never logs falling behind. A conversion that stops making film logs falling
// behind on the first live report it is behind on, no more while film stays
// buffered ahead of the viewer, once more after a recovery and falling behind
// afresh, and once more on the report that ends it, which comes only once the
// film made ahead is spent: a viewer with film ahead plays on.
// No record holds a credential, a link's secret, or who watched.
func TestAConversionLogsItsCauseItsJobReuseAndFallingBehind(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Made Tide (2004).mp4":   sdr360(t, "navy", 12),
		"Behind Tide (2004).mp4": sdr360(t, "teal", 120),
	}, withOptions(rigOptions{silence: playbacks.Silence, workerCores: 2, maxProcs: 4}))
	madeTitle := map[string]any{"titleId": deploy.filmID("Made Tide"), "device": mp4Browser()}

	first := deploy.playedConverted(madeTitle)
	cause := deploy.recordsFor(newConversion, first.ID)
	if len(cause) != 1 {
		t.Fatalf("%d new-conversion records of the first playback, want 1", len(cause))
	}
	why, _ := cause[0]["cause"].([]any)
	if len(why) == 0 || cause[0]["version"] != first.VersionID || cause[0]["item"] == "" || cause[0]["spec"] == "" || cause[0]["delivery"] != "new" {
		t.Errorf("new-conversion record %v, want its cause, version %s, item, spec and delivery new", cause[0], first.VersionID)
	}
	names := deploy.segmentNames(first)
	deploy.waitForSegments(first, names, len(names)-1)
	// A second job can still be running after every segment is stored; a Play
	// while it holds the worker's cores is refused instead of reusing the film.
	servertest.WaitUntil(t, "the first conversion's jobs to finish", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
	})

	queued := deploy.recordsFor(jobQueued, first.ID)
	if len(queued) == 0 || queued[0]["spec"] != cause[0]["spec"] {
		t.Fatalf("queued records %v, want the playback's job on its spec, named by its stream replica", queued)
	}
	if got := deploy.count(`SELECT count(*) FROM transcode_nodes WHERE roles = 'stream'`); got != 1 {
		t.Fatalf("%d stream replicas registered, want the one that queued the job", got)
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var registered string
	if err := conn.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE roles = 'stream'`).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if queued[0]["replica"] != registered {
		t.Errorf("queued record %v, want its replica to be the registered stream node %q", queued[0], registered)
	}
	job := queued[0]["job"]
	if _, named := queued[0]["worker"]; named {
		t.Errorf("queued record names a worker: %v", queued[0])
	}
	var holder string
	for _, record := range deploy.recordsOf(jobActive) {
		if record["job"] == job {
			holder, _ = record["worker"].(string)
		}
	}
	if holder == "" || deploy.count(`SELECT count(*) FROM transcode_nodes WHERE id = $1`, holder) != 1 {
		t.Errorf("job %v logged active on worker %q, want the worker replica that is running", job, holder)
	}

	// The made film is judged over a span past the window: its end is made, so it is never behind.
	deploy.reportedLive(first.ID, 0)
	deploy.sql(`UPDATE playbacks SET made_at = now() - interval '1 minute' WHERE id = $1::uuid`, first.ID)
	deploy.reportedLive(first.ID, 0)
	if got := deploy.recordsFor(fallingBehind, first.ID); len(got) != 0 {
		t.Errorf("a made film logged falling behind: %v", got)
	}

	again := deploy.playedConverted(madeTitle)
	if got := deploy.recordsFor(reusedMade, again.ID); len(got) != 1 || got[0]["spec"] != cause[0]["spec"] || got[0]["delivery"] != "made" {
		t.Errorf("reuse records of the second playback %v, want one on the first's spec", got)
	}
	if got := deploy.recordsFor(newConversion, again.ID); len(got) != 0 {
		t.Errorf("the second playback of a made film logged a new conversion: %v", got)
	}

	// A long film is made to its lead ahead of the viewer, then its worker goes: nothing more is made.
	behind := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Behind Tide"), "device": mp4Browser()})
	deploy.waitForSegments(behind, deploy.segmentNames(behind), 6)
	deploy.worker.Terminate()
	deploy.reportedLive(behind.ID, 0)
	// The worker may store one more piece after waitForSegments sees the sixth,
	// so the reports below take their positions from the made frontier it did
	// store, not from a literal that assumes exactly six pieces.
	made := deploy.madeMsOf(behind.ID)
	deploy.sql(`UPDATE playbacks SET made_at = now() - interval '30 seconds' WHERE id = $1::uuid`, behind.ID)
	// The first report more than the slack behind warns while the playback is
	// still live and buffered; later buffered reports behind warn nothing more.
	for _, position := range []int64{0, 2_000, 4_000} {
		deploy.stillLive(behind.ID, position)
		if got := deploy.recordsFor(fallingBehind, behind.ID); len(got) != 1 {
			t.Fatalf("%d falling-behind records after the live report at %d ms, want the first warning only: %v", len(got), position, got)
		}
	}
	// A spanned report that kept up is a recovery: falling behind afresh while
	// still buffered warns again, once.
	deploy.sql(`UPDATE playbacks SET made_ms = 0, made_at = now() - interval '30 seconds' WHERE id = $1::uuid`, behind.ID)
	deploy.reportedLive(behind.ID, 4_000)
	if got := deploy.recordsFor(fallingBehind, behind.ID); len(got) != 1 {
		t.Fatalf("%d falling-behind records on the recovering report, want still one", len(got))
	}
	deploy.sql(`UPDATE playbacks SET made_at = now() - interval '60 seconds' WHERE id = $1::uuid`, behind.ID)
	deploy.stillLive(behind.ID, 4_000)
	if got := deploy.recordsFor(fallingBehind, behind.ID); len(got) != 2 {
		t.Fatalf("%d falling-behind records after falling behind afresh, want two", len(got))
	}
	// Film made ahead keeps the playback going, however far behind the conversion
	// is: no warning is repeated while it does.
	deploy.stillLive(behind.ID, made-12_000)
	if got := deploy.recordsFor(fallingBehind, behind.ID); len(got) != 2 {
		t.Fatalf("%d falling-behind records with 12 s of film ahead, want still two", len(got))
	}
	// With the film ahead spent the next report ends the playback, and warns again.
	endAt := made - 2_000
	if got := deploy.report(deploy.credential, behind.ID, endAt); got.status != http.StatusGone {
		t.Fatalf("report at %d ms: %d %s, want the playback ended", endAt, got.status, got.body)
	}
	if got := deploy.recordsFor(fallingBehind, behind.ID); len(got) != 3 {
		t.Fatalf("%d falling-behind records when the playback ended, want the two live warnings and the ending one", len(got))
	}
	record := deploy.recordsFor(fallingBehind, behind.ID)[0]
	if record["job"] == float64(0) || record["item"] == "" || record["spec"] == "" {
		t.Errorf("falling-behind record %v, want its job, item and spec", record)
	}

	var profile, device string
	if err := conn.QueryRow(context.Background(), `SELECT profile_id::text, device_id::text FROM playbacks WHERE id = $1::uuid`, behind.ID).Scan(&profile, &device); err != nil {
		t.Fatal(err)
	}
	logs := deploy.logs()
	for what, secret := range map[string]string{"the credential": deploy.credential, "a link's secret": secretOf(t, behind.Link),
		"the viewer's profile": profile, "the viewer's device": device} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log holds %s", what)
		}
	}
}

// A playback that starts while the first playback's conversion is still in
// progress logs that it reuses that conversion, naming the work it joins: the
// first playback's spec and item. The worker is paced at real time, so a film
// of 120 s cannot be made whole between the first segment and the second Play.
func TestAPlaybackThatReusesAConversionInProgressLogsIt(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Shared Tide (2004).mp4": sdr360(t, "navy", 120),
	}, withOptions(rigOptions{silence: playbacks.Silence, workerCores: 2, maxProcs: 4, ffmpegRate: "1"}))
	request := map[string]any{"titleId": deploy.filmID("Shared Tide"), "device": mp4Browser()}

	first := deploy.playedConverted(request)
	cause := deploy.recordsFor(newConversion, first.ID)
	if len(cause) != 1 {
		t.Fatalf("%d new-conversion records of the first playback, want 1", len(cause))
	}
	deploy.waitForSegments(first, deploy.segmentNames(first), 1)

	second := deploy.playedConverted(request)
	got := deploy.recordsFor(reusedInProgress, second.ID)
	if len(got) != 1 {
		t.Fatalf("%d reuse-in-progress records of the second playback, want 1", len(got))
	}
	if got[0]["delivery"] != "in-progress" || got[0]["spec"] != cause[0]["spec"] || got[0]["item"] != cause[0]["item"] || got[0]["version"] != second.VersionID {
		t.Errorf("reuse-in-progress record %v, want delivery in-progress on the first playback's spec %v and item %v, version %s", got[0], cause[0]["spec"], cause[0]["item"], second.VersionID)
	}
	if again := deploy.recordsFor(newConversion, second.ID); len(again) != 0 {
		t.Errorf("the second playback logged a new conversion: %v", again)
	}
}

// A conversion that is behind when its first span qualifies — the viewer has
// its film ahead spent, under a piece, and production is more than the slack
// behind over that span — is warned on that very report, before the end
// lines: the warning and the ended line name the same playback, and the end
// still answers conversion-stopped with play-again. The span is aged in its
// row and the worker is gone, so the first qualifying report is the ending
// one and no earlier live report could have warned.
func TestAConversionBehindFromItsFirstReportIsWarnedBeforeItEnds(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Slow Start (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Slow Start"), "device": mp4Browser()})
	deploy.waitForSegments(playing, deploy.segmentNames(playing), 1)
	deploy.worker.Terminate()

	// The anchor report starts the span and warns nothing.
	deploy.reportedLive(playing.ID, 0)
	if got := deploy.countLog(fallingBehind); got != 0 {
		t.Fatalf("the anchor report logged falling behind %d times, want 0", got)
	}
	made := deploy.madeMsOf(playing.ID)
	streamStart := int64(0)
	if playing.StreamStartMs != nil {
		streamStart = *playing.StreamStartMs
	}
	position := streamStart + max(made-2_000, 0)
	deploy.sql(`UPDATE playbacks SET position_ms = $2, reported_position_ms = $2, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID, position)

	wantRefused(t, "report ending a conversion behind from its first span",
		deploy.report(deploy.credential, playing.ID, position), http.StatusGone, "conversion-stopped", "play-again")

	if got := deploy.countLog(fallingBehind); got != 1 {
		t.Errorf("falling-behind warnings = %d, want 1 on the ending report", got)
	}
	var warning, ended map[string]any
	warnedAt, fellAt, endedAt := -1, -1, -1
	for at, text := range strings.Split(deploy.logs(), "\n") {
		var line map[string]any
		if json.Unmarshal([]byte(text), &line) != nil {
			continue
		}
		msg, _ := line["msg"].(string)
		switch {
		case msg == fallingBehind && line["playback"] == playing.ID && warnedAt < 0:
			warnedAt, warning = at, line
		case strings.HasPrefix(msg, "a conversion fell behind real time") && fellAt < 0:
			fellAt = at
		case msg == "a playback ended mid-film" && line["playback"] == playing.ID && endedAt < 0:
			endedAt, ended = at, line
		}
	}
	if warning == nil || ended == nil {
		t.Fatalf("warning %v, ended %v, want both naming playback %s", warning, ended, playing.ID)
	}
	if !(warnedAt < fellAt && fellAt < endedAt) {
		t.Errorf("warning at log line %d, fall-behind end at %d, ended at %d, want warning before both end lines", warnedAt, fellAt, endedAt)
	}
	if warning["playback"] != playing.ID || ended["playback"] != playing.ID {
		t.Errorf("warning %v and ended %v do not name the same playback %s", warning, ended, playing.ID)
	}
	if warning["job"] == float64(0) || warning["item"] == "" || warning["spec"] == "" {
		t.Errorf("falling-behind record %v, want its job, item and spec", warning)
	}
	if ended["reason"] != "conversion-stopped" {
		t.Errorf("ended record %v, want reason conversion-stopped", ended)
	}
}

// A conversion that stops is noticed a report interval before its end, and no
// sooner: the report with 25 s made ahead answers 204 with no notice, the report
// with 13 s ahead, within an interval and a piece of the film being spent, answers
// 204 with Jellyscale-Ends-Soon: conversion-stopped, as does one 5 s further on,
// and the report 10 s on from the first notice, with 3 s ahead, ends it with
// conversion-stopped and play-again. The span is aged in its row and the worker
// is gone, so nothing more is made.
func TestAConversionFallingBehindIsNoticedAReportIntervalBeforeItEnds(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Slow Notice (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Slow Notice"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 25_000)

	deploy.reportedLive(playing.ID, position)
	position += 12_000
	for _, at := range []int64{position, position + 5_000} {
		if got := deploy.report(deploy.credential, playing.ID, at); got.status != http.StatusNoContent || endsSoon(got) != "conversion-stopped" {
			t.Fatalf("report %d ms after the first notice: %d %q %s, want 204 with Jellyscale-Ends-Soon: conversion-stopped",
				at-position, got.status, endsSoon(got), got.body)
		}
	}
	wantRefused(t, "report a report interval after the first notice",
		deploy.report(deploy.credential, playing.ID, position+playbacks.ReportEvery.Milliseconds()), http.StatusGone, "conversion-stopped", "play-again")
}

// A conversion that catches up after a notice is noticed no more: the next
// report carries no Jellyscale-Ends-Soon and does not end the playback.
// Catching up is the span's made frontier moved back in its row, as if a
// minute of film had been made over it.
func TestARecoveredConversionClearsTheNoticeAndDoesNotEnd(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Caught Up (2004).mp4": sdr360(t, "olive", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Caught Up"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 13_000)
	if got := deploy.report(deploy.credential, playing.ID, position); endsSoon(got) != "conversion-stopped" {
		t.Fatalf("report behind: %d %q %s, want a notice", got.status, endsSoon(got), got.body)
	}

	deploy.sql(`UPDATE playbacks SET made_ms = made_ms - 60000 WHERE id = $1::uuid`, playing.ID)
	deploy.reportedLive(playing.ID, position)
}

// stoppedWithAhead makes the playback's film to more than the window and an
// interval ahead, stops its conversion, starts its span with a report at 0 and
// ages the span a minute, and returns a position with aheadMs made ahead of it.
func (deploy *rig) stoppedWithAhead(playing converted, aheadMs int64) int64 {
	deploy.t.Helper()
	deploy.waitForSegments(playing, deploy.segmentNames(playing), 8)
	deploy.worker.Terminate()
	deploy.reportedLive(playing.ID, 0)
	streamStart := int64(0)
	if playing.StreamStartMs != nil {
		streamStart = *playing.StreamStartMs
	}
	position := streamStart + deploy.madeMsOf(playing.ID) - aheadMs
	if position < streamStart {
		deploy.t.Fatalf("made %d ms, want at least %d ms ahead of the start", deploy.madeMsOf(playing.ID), aheadMs)
	}
	deploy.sql(`UPDATE playbacks SET position_ms = $2, reported_position_ms = $2, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID, position)
	return position
}

// endsSoon is the end a report's answer gives notice its playback may come to.
func endsSoon(got answer) string {
	return got.header.Get("Jellyscale-Ends-Soon")
}

// stillLive reports the position and fails unless the playback is still live,
// whether or not its answer gives notice of an end.
func (deploy *rig) stillLive(playbackID string, positionMs int64) {
	deploy.t.Helper()
	if got := deploy.report(deploy.credential, playbackID, positionMs); got.status != http.StatusNoContent {
		deploy.t.Fatalf("report at %d ms: %d %s", positionMs, got.status, got.body)
	}
}

// reportedLive reports the position and fails unless the playback is still
// live and its answer gives no notice of an end.
func (deploy *rig) reportedLive(playbackID string, positionMs int64) {
	deploy.t.Helper()
	if got := deploy.report(deploy.credential, playbackID, positionMs); got.status != http.StatusNoContent || endsSoon(got) != "" {
		deploy.t.Fatalf("report at %d ms: %d %q %s", positionMs, got.status, endsSoon(got), got.body)
	}
}
