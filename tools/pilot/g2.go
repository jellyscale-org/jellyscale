// The sustain gate: one worker against two, like for like. Each run steps
// up cold re-encodes of its own film copies until any stream rebuffers,
// then holds the highest clean step for the run's duration, stepping down
// until a hold runs clean. A run is invalid unless every stream was a fresh
// re-encode (its Play answer and its job's start record both say so) of the
// same media at the same quality. The second run reads the first's
// results.json (--baseline-results) and refuses a baseline of other
// settings, network, caps, media or quality rather than compare it. The
// bottleneck is read over the whole run: each worker's process tree CPU
// (ended ffmpeg included) against its cap and the client's against its own,
// through the step or hold that failed, with the falling-behind warnings of
// the run's own streams; anything short of that is "unknown".
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	sustainGate = 1.8
	sustainHold = 20 * time.Minute // The gate's run; a shorter hold is a rehearsal.
	busyShare   = 0.85             // Of a cap, through the failing step, that names a bottleneck.
	userHZ      = 100.0
)

// sustainBasis is everything two runs must share to be compared. Every
// field is a normalized description, never an address or a title.
type sustainBasis struct {
	Media     string `json:"media"`
	Quality   string `json:"quality"`
	Settings  string `json:"settings"`
	Network   string `json:"network"`
	WorkerCPU string `json:"workerCpu"`
	ClientCPU string `json:"clientCpu"`
}

// mismatches names the fields two bases differ in, by name alone, so a
// baseline file's values never reach this run's result. Before a run only
// the fields known before it are compared; media and quality come from the
// streams' Play answers.
func (basis sustainBasis) mismatches(other sustainBasis, measured bool) []string {
	var differ []string
	pairs := [][3]string{
		{"settings", basis.Settings, other.Settings},
		{"network", basis.Network, other.Network},
		{"worker cpu", basis.WorkerCPU, other.WorkerCPU},
		{"client cpu", basis.ClientCPU, other.ClientCPU},
	}
	if measured {
		pairs = append(pairs, [3]string{"media", basis.Media, other.Media}, [3]string{"quality", basis.Quality, other.Quality})
	}
	for _, pair := range pairs {
		if pair[1] != pair[2] {
			differ = append(differ, pair[0])
		}
	}
	return differ
}

// settingsOf is the run's own settings: the page (its statement and its
// rules, by hash) and the timings it was given.
func settingsOf(set runOptions, startTimeout time.Duration) string {
	page := sha256.Sum256([]byte(recoverPageScript + sustainPageScript))
	return fmt.Sprintf("page %s; step %v; start bound %v; hold %v", hex.EncodeToString(page[:6]), set.StepWait, startTimeout, set.Duration)
}

// mediaAndQuality reads the streams' Play answers: the film each was made
// from and what its player received, each as the set of distinct values.
func mediaAndQuality(streams []sustainStream) (media, quality []string) {
	seenMedia, seenQuality := map[string]bool{}, map[string]bool{}
	for _, stream := range streams {
		how := stream.How
		seenMedia[fmt.Sprintf("%s %dx%d, %s %dch, %ds", how.FilmCodec, how.FilmWidth, how.FilmHeight, how.FilmSoundCodec, how.FilmChannels, how.LengthMs/1000)] = true
		seenQuality[fmt.Sprintf("%s %s %dx%d, %s %dch", how.PictureSent, how.Codec, how.Width, how.Height, how.SoundCodec, how.SoundChannels)] = true
	}
	for each := range seenMedia {
		media = append(media, each)
	}
	for each := range seenQuality {
		quality = append(quality, each)
	}
	sort.Strings(media)
	sort.Strings(quality)
	return media, quality
}

// sustainedCount is the streams the run sustained: the count of its last
// hold, and only if that hold ran its whole length with no stream failing.
func sustainedCount(holds []sustainAttempt, holdMs int64) int {
	if len(holds) == 0 {
		return 0
	}
	last := holds[len(holds)-1]
	if !last.OK || last.EndAt-last.StartAt < float64(holdMs) {
		return 0
	}
	return last.Count
}

