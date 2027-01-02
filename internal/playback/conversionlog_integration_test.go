//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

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
// No record holds a credential, a link's secret, or the viewer's profile.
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
	if device := deploy.text(`SELECT device_id::text FROM playbacks WHERE id = $1::uuid`, first.ID); cause[0]["device"] != device || cause[0]["app"] != "android-mobile" {
		t.Errorf("new-conversion record %v, want device %s of the android-mobile app", cause[0], device)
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
	// The first report that finds two pieces lost warns while the playback is
	// still live and buffered; later buffered reports behind warn nothing more.
	for _, position := range []int64{0, 2_000, 4_000} {
		deploy.stillLive(behind.ID, position)
		if got := deploy.recordsFor(fallingBehind, behind.ID); len(got) != 1 {
			t.Fatalf("%d falling-behind records after the live report at %d ms, want the first warning only: %v", len(got), position, got)
		}
	}
	// A spanned report that kept up is a recovery: falling behind afresh while
	// still buffered warns again, once.
	deploy.sql(`UPDATE playbacks SET made_ms = $2, made_at = now() - interval '30 seconds' WHERE id = $1::uuid`, behind.ID, made-30_000)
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
	// The report that finds the film ahead spent leaves the playback live and warns
	// nothing more; the next, with nothing made since, ends it and warns again.
	endAt := made - 2_000
	deploy.stillLive(behind.ID, endAt)
	if got := deploy.recordsFor(fallingBehind, behind.ID); len(got) != 2 {
		t.Fatalf("%d falling-behind records on the report that found the film spent, want still two", len(got))
	}
	deploy.ageSpan(behind.ID)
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

	var profile string
	if err := conn.QueryRow(context.Background(), `SELECT profile_id::text FROM playbacks WHERE id = $1::uuid`, behind.ID).Scan(&profile); err != nil {
		t.Fatal(err)
	}
	logs := deploy.logs()
	for what, secret := range map[string]string{"the credential": deploy.credential, "a link's secret": secretOf(t, behind.Link),
		"the viewer's profile": profile} {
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
// behind over that span — is warned on the report that finds the film spent,
// which leaves the playback live, and again on the report that ends it, before
// the end lines: the warnings and the ended line name the same playback, and the
// end still answers conversion-stopped with play-again. The span is aged in its
// row and the worker is gone, so no earlier live report could have warned.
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

	// The first report to qualify finds the film spent: it warns, and the playback goes on.
	deploy.stillLive(playing.ID, position)
	if got := deploy.countLog(fallingBehind); got != 1 {
		t.Fatalf("falling-behind warnings = %d, want 1 on the report that found the film spent", got)
	}
	deploy.ageSpan(playing.ID)
	wantRefused(t, "report ending a conversion behind from its first span",
		deploy.report(deploy.credential, playing.ID, position), http.StatusGone, "conversion-stopped", "play-again")

	if got := deploy.countLog(fallingBehind); got != 2 {
		t.Errorf("falling-behind warnings = %d, want 2: the report that found the film spent and the ending one", got)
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

// A conversion that stops is noticed from the first report that judges its span,
// while film is still ahead of the viewer, and its playback ends only once that
// film is spent. The report with 25 s made ahead, over a span that lost a minute,
// answers 204 with Jellyscale-Ends-Soon: conversion-stopped, logs a warning and
// counts the report as warned, with the 25 s it found ahead. The reports after
// it, with 13 s, 8 s and 3 s ahead, answer 204 with the notice still and warn no
// more. The report a report interval after the one that found the film spent,
// with nothing more made, ends it with conversion-stopped and play-again, and
// warns once more. The span is aged in its row and the worker is gone, so nothing
// more is made.
func TestAConversionFallingBehindIsNoticedWhileFilmIsStillAhead(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Slow Notice (2004).mp4": sdr360(t, "plum", 120),
	}, withMetrics(), withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Slow Notice"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 25_000)

	spent := position + 22_000
	for _, at := range []int64{position, position + 12_000, position + 17_000, spent} {
		if got := deploy.report(deploy.credential, playing.ID, at); got.status != http.StatusNoContent || endsSoon(got) != "conversion-stopped" {
			t.Fatalf("report %d ms after the first: %d %q %s, want 204 with Jellyscale-Ends-Soon: conversion-stopped",
				at-position, got.status, endsSoon(got), got.body)
		}
	}
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL
			AND behind_warned_at IS NOT NULL AND behind_flagged_at IS NOT NULL`, playing.ID); got != 1 {
		t.Errorf("the noticed playback is not live and marked as warned")
	}
	deploy.ageSpan(playing.ID)
	wantRefused(t, "report a report interval after the film was found spent",
		deploy.report(deploy.credential, playing.ID, spent), http.StatusGone, "conversion-stopped", "play-again")

	// The warnings come in the api's log in the order they were made, so none that
	// an earlier report made is missing once the ending report's is.
	servertest.WaitUntil(t, "the ending report's warning in the api's log", func() bool { return deploy.countLog(fallingBehind) >= 2 })
	if got := deploy.countLog(fallingBehind); got != 2 {
		t.Errorf("falling-behind warnings = %d, want 2: the first noticed report and the ending one", got)
	}
	body := deploy.apiMetrics()
	for name, want := range map[string]float64{
		`jellyscale_playback_report_film_ahead_seconds_count{event="warned",held="false"}`: 1,
		`jellyscale_playback_report_film_ahead_seconds_sum{event="warned",held="false"}`:   25,
		`jellyscale_playback_report_film_ahead_seconds_count{event="ended",held="false"}`:  1,
	} {
		if got := series(t, body, name); got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
}

// A conversion that catches up after a notice is noticed no more: the next
// report carries no Jellyscale-Ends-Soon, does not end the playback and leaves
// no warning mark, so it warns afresh the next time it falls behind. Catching
// up is the span's made frontier moved back in its row, as if a minute of film
// had been made over it.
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
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL
			AND behind_warned_at IS NULL AND behind_flagged_at IS NULL`, playing.ID); got != 1 {
		t.Error("the recovering report left the playback ended or marked as warned")
	}
}

// A report that finds a conversion two pieces short of real time warns, unless
// film is stored just past its made frontier, as the other worker of a shared pair
// leaves it: the frontier steps over that film where its own reaches it, so such a
// report with film made ahead warns only once the conversion is over the slack an
// end takes behind. The
// worker is gone and the span is aged in its row to a minute with 50 s of film made
// over it, so a report finds it 10 s short, and 14 s short with 46 s made. The
// other worker's film is a row of a helper that made two pieces, two segments past
// the made frontier.
func TestAConversionWhoseMadeFrontierWillStepIsWarnedOnlyOverTheSlack(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Stepped Tide (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Stepped Tide"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 25_000)
	made := deploy.madeMsOf(playing.ID)
	// shortBy ages the span in the row to a minute old with the film it made, so a
	// report finds the conversion shortBy behind real time, with no warning marked.
	shortBy := func(ms int64) {
		deploy.t.Helper()
		deploy.sql(`UPDATE playbacks SET made_ms = $2, made_at = now() - interval '1 minute',
			recovery_ms = NULL, recovery_at = NULL, spent_ms = NULL, spent_at = NULL,
			behind_warned_at = NULL, behind_flagged_at = NULL WHERE id = $1::uuid`, playing.ID, made-(60_000-ms))
	}
	notice := func(what string) string {
		deploy.t.Helper()
		got := deploy.report(deploy.credential, playing.ID, position)
		if got.status != http.StatusNoContent {
			deploy.t.Fatalf("%s: %d %s", what, got.status, got.body)
		}
		return endsSoon(got)
	}

	deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, state, ended_at, output_version, generation)
		SELECT spec_hash, spec, 'pair', next_segment + 2, next_segment + 4, true, 'done', now(), output_version, generation FROM transcode_jobs ORDER BY id LIMIT 1`)
	shortBy(10_000)
	if got := notice("report 10 s short with film stored past the made frontier"); got != "" {
		t.Fatalf("report 10 s short with film stored past the made frontier: Jellyscale-Ends-Soon %q, want none", got)
	}
	shortBy(14_000)
	if got := notice("report 14 s short with film stored past the made frontier"); got != "conversion-stopped" {
		t.Fatalf("report 14 s short with film stored past the made frontier: Jellyscale-Ends-Soon %q, want conversion-stopped", got)
	}

	deploy.sql(`DELETE FROM transcode_jobs WHERE owner = 'pair'`)
	shortBy(10_000)
	if got := notice("report 10 s short with no film stored past the made frontier"); got != "conversion-stopped" {
		t.Fatalf("report 10 s short with no film stored past the made frontier: Jellyscale-Ends-Soon %q, want conversion-stopped", got)
	}
	if got := deploy.countLog(fallingBehind); got != 2 {
		t.Errorf("falling-behind warnings = %d, want 2: the stepped report over the slack and the one with no film past the frontier", got)
	}
}

// A viewer who pauses or seeks is not warned that a conversion cannot keep up, and a
// warning that stood is forgotten. A paused report, and one that finds the viewer
// moved by more than the window, judges no span: it starts the span afresh at the
// frontier made, so the next report of it is judged only once it is as old as the
// window. A viewer who seeks back within the window to film nobody made, so that
// the frontier found is below where the span began, starts it afresh too. A viewer
// who seeks by less than the window, within the film made, is warned of nothing by
// a conversion that kept up. The worker is gone and the span is aged in its row, so
// a report that judges it finds a minute with nothing made: the report that plays
// on warns, which shows the others are not warned for lack of anything to warn of.
func TestAViewerWhoPausesOrSeeksIsNotWarnedOfAStalledConversion(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Paused Tide (2004).mp4": sdr360(t, "teal", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Paused Tide"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 25_000)
	made := deploy.madeMsOf(playing.ID)
	// span puts the span in the row as one that began a minute ago, with the film made over it.
	span := func(madeSince int64) {
		deploy.t.Helper()
		deploy.sql(`UPDATE playbacks SET made_ms = $2, made_at = now() - interval '1 minute',
			recovery_ms = NULL, recovery_at = NULL, spent_ms = NULL, spent_at = NULL WHERE id = $1::uuid`, playing.ID, madeSince)
	}
	marked := func() int {
		return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL
			AND behind_warned_at IS NOT NULL AND behind_flagged_at IS NOT NULL`, playing.ID)
	}
	notNoticed := func(what string, got answer) {
		deploy.t.Helper()
		if got.status != http.StatusNoContent || endsSoon(got) != "" {
			deploy.t.Fatalf("%s: %d %q %s, want 204 with no notice", what, got.status, endsSoon(got), got.body)
		}
	}

	notNoticed("paused report over a stalled span", deploy.reportPaused(deploy.credential, playing.ID, position, true))
	span(made)
	if got := deploy.report(deploy.credential, playing.ID, position); got.status != http.StatusNoContent || endsSoon(got) != "conversion-stopped" {
		t.Fatalf("report that plays on over the stalled span: %d %q %s, want 204 with Jellyscale-Ends-Soon: conversion-stopped",
			got.status, endsSoon(got), got.body)
	}
	if marked() != 1 {
		t.Fatal("the warning report left no mark")
	}
	notNoticed("paused report after the warning", deploy.reportPaused(deploy.credential, playing.ID, position, true))
	if marked() != 0 {
		t.Error("the paused report left the warning marked")
	}

	span(made - 60_000)
	notNoticed("report that seeks 15 s on within the film made, over a span that kept up", deploy.report(deploy.credential, playing.ID, position+15_000))
	// A seek back within the window to film nobody made finds a frontier below where the span began.
	span(made + 8_000)
	notNoticed("report whose made frontier is below where the span began", deploy.report(deploy.credential, playing.ID, position+15_000))
	span(made)
	notNoticed("report that seeks 30 s on over a stalled span", deploy.report(deploy.credential, playing.ID, position+45_000))
	if got := deploy.countLog(fallingBehind); got != 1 {
		t.Errorf("falling-behind warnings = %d, want 1: the report that played on", got)
	}
}

