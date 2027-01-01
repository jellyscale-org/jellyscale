// The saturation probe: hls.js players step up one at a time, each its own
// playback of its own ladder title (a 1080p and a 480p version of one
// film), until a Play is refused; the rest are then held. A deployment set
// up with a small worker memory budget reaches it in a few streams. The
// probe passes only when the refusal is the contract's, for the budget,
// with its next action; every job admitted, a lighter version's included,
// fits its worker's logged budget at the moment it starts; no held stream
// rebuffers, is ended, or has its job stopped; and no job starts that no
// viewer's Play asked for. It loads the deployment, so it runs only when
// the operator asks for it.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"jellyscale/internal/spec"
)

const (
	saturationID = "hard-limit-saturation-decline"
	msgBudgets   = "transcode budgets"
	msgRefused   = "a Play was refused"
	msgEnded     = "a playback ended mid-film"
	msgHelper    = "a helper conversion job was queued"
	// perDevice is the playbacks one device holds before its ninth Play
	// ends the oldest: the probe's streams stay within one device's.
	perDevice = 8
)

// memoryCause begins the operator-log cause of a Play refused because every
// worker's memory budget is taken. The probe prices memory only: a client
// cannot know a stream's bitrate, which prices scratch.
//
// shortcut: copied from internal/playback's admission causes, not read from
// them; refresh it when that cause is reworded.
const memoryCause = "every worker's memory budget"

// probeSaturation runs the probe against the deployment, or says why not.
func probeSaturation(ctx context.Context, ref *player, set runOptions, token string, titleIDs map[string]string, titleNames []string) (check, []string) {
	probe := check{ID: saturationID, Status: "not-run"}
	if !set.Saturation {
		probe.Detail = "not asked: the probe loads the deployment until it refuses a conversion; give --saturation, on a deployment with a small worker memory budget and fresh ladder titles"
		return probe, nil
	}
	names := set.SaturationTitles
	if len(names) == 0 {
		for _, name := range titleNames {
			if strings.HasPrefix(name, "Caldrevane Ladder") {
				names = append(names, name)
			}
		}
	}
	var ids []string
	for _, name := range names {
		if id, ok := titleIDs[name]; ok {
			ids = append(ids, id)
		}
	}
	if len(ids) < 2 || len(ids) < len(names) {
		probe.Detail = fmt.Sprintf("the probe needs at least two ladder titles the deployment has, one per stream: %d named, %d found", len(names), len(ids))
		return probe, nil
	}
	// More found by prefix than one device's playbacks: the first eight play.
	ids = ids[:min(len(ids), perDevice)]
	markers := []string{markerID(), markerID()}
	stats, tail, err := sustainPlayback(ref, ctx, sustainConfig{
		ID: "saturation", TitleIDs: ids, Tokens: []string{token},
		StepWaitMs: set.StepWait.Milliseconds(), StartTimeoutMs: startTimeoutMs(ref.Timeout),
		MaxStreams: len(ids), HoldMs: set.SaturationHold.Milliseconds(), Markers: markers,
	}, 0, func(int) {})
	if err != nil {
		probe.Detail = fmt.Sprintf("the reference player: %v", err)
		return probe, []string{tail}
	}
	text, err := readLogs(set.Logs)
	if err != nil {
		probe.Detail = fmt.Sprintf("reading the log after the probe: %v", err)
		return probe, []string{tail}
	}
	return judgeSaturation(stats, ids, parseLogText(text), set.SaturationHold.Milliseconds()), []string{tail}
}

// markerID is a version id no title has, made afresh for each run.
func markerID() string {
	random := make([]byte, 16)
	_, _ = rand.Read(random)
	return "pilot-marker-" + hex.EncodeToString(random)
}

// endedEarly is how far before its film's end a stream may stop and still
// have run out of film rather than been ended: a few segments.
const endedEarly = 10_000