// failedAttempt is the step or hold whose failure set the sustained count:
// the last one at one stream more than was sustained. False when none
// failed (the run reached --max-streams).
func failedAttempt(stats sustainStats, sustained int) (sustainAttempt, bool) {
	var found sustainAttempt
	ok := false
	for _, attempt := range append(append([]sustainAttempt{}, stats.Steps...), stats.Holds...) {
		if !attempt.OK && attempt.Count == sustained+1 {
			found, ok = attempt, true
		}
	}
	return found, ok
}

// invalidReason says why the run measured no conversion capacity at all,
// or "": a stream refused as a re-encode, one the log shows was warm or a
// copy, one that ran out of film, or streams of differing media or quality.
func invalidReason(stats sustainStats, records []logRecord, media, quality []string) string {
	if stats.Refused != "" {
		return stats.Refused
	}
	if stats.Reason != "" {
		return stats.Reason // The page never answered: a timeout or a player error.
	}
	for _, stream := range stats.Streams {
		if stream.Ended {
			return "film-too-short"
		}
		if stream.How.PictureSent != "re-encoded" {
			return "not-a-reencode"
		}
		if why := coldReencode(records, stream.PlaybackID); why != "" {
			return why
		}
	}
	if len(media) > 1 || len(quality) > 1 {
		return "mixed-media-or-quality"
	}
	return ""
}

// cpuSample is the process trees' CPU accounting at one instant.
type cpuSample struct {
	At          time.Time
	WorkerTicks map[string]int64 // Worker label -> ticks, tree and reaped children included.
	ClientTicks int64
}

// sampleCPU reads the trees now: the workers devserver started, each only
// while it is still that process, and the reference player's tree.
func sampleCPU(workers map[string]startedProcess, clientPID int) (cpuSample, bool) {
	entries, err := readProc()
	if err != nil {
		return cpuSample{}, false
	}
	sample := cpuSample{At: time.Now(), WorkerTicks: map[string]int64{}}
	for label, started := range workers {
		if pid := workerProcess(entries, started); pid != 0 {
			sample.WorkerTicks[label] = cpuTicks(entries, pid)
		}
	}
	// -1 once the player is gone: its last samples must not read as zero.
	sample.ClientTicks = -1
	for _, entry := range entries {
		if entry.PID == clientPID {
			sample.ClientTicks = cpuTicks(entries, clientPID)
		}
	}
	return sample, true
}

// cpuUse is the cores each worker and the client used between two times.
type cpuUse struct {
	WorkerCores     float64 // Each, on average.
	ClientCores     float64
	WorkersMeasured bool
	Seconds         float64
}

// useBetween reads the samples around [from, to]: the last at or before
// from and the first at or after to. Workers count only when every one of
// them was read at both ends.
func useBetween(samples []cpuSample, from, to time.Time, workers int) cpuUse {
	if len(samples) < 2 {
		return cpuUse{}
	}
	first, last := 0, len(samples)-1
	for index, sample := range samples {
		if !sample.At.After(from) {
			first = index
		}
	}
	for index := len(samples) - 1; index >= 0; index-- {
		if !samples[index].At.Before(to) {
			last = index
		}
	}
	start, end := samples[first], samples[last]
	seconds := end.At.Sub(start.At).Seconds()
	if seconds <= 0 {
		return cpuUse{}
	}
	use := cpuUse{Seconds: seconds}
	// The client from the samples inside the window that found it running.
	clientFrom, clientTo := -1, -1
	for index := first; index <= last; index++ {
		if samples[index].ClientTicks >= 0 {
			if clientFrom < 0 {
				clientFrom = index
			}
			clientTo = index
		}
	}
	if clientFrom >= 0 && clientTo > clientFrom {
		span := samples[clientTo].At.Sub(samples[clientFrom].At).Seconds()
		use.ClientCores = float64(samples[clientTo].ClientTicks-samples[clientFrom].ClientTicks) / userHZ / span
	}
	var total int64
	read := 0
	for label, ticks := range end.WorkerTicks {
		if before, seen := start.WorkerTicks[label]; seen && ticks >= before {
			total += ticks - before
			read++
		}
	}
	if workers > 0 && read == workers {
		use.WorkerCores = float64(total) / userHZ / seconds / float64(workers)
		use.WorkersMeasured = true
	}
	return use
}