// A conversion that kept up over a whole recovery window is forgiven what it lost
// before: the span its row keeps starts again where that window began, with the
// window's end beside it, the spent checkpoint and the warning mark are cleared,
// and the playback goes on with no notice. The window is moved back in its row,
// as if a minute of film had been made over a minute.
func TestAConversionThatKeptUpOverARecoveryWindowIsForgiven(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Forgiven Tide (2004).mp4": sdr360(t, "olive", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Forgiven Tide"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 3_000)

	// A minute with nothing made: the report finds the film spent and warns, and the
	// playback goes on, with the window it closed and the film it found spent kept.
	deploy.stillLive(playing.ID, position)
	if got := deploy.countLog(fallingBehind); got != 1 {
		t.Fatalf("falling-behind warnings = %d, want 1 on the report that found the film spent", got)
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var windowMs, spentMs *int64
	var windowAt *time.Time
	if err := conn.QueryRow(context.Background(),
		`SELECT recovery_ms, recovery_at, spent_ms FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&windowMs, &windowAt, &spentMs); err != nil {
		t.Fatal(err)
	}
	if windowMs == nil || windowAt == nil || spentMs == nil {
		t.Fatalf("the report left window %v at %v and spent %v, want both kept", windowMs, windowAt, spentMs)
	}

	deploy.sql(`UPDATE playbacks SET recovery_ms = recovery_ms - 60000, recovery_at = recovery_at - interval '1 minute' WHERE id = $1::uuid`, playing.ID)
	deploy.reportedLive(playing.ID, position)
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL
			AND made_ms = $2 AND made_at = $3 AND recovery_ms = $4 AND spent_ms IS NULL AND spent_at IS NULL AND behind_warned_at IS NULL`,
		playing.ID, *windowMs-60_000, windowAt.Add(-time.Minute), *windowMs); got != 1 {
		t.Errorf("after the forgiving report the row does not hold the span from where the window began, its end beside it, no spent checkpoint and no warning mark")
	}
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

// ageSpan ages the playback's span in its row by a report interval, every anchor
// of it together, as the wait between two reports would. A conversion whose film
// is spent is ended by a report that finds nothing more made a piece's time after
// the one that found it spent.
func (deploy *rig) ageSpan(playbackID string) {
	deploy.t.Helper()
	deploy.sql(`UPDATE playbacks SET made_at = made_at - interval '10 seconds',
		recovery_at = recovery_at - interval '10 seconds', spent_at = spent_at - interval '10 seconds'
		WHERE id = $1::uuid`, playbackID)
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