// judgeSaturation reads one probe run: the page's steps, hold and streams,
// and the log. The run is the log's records between the server's own lines
// for the page's two marker Plays (before the first stream and after the
// hold, before any playback is ended), read on the server's clock alone.
// Any broken rule fails the probe; a run that never reached the budget, or
// whose evidence is short, is not-run with why.
func judgeSaturation(stats sustainStats, titleIDs []string, records []logRecord, holdMs int64) check {
	var fails, short []string
	if stats.Reason != "" {
		short = append(short, "the player never answered ("+sanitizeReason(stats.Reason)+")")
	}
	markerTitle := ""
	if len(titleIDs) > 0 {
		markerTitle = titleIDs[0]
	}
	run, why := runWindow(records, markerTitle)
	if why != "" {
		short = append(short, why)
	}

	// The page: where stepping stopped, and whether the held streams ran clean.
	refused := -1
	for index, step := range stats.Steps {
		switch {
		case step.OK:
		case strings.HasPrefix(step.Reason, "play-refused-"):
			refused = index
		case step.Reason == "rebuffer" || step.Reason == "fatal" || step.Reason == "stream-moved":
			fails = append(fails, fmt.Sprintf("with %d streams a playing stream was interrupted (%s) before any Play was refused", step.Count, step.Reason))
		case step.Reason == "film-too-short":
			short = append(short, fmt.Sprintf("a film ended while step %d was watched", step.Count))
		default:
			short = append(short, fmt.Sprintf("step %d could not be watched (%s)", step.Count, sanitizeReason(step.Reason)))
		}
	}
	if len(stats.Holds) == 0 {
		short = append(short, "no streams were held after the refusal")
	} else {
		hold := stats.Holds[0]
		switch {
		case hold.OK && hold.EndAt-hold.StartAt >= float64(holdMs):
		case hold.Reason == "rebuffer" || hold.Reason == "fatal" || hold.Reason == "stream-moved":
			fails = append(fails, fmt.Sprintf("a held stream was interrupted (%s) after the refusal", hold.Reason))
		case hold.Reason == "film-too-short":
			short = append(short, "a film ended during the hold")
		default:
			short = append(short, fmt.Sprintf("the hold of %d streams did not run its length (%s)", hold.Count, sanitizeReason(hold.Reason)))
		}
	}
	for _, stream := range stats.Streams {
		if stream.Rebuffers > 0 || stream.Fatal {
			fails = append(fails, "a stream rebuffered after its first frame or was ended while held")
			break
		}
	}
	moves := 0
	for _, stream := range stats.Streams {
		moves += stream.Moves
	}
	if moves > 0 {
		fails = append(fails, fmt.Sprintf("a stream was moved off the picture it started on (stream moves: %d)", moves))
	}
	for _, stream := range stats.Streams {
		switch {
		case !stream.Ended:
		case stream.How.LengthMs > 0 && stream.EndedAtMs < stream.How.LengthMs-endedEarly:
			fails = append(fails, fmt.Sprintf("a stream ended mid-film, %d s before its film's end", (stream.How.LengthMs-stream.EndedAtMs)/1000))
		default:
			short = append(short, "a stream ran out of film: make the ladder titles longer (pilot fixtures -duration)")
		}
	}

	// The refusal: the contract's reason and action, and the budget's cause in the operator's log.
	if refused < 0 {
		short = append(short, fmt.Sprintf("no Play was refused within %d streams: the budget was not reached", len(stats.Steps)))
	} else {
		step := stats.Steps[refused]
		reason := strings.TrimPrefix(step.Reason, "play-refused-")
		switch {
		case step.Count < 2:
			short = append(short, "the first Play was refused, with nothing running: no worker's budget holds one conversion")
		case reason != "machines-busy":
			short = append(short, "a Play was refused for another reason than a busy budget ("+sanitizeReason(reason)+")")
		case step.Action != "retry":
			fails = append(fails, "the refusal's action was not the contract's retry")
		case !positiveSeconds(step.RetryAfter):
			fails = append(fails, "the refusal carried no Retry-After")
		}
		if reason == "machines-busy" && step.Count <= len(titleIDs) && why == "" {
			fails, short = refusalLogged(run, titleIDs[step.Count-1], fails, short)
		}
	}

	// The log: every start priced against its worker's budget, every job tied to a viewer's Play.
	playbacks := map[string]bool{}
	heights := map[string]int{}
	for _, stream := range stats.Streams {
		playbacks[stream.PlaybackID] = true
		heights[stream.PlaybackID] = stream.How.FilmHeight
		if why := coldReencode(records, stream.PlaybackID); why != "" {
			short = append(short, "a stream was not a cold re-encode ("+why+")")
		}
	}
	var held heldWork
	if why == "" {
		held = heldReading(run, playbacks, heights)
	}
	fails = append(fails, held.fails...)
	short = append(short, held.short...)

	fallbacks, tallest := 0, 0
	for _, stream := range stats.Streams {
		tallest = max(tallest, stream.How.FilmHeight)
	}
	for _, stream := range stats.Streams {
		if stream.How.FilmHeight < tallest {
			fallbacks++
		}
	}
	if fallbacks == 0 {
		short = append(short, "no stream fell back to a lighter version: give ladder titles and a budget with room for the lighter one")
	}
	switch {
	case len(fails) > 0:
		return check{ID: saturationID, Status: "fail", Detail: strings.Join(fails, "; ")}
	case len(short) > 0:
		return check{ID: saturationID, Status: "not-run", Detail: "inconclusive: " + strings.Join(short, "; ")}
	}
	return check{ID: saturationID, Status: "pass", Detail: fmt.Sprintf(
		"%d streams were admitted (%d on a lighter version), each job within its own worker's budget at its start (most held %d of %d MiB); the next Play was refused machines-busy with retry and Retry-After, logged as a full budget with its fix; the held streams ran %ds with no rebuffer, stream move, end or stopped job; no job started that no Play asked for.",
		len(stats.Streams), fallbacks, held.peak/spec.MiB, held.peakBudget/spec.MiB, holdMs/1000)}
}