// bottleneckOf names what stopped the next step, from the CPU through the
// step or hold that failed: the workers when each ran at busyShare of its
// cap, the client when it ran at busyShare of its own; otherwise unknown,
// with what was seen. behind is the falling-behind warnings of the run's
// own streams.
func bottleneckOf(workerCap, clientCap float64, failing cpuUse, failed sustainAttempt, didFail bool, behind int) string {
	switch {
	case !didFail:
		return "unknown: no step failed (the run reached --max-streams)"
	case strings.HasPrefix(failed.Reason, "play-refused-"):
		// The server's own answer: it would not admit the next stream.
		return fmt.Sprintf("admission: the server refused the next stream (%s) with workers at %.2f cores each",
			strings.TrimPrefix(sanitizeReason(failed.Reason), "play-refused-"), failing.WorkerCores)
	case failing.WorkersMeasured && workerCap > 0 && failing.WorkerCores >= busyShare*workerCap:
		return fmt.Sprintf("workers: each at %.0f%% of its %.2f-core cap through the failing step; %d falling-behind warnings for this run's streams",
			failing.WorkerCores/workerCap*100, workerCap, behind)
	case clientCap > 0 && failing.ClientCores >= busyShare*clientCap:
		return fmt.Sprintf("client: at %.0f%% of its %.2f-core cap through the failing step", failing.ClientCores/clientCap*100, clientCap)
	case !failing.WorkersMeasured:
		return fmt.Sprintf("unknown: workers' cpu not measured; client %.2f cores; %d falling-behind warnings for this run's streams", failing.ClientCores, behind)
	default:
		return fmt.Sprintf("unknown: workers %.2f cores each, client %.2f cores through the failing step; %d falling-behind warnings for this run's streams",
			failing.WorkerCores, failing.ClientCores, behind)
	}
}

// capsText is a run's workers and caps, written beside every count.
func capsText(workers int, basis sustainBasis) string {
	return fmt.Sprintf("%d worker(s) × %s cores, client %s cores", workers, basis.WorkerCPU, basis.ClientCPU)
}

// loadBaseline reads an earlier run's g2 row out of its results.json.
func loadBaseline(path string) (gateRow, bool, error) {
	if path == "" {
		return gateRow{}, false, nil
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return gateRow{}, false, fmt.Errorf("reading --baseline-results: %w", err)
	}
	var rep report
	if err := json.Unmarshal(body, &rep); err != nil {
		return gateRow{}, false, fmt.Errorf("reading --baseline-results: %w", err)
	}
	for _, gate := range rep.Gates {
		if gate.ID == "g2-sustain" {
			return gate, true, nil
		}
	}
	return gateRow{}, false, fmt.Errorf("--baseline-results %s holds no g2-sustain row: run the other worker count first", path)
}

// checkBaseline refuses a baseline this run cannot be compared with: not a
// valid sustained count, the same worker count (the gate is two against
// one), or any setting, network or cap that differs. Media and quality are
// compared once the streams have answered.
func checkBaseline(baseline gateRow, workers int, basis sustainBasis) error {
	switch {
	case baseline.Basis == nil || baseline.Workers == nil || baseline.Sustaining == nil:
		return fmt.Errorf("the baseline holds no sustained count with its basis: rerun it with this runner")
	case baseline.Verdict == "invalid":
		return fmt.Errorf("the baseline run was invalid (%s): rerun it", baseline.Detail)
	case *baseline.Sustaining < 1:
		return fmt.Errorf("the baseline sustained no stream: there is nothing to compare against")
	case !(*baseline.Workers == 1 && workers == 2) && !(*baseline.Workers == 2 && workers == 1):
		return fmt.Errorf("the gate compares two workers with one: this run declares %d and the baseline %d", workers, *baseline.Workers)
	}
	if differ := basis.mismatches(*baseline.Basis, false); len(differ) > 0 {
		return fmt.Errorf("the baseline is not like for like, refused: it differs in %s (this run %+v, the baseline %+v)", strings.Join(differ, ", "), basis, *baseline.Basis)
	}
	return nil
}