// timedRecord is a log record with its time on the server's clock.
type timedRecord struct {
	logRecord
	at     time.Time
	during bool // Written between the run's two markers.
}

// runWindow puts the records the server wrote up to the run's end marker in
// the order of their times, each marked during the run or before it. The
// markers are the server's lines for the page's marker Plays: those ask for
// a version no title has, and the server blanks the asked version in its log,
// so the refused title and the version-not-found reason identify them. The
// earliest such line starts the run and the latest ends it, on the server's
// clock alone, whatever the runner's clock says or the order the log files
// were read in. Logs collected from several machines need those machines'
// clocks to agree.
func runWindow(records []logRecord, markerTitle string) ([]timedRecord, string) {
	var timed []timedRecord
	var start, end time.Time
	found := 0
	for _, record := range records {
		at, err := time.Parse(time.RFC3339Nano, record.Fields["time"])
		if err != nil {
			return nil, "a log record carries no time the probe can read"
		}
		if record.Msg == msgRefused && record.Fields["reason"] == "version-not-found" && record.Fields["title"] == markerTitle {
			if found == 0 || at.Before(start) {
				start = at
			}
			if found == 0 || at.After(end) {
				end = at
			}
			found++
		}
		timed = append(timed, timedRecord{logRecord: record, at: at})
	}
	if found < 2 {
		return nil, "the log holds no line for the run's start or end marker: give the --log of the role that answers Play"
	}
	sort.SliceStable(timed, func(first, second int) bool { return timed[first].at.Before(timed[second].at) })
	kept := timed[:0]
	for _, record := range timed {
		if record.at.After(end) {
			break
		}
		record.during = !record.at.Before(start)
		kept = append(kept, record)
	}
	return kept, ""
}

// refusalLogged finds the operator's line for the refused Play of titleID
// during the run, and asks that it name a full budget and its fix. Only the
// cause's kind reaches a detail, never the line itself: it names a title.
func refusalLogged(run []timedRecord, titleID string, fails, short []string) ([]string, []string) {
	for _, record := range run {
		if !record.during || record.Msg != msgRefused || record.Fields["title"] != titleID || record.Fields["reason"] != "machines-busy" {
			continue
		}
		switch {
		case !strings.HasPrefix(record.Fields["cause"], memoryCause):
			return fails, append(short, "the refusal was not for the memory budget: another limit, such as cores or scratch, was reached first")
		case record.Fields["fix"] == "":
			return append(fails, "the operator's refusal line names no fix"), short
		}
		return fails, short
	}
	return fails, append(short, "the log holds no operator line for the refused Play")
}

// heldWork is what the log says of the run's jobs.
type heldWork struct {
	fails, short     []string
	peak, peakBudget int64 // The fullest a worker was at a start, and its budget.
}