// sustainVerdict reads the ratio of two workers' sustained count to one's
// against the gate, only for a hold of the gate's full 20 minutes. A count that reached --max-streams is a floor: the
// one-worker floor makes any ratio meaningless, the two-worker floor makes
// it a floor too, which passes only if it already reaches the gate.
func sustainVerdict(two, one int, twoHitMax, oneHitMax bool, hold time.Duration) (string, float64) {
	if one < 1 || oneHitMax {
		return "incomparable", 0
	}
	ratio := float64(two) / float64(one)
	switch {
	case hold < sustainHold:
		return "insufficient", ratio // Held less than the gate's 20 minutes: a ratio, never a verdict.
	case ratio >= sustainGate:
		return "pass", ratio
	case twoHitMax:
		return "insufficient", ratio
	default:
		return "miss", ratio
	}
}

// runSustainGate sizes the deployment and holds the sustaining step.
func runSustainGate(ctx context.Context, ref *player, set runOptions, tokens []string, titleIDs map[string]string, basis sustainBasis, baseline gateRow, hasBaseline bool) (gateRow, []string, error) {
	var ids []string
	for _, name := range set.SustainTitles {
		ids = append(ids, titleIDs[name])
	}
	before, err := readLogs(set.Logs)
	if err != nil {
		return gateRow{}, nil, fmt.Errorf("reading the log before the sustain run: %w", err)
	}
	from := len(parseLogText(before))
	workers := workerPIDs(before)

	// Sampled every second over the whole run, from before the first
	// stream to after the last, so no step's encoders are missed.
	var mutex sync.Mutex
	var samples []cpuSample
	stop := make(chan struct{})
	sampled := make(chan struct{})
	onStart := func(clientPID int) {
		go func() {
			defer close(sampled)
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				if sample, ok := sampleCPU(workers, clientPID); ok {
					mutex.Lock()
					samples = append(samples, sample)
					mutex.Unlock()
				}
				select {
				case <-stop:
					return
				case <-tick.C:
				}
			}
		}()
	}
	workerCap, _ := capCores(basis.WorkerCPU)
	clientCap, _ := capCores(basis.ClientCPU)
	stats, tail, err := ref.sustain(ctx, sustainConfig{
		ID: "g2", TitleIDs: ids, Tokens: tokens,
		StepWaitMs: set.StepWait.Milliseconds(), StartTimeoutMs: startTimeoutMs(ref.timeout),
		MaxStreams: set.MaxStreams, HoldMs: set.Duration.Milliseconds(),
	}, clientCap, onStart)
	close(stop)
	if err != nil {
		return gateRow{}, []string{tail}, err
	}
	<-sampled
	after, err := readLogs(set.Logs)
	if err != nil {
		return gateRow{}, []string{tail}, fmt.Errorf("reading the log after the sustain run: %w", err)
	}
	records := parseLogText(after)

	media, quality := mediaAndQuality(stats.Streams)
	basis.Media, basis.Quality = strings.Join(media, "; "), strings.Join(quality, "; ")
	sustained := sustainedCount(stats.Holds, set.Duration.Milliseconds())
	hitMax := sustained > 0 && sustained == set.MaxStreams
	playbacks := map[string]bool{}
	for _, stream := range stats.Streams {
		playbacks[stream.PlaybackID] = true
	}
	behind := behindWarnings(records, from, playbacks)
	failing, failed := failedAttempt(stats, sustained)
	use := useBetween(samples, millisTime(failing.StartAt), millisTime(failing.EndAt), len(workers))
	var whole cpuUse
	if len(samples) > 1 {
		whole = useBetween(samples, samples[0].At, samples[len(samples)-1].At, len(workers))
	}

	row := gateRow{
		ID: "g2-sustain", Label: "G2 sustained conversions (" + capsText(set.Workers, basis) + ")",
		Evidence: evidenceLabel, Attempts: len(stats.Steps) + len(stats.Holds), OK: sustained,
		Failed: []failureCount{}, Verdict: "no-gate", Sustaining: &sustained, HitMax: hitMax,
		Workers: &set.Workers, Basis: &basis,
	}
	failures := map[string]int{}
	for _, attempt := range append(append([]sustainAttempt{}, stats.Steps...), stats.Holds...) {
		if !attempt.OK {
			failures[attempt.Reason]++
		}
	}
	sanitized := map[string]int{}
	for reason, count := range failures {
		sanitized[sanitizeReason(reason)] += count
	}
	row.Failed = counted(sanitized)

	var steps, holds []string
	for _, attempt := range stats.Steps {
		steps = append(steps, attemptText(attempt))
	}
	for _, attempt := range stats.Holds {
		holds = append(holds, attemptText(attempt))
	}
	parts := []string{
		fmt.Sprintf("%s: sustained %d streams for %v", capsText(set.Workers, basis), sustained, set.Duration),
		"steps " + strings.Join(steps, ", "),
		"holds " + strings.Join(holds, ", "),
		"media " + basis.Media, "quality " + basis.Quality,
		"bottleneck " + bottleneckOf(workerCap, clientCap, use, failing, failed, behind),
		fmt.Sprintf("whole run: workers %.2f cores each (measured %t), client %.2f cores over %.0f s; falling-behind warnings for this run's streams %d",
			whole.WorkerCores, whole.WorkersMeasured, whole.ClientCores, whole.Seconds, behind),
	}
	if hitMax {
		parts = append(parts, fmt.Sprintf("reached --max-streams %d: the count is a floor", set.MaxStreams))
	}
	why := invalidReason(stats, records, media, quality)
	if set.Rig {
		why = "rig" // Workers that misstate their capacity measure no capacity.
	}
	switch {
	case why != "":
		row.Verdict = "invalid"
		zero := 0
		row.Sustaining = &zero
		parts = append(parts, "invalid: "+sanitizeReason(why)+" — this run measured no like-for-like conversion capacity")
	case hasBaseline:
		baseBasis := *baseline.Basis
		if differ := basis.mismatches(baseBasis, true); len(differ) > 0 {
			row.Verdict = "incomparable"
			parts = append(parts, "baseline refused: it differs in "+strings.Join(differ, ", "))
			break
		}
		two, one, twoMax, oneMax := sustained, *baseline.Sustaining, hitMax, baseline.HitMax
		if set.Workers == 1 {
			two, one, twoMax, oneMax = one, two, oneMax, twoMax
		}
		verdict, ratio := sustainVerdict(two, one, twoMax, oneMax, set.Duration)
		row.Verdict = verdict
		if verdict != "incomparable" {
			row.Ratio = &ratio
		}
		parts = append(parts, fmt.Sprintf("baseline %s: sustained %d; two workers %d against one worker %d: ratio %.2f against %.1f (%s)",
			capsText(*baseline.Workers, baseBasis), *baseline.Sustaining, two, one, ratio, sustainGate, verdict))
	}
	row.Detail = strings.Join(parts, "; ")
	return row, []string{tail}, nil
}

func attemptText(attempt sustainAttempt) string {
	state := "ok"
	if !attempt.OK {
		state = sanitizeReason(attempt.Reason)
	}
	return fmt.Sprintf("%d %s (%.0f s)", attempt.Count, state, (attempt.EndAt-attempt.StartAt)/1000)
}

func millisTime(epochMs float64) time.Time {
	return time.UnixMilli(int64(epochMs))
}