// heldReading replays the log to the run's end. Each job start during the
// run must be one a stream's Play queued or joined (or a helper of one),
// and with the jobs its worker already holds must fit that worker's own
// memory budget, priced the way the server prices it from its kind and the
// film's height. A worker is known by its log label, and its budget by the
// transcode budgets line under that label. A stream's own job that is
// stopped or fails, or a stream ended mid-film, during the run is an
// interruption; a helper given up for a new viewer is not.
func heldReading(run []timedRecord, playbacks map[string]bool, heights map[string]int) heldWork {
	var work heldWork
	viewers := map[string]bool{} // The jobs the streams' Plays queued or joined.
	ours := map[string]bool{}    // Those and their helpers.
	price := map[string]int64{}  // Job id to the memory it holds, where the film's height says.
	for _, record := range run {
		job := record.Fields["job"]
		switch {
		case (record.Msg == msgJobQueued || record.Msg == msgJobJoined) && playbacks[record.Fields["playback"]]:
			viewers[job], ours[job] = true, true
			memory, _, err := spec.Spec{SourceHeight: heights[record.Fields["playback"]], VideoBitrate: 1}.Price()
			if record.Fields["kind"] == "audio" {
				memory, err = spec.LightMemory, nil // A sound job holds what the server prices a sound at.
			}
			if err == nil {
				price[job] = memory
			}
		case record.Msg == msgHelper && ours[record.Fields["parent"]]:
			ours[job] = true
			if memory, ok := price[record.Fields["parent"]]; ok {
				price[job] = memory
			}
		}
	}

	budgets := map[string]int64{}           // Worker label to its memory budget.
	running := map[string]map[string]bool{} // Worker label to the jobs it holds.
	note := func(list *[]string, text string) {
		for _, each := range *list {
			if each == text {
				return
			}
		}
		*list = append(*list, text)
	}
	for _, record := range run {
		job, label := record.Fields["job"], record.Label
		switch {
		case record.Msg == msgBudgets:
			if mib, err := strconv.ParseInt(record.Fields["memory_mib"], 10, 64); err == nil && label != "" {
				budgets[label] = mib * spec.MiB
			}
		case record.Msg == msgJobQueued && record.during && !playbacks[record.Fields["playback"]]:
			note(&work.fails, "a job was queued that no stream's Play asked for")
		case record.Msg == msgJobStarted:
			if record.Fields["copy"] == "true" && viewers[job] {
				// A copy holds a copy's memory; the stream is off the design, and
				// coldReencode says so, but no false sum may fail the probe.
				price[job] = spec.LightMemory
			}
			if running[label] == nil {
				running[label] = map[string]bool{}
			}
			running[label][job] = true
			if !record.during {
				continue
			}
			if !ours[job] {
				note(&work.fails, "a job started that no stream's Play asked for")
				continue
			}
			if label == "" {
				note(&work.short, "the log does not say which worker started a job: label each worker's lines (worker-N |)")
				continue
			}
			budget, ok := budgets[label]
			if !ok {
				note(&work.short, "a worker that started a job logged no transcode budgets line")
				continue
			}
			held, priced := int64(0), true
			for each := range running[label] {
				memory, known := price[each]
				held += memory
				priced = priced && known
			}
			switch {
			case held > budget:
				note(&work.fails, fmt.Sprintf("a job was admitted beyond its worker's memory budget: %d MiB held of %d MiB", held/spec.MiB, budget/spec.MiB))
			case !priced:
				note(&work.short, "a worker held a job the probe cannot price (one from before it, or a film of unknown height): run it on an idle deployment")
			case held > work.peak:
				work.peak, work.peakBudget = held, budget
			}
		case jobEnds[record.Msg]:
			for _, jobs := range running {
				delete(jobs, job)
			}
			if record.during && viewers[job] && (record.Msg == "transcode interrupted" || record.Msg == msgJobFailed) {
				note(&work.fails, "a held stream's job was stopped or failed during the probe")
			}
		case record.Msg == msgEnded && record.during && playbacks[record.Fields["playback"]]:
			note(&work.fails, "a held stream was ended mid-film ("+sanitizeReason(record.Fields["reason"])+")")
		}
	}
	return work
}

func positiveSeconds(text string) bool {
	seconds, err := strconv.Atoi(strings.TrimSpace(text))
	return err == nil && seconds > 0
}
