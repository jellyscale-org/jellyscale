// The sustain gate: one worker against two, like for like. Each run steps
// up cold re-encodes of its own film copies until any stream rebuffers,
// then holds the highest clean step for the run's duration, stepping down
// until a hold runs clean. A run is invalid unless every stream was a fresh
// re-encode (its Play answer and its job's start record both say so) of the
// same media at the same quality. The second run reads the first's
// results.json (--baseline-results) and refuses a baseline of other
// settings, network, host, caps, media files, engine output or quality
// rather than compare it; a field either run could not establish never
// matches. On a deployment (a target off this host) the runner cannot
// establish the host, the workers' caps or the films' content digest —
// each run converts fresh cold copies — so those are reported as not
// compared instead of refusing the ratio, while settings, network, the
// films' description, quality and engine output must still match. A count
// bounded by a machines-busy refusal is cpu scaling only when every worker's
// logged capacity reflected its full allotment (a learned figure, or cores
// at or above its processors): an assumed half start or a ceiling below the
// processors bounds the count by an admission estimate, and missing
// evidence bounds it by nothing provable — either way the ratio publishes
// and the verdict says incomparable, with the reason. The
// bottleneck is read over the whole run: each declared worker's
// process tree CPU (ended ffmpeg included) against its cap and the client's
// against its own, through the step or hold that failed, with the
// falling-behind warnings of the run's own streams; a worker not measured
// is "unknown", and so is the bottleneck. A hold shorter than the gate's 20
// minutes is insufficient, whatever it measured.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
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
	Media     string `json:"media"`   // The films' content digest, then what they are.
	Quality   string `json:"quality"` // What the players received.
	Engine    string `json:"engine"`  // The engine output versions the jobs made.
	Settings  string `json:"settings"`
	Network   string `json:"network"`
	Host      string `json:"host"` // A digest of this host's CPU model and count, or unknown.
	WorkerCPU string `json:"workerCpu"`
	ClientCPU string `json:"clientCpu"`
}

// mismatches names the fields two bases differ in so seriously that the
// runs cannot be compared (see compareBases), by name alone, so a baseline
// file's values never reach this run's result.
func (basis sustainBasis) mismatches(other sustainBasis, measured bool) []string {
	hard, _, _ := compareBases(basis, other, measured)
	return hard
}

// compareBases divides what two runs share into what was compared, what was
// not compared, and what differs so far that no ratio may be taken. A field
// either side could not establish (empty, unknown or undeclared) never
// counts as compared: two unknowns are not the same workload. Before a run
// only the fields known before it are compared; media, quality and engine
// come from the run.
//
// Two loopback runs are compared on everything. Two runs against the same
// kind of deployment target are compared on settings, network, quality and
// engine, and on the films' description — but the host is unknown (the
// workers are not on this host), the workers' caps stay unknown, the client
// cap may be undeclared, and each run converts fresh cold copies, so their
// content digests differ: those are not compared, and the result says so,
// rather than refusing a deployment ratio altogether. The network is only
// ever a class, so two runs against different deployments of the same class
// are compared as if one; that limit stands in the report too.
func compareBases(basis, other sustainBasis, measured bool) (hard, soft, compared []string) {
	deployment := established(basis.Network) && basis.Network == other.Network && basis.Network != "loopback"
	// check records one field: compared when both sides established the same
	// value, hard when mustMatch (or a loopback run) and they did not, soft
	// otherwise (a deployment field this comparison could not establish),
	// naming the actual reason it was not compared.
	check := func(name, mine, theirs string, mustMatch bool) {
		switch {
		case mine == theirs && established(mine):
			compared = append(compared, name)
		case mustMatch || !deployment:
			hard = append(hard, name)
		default:
			soft = append(soft, softPhrase(name, mine, theirs))
		}
	}
	check("settings", basis.Settings, other.Settings, true)
	check("network", basis.Network, other.Network, true)
	check("host", basis.Host, other.Host, false)
	check("worker cpu", basis.WorkerCPU, other.WorkerCPU, false)
	check("client cpu", basis.ClientCPU, other.ClientCPU, false)
	if measured {
		if deployment {
			digest, description, mineOK := mediaParts(basis.Media)
			otherDigest, otherDescription, otherOK := mediaParts(other.Media)
			if mineOK && otherOK {
				// The collection both runs played from, not the films their
				// steps happened to reach: streams open in title order, so one
				// run's reached descriptions may be a subset of the other's
				// (a valid run's films are uniform, one description). The
				// digest of fresh cold copies' bytes need not match, and the
				// difference is reported for what it is.
				if descriptionsReach(description, otherDescription) {
					compared = append(compared, "film description")
				} else {
					hard = append(hard, "media")
				}
				if digest != otherDigest {
					soft = append(soft, "media digest (the films' bytes differ between the runs)")
				}
			} else {
				check("media", basis.Media, other.Media, true)
			}
		} else {
			check("media", basis.Media, other.Media, true)
		}
		check("quality", basis.Quality, other.Quality, true)
		check("engine", basis.Engine, other.Engine, true)
	}
	return hard, soft, compared
}

// softPhrase states why one field was not compared on a deployment run: the
// values' actual relation, never a blanket reason.
func softPhrase(name, mine, theirs string) string {
	switch {
	case mine == theirs && !established(mine):
		if mine == "undeclared" {
			return name + " (undeclared in both runs)"
		}
		switch name {
		case "host":
			return name + " (unknown in both runs: the workers are not on this host)"
		case "worker cpu":
			return name + " (unknown in both runs: deployment workers are not read from this host)"
		default:
			return name + " (unknown in both runs)"
		}
	case !established(mine) || !established(theirs):
		if mine == "undeclared" || theirs == "undeclared" {
			return name + " (undeclared in a run)"
		}
		return name + " (not established in a run)"
	case name == "worker cpu" || name == "client cpu":
		return fmt.Sprintf("%s (this run %s, the baseline %s)", name, mine, theirs)
	default:
		return name + " (differs between the runs)"
	}
}

// descriptionsReach says whether the films one run's steps reached are among
// the films the other's reached, descriptions joined by "; ".
func descriptionsReach(mine, theirs string) bool {
	if !established(mine) || !established(theirs) {
		return false
	}
	return descriptionSubset(mine, theirs) || descriptionSubset(theirs, mine)
}

func descriptionSubset(sub, super string) bool {
	have := map[string]bool{}
	for _, each := range strings.Split(super, "; ") {
		have[each] = true
	}
	for _, each := range strings.Split(sub, "; ") {
		if !have[each] {
			return false
		}
	}
	return true
}

// mediaParts splits a measured media basis ("films <digest>: <description>")
// into its content digest and the films' description from their Play answers.
func mediaParts(media string) (digest, description string, ok bool) {
	rest, found := strings.CutPrefix(media, "films ")
	if !found {
		return "", "", false
	}
	digest, description, found = strings.Cut(rest, ": ")
	return digest, description, found && digest != ""
}

const (
	msgCapacity      = "transcode capacity"
	msgCapacityMoved = "transcode capacity moved"
)

// bottleneckKind is a bottleneckOf sentence's kind: the word before its colon.
func bottleneckKind(bottleneck string) string {
	kind, _, found := strings.Cut(bottleneck, ":")
	if !found {
		return "unknown"
	}
	switch kind {
	case "workers", "client", "admission":
		return kind
	default:
		return "unknown"
	}
}

// workerCapacities is each worker's capacity as the log's own records state
// it: the start line's figure, source and processors, revised by any later
// moved line (its after figure and source, processors kept). A worker is
// keyed by the identity its lines carry: its devserver log label, else its
// worker or pod field. Lines carrying no identity — a deployment worker logs
// capacity through a logger naming no worker — share one unnamed entry: the
// figure is published, but sideLimit never credits it, because which worker
// it came from, and what the others held, cannot be told apart.
func workerCapacities(records []logRecord) []workerCapacity {
	var capacities []workerCapacity
	index := map[string]int{}
	entry := func(record logRecord) *workerCapacity {
		key := record.Label
		if key == "" {
			key = record.Fields["worker"]
		}
		if key == "" {
			key = record.Fields["pod"]
		}
		if at, found := index[key]; found {
			return &capacities[at]
		}
		capacities = append(capacities, workerCapacity{Worker: key})
		index[key] = len(capacities) - 1
		return &capacities[len(capacities)-1]
	}
	for _, record := range records {
		switch record.Msg {
		case msgCapacity:
			capacity := entry(record)
			capacity.Cores = floatField(record, "cores")
			capacity.Source = capacitySource(record.Fields["source"])
			capacity.Processors = floatField(record, "processors")
		case msgCapacityMoved:
			capacity := entry(record)
			capacity.Cores = floatField(record, "after")
			capacity.Source = capacitySource(record.Fields["source"])
		}
	}
	return capacities
}

func floatField(record logRecord, key string) float64 {
	value, _ := strconv.ParseFloat(record.Fields[key], 64)
	return value
}

// capacitySource admits a logged source word that names no one and nothing
// beyond a source: letters and dashes only, else unknown.
func capacitySource(source string) string {
	for _, r := range source {
		if (r < 'a' || r > 'z') && r != '-' {
			return "unknown"
		}
	}
	if source == "" {
		return "unknown"
	}
	return source
}

// capacityFull says whether a worker's capacity reflected its full CPU
// allotment: learned from its jobs, or a figure at or above the processors
// it may use (a full-quota start; a ceiling at or above them is not counted
// below them). An assumed half start and a ceiling below the processors are
// admission estimates below the real cpu, not the cpu itself.
func capacityFull(capacity workerCapacity) bool {
	if capacity.Source == "learned" {
		return true
	}
	return capacity.Processors > 0 && capacity.Cores >= capacity.Processors
}

// refusalEvidence is the machines-busy refusal bounding this run, from the
// log records after the run began naming its titles: the contract reason and
// the cause's kind (cores, memory, scratch or unknown), the most limiting
// cause when several refusals were logged.
func refusalEvidence(records []logRecord, from int, titles map[string]bool) (reason, cause string) {
	for _, record := range records[min(from, len(records)):] {
		if record.Msg != msgRefused || record.Fields["reason"] != "machines-busy" {
			continue
		}
		if len(titles) > 0 && !titles[record.Fields["title"]] {
			continue
		}
		kind := refusalCauseKind(record.Fields["cause"])
		switch {
		case reason == "":
			reason, cause = "machines-busy", kind
		case cause == "cores" && kind != "cores":
			cause = kind
		}
	}
	return reason, cause
}

func refusalCauseKind(cause string) string {
	switch {
	case strings.HasPrefix(cause, "every worker is busy"):
		return "cores"
	case strings.HasPrefix(cause, memoryCause):
		return "memory"
	case strings.HasPrefix(cause, "every worker's scratch space"):
		return "scratch"
	default:
		return "unknown"
	}
}

// cpuScalingLimit says why a comparison is incomparable as cpu scaling, or
// "" when neither run's count was bounded by anything but cpu. A run counts
// bounded by a refusal only when the refusal was for cores and every worker
// it declares logged a capacity reflecting its full allotment; missing
// evidence is a limit with its reason, never a pass. The baseline's evidence
// is read back from its row's structured fields by name.
func cpuScalingLimit(this, baseline gateRow) string {
	if baseline.Bottleneck == "" && baseline.Refused == "" && len(baseline.WorkerCapacity) == 0 {
		return "the baseline carries no bottleneck or capacity evidence: it was written before the runner recorded it"
	}
	if why := sideLimit("this run", this); why != "" {
		return why
	}
	return sideLimit("the baseline", baseline)
}

func sideLimit(label string, row gateRow) string {
	if row.Refused == "" {
		if row.Bottleneck == "admission" {
			return label + " was refused by admission with no recorded reason"
		}
		return ""
	}
	if row.Refused != "machines-busy" {
		return fmt.Sprintf("%s was refused (%s), not a cores bound", label, row.Refused)
	}
	if row.RefusedCause != "cores" {
		cause := row.RefusedCause
		if cause == "" {
			cause = "unknown"
		}
		return fmt.Sprintf("%s's machines-busy refusal was for %s, not cores", label, cause)
	}
	if len(row.WorkerCapacity) == 0 {
		return label + " carries no worker capacity evidence in its log"
	}
	// Every worker that served the run must qualify, by name: capacity lines
	// naming no worker are missing evidence (which worker they came from
	// cannot be told apart), and evidence for fewer or more workers than the
	// run declares does not cover the fleet that served it.
	for _, capacity := range row.WorkerCapacity {
		if capacity.Worker == "" {
			return label + " carries worker capacity evidence naming no worker, so it cannot show every worker at its full allotment"
		}
	}
	declared := 0
	if row.Workers != nil {
		declared = *row.Workers
	}
	if declared > 0 && len(row.WorkerCapacity) != declared {
		return fmt.Sprintf("%s's log names capacity for %d of its %d workers", label, len(row.WorkerCapacity), declared)
	}
	for _, capacity := range row.WorkerCapacity {
		if capacityFull(capacity) {
			continue
		}
		return fmt.Sprintf("%s's %s capacity was %s at %g of %g processors, below its full allotment, so admission, not cpu, bounded the count",
			label, capacity.Worker, capacity.Source, capacity.Cores, capacity.Processors)
	}
	return ""
}

// capacitiesText is each worker's logged capacity beside the bottleneck.
func capacitiesText(capacities []workerCapacity) string {
	if len(capacities) == 0 {
		return "worker capacities unknown (no transcode capacity line in the log)"
	}
	var parts []string
	for _, capacity := range capacities {
		worker := capacity.Worker
		if worker == "" {
			worker = "unnamed worker"
		}
		parts = append(parts, fmt.Sprintf("%s %s %.2f of %g processors", worker, capacity.Source, capacity.Cores, capacity.Processors))
	}
	return "worker capacities: " + strings.Join(parts, ", ")
}

// comparabilityText states what a ratio was compared on, what was not, and —
// when limit names why — that it is not proven cpu scaling.
func comparabilityText(compared, soft []string, limit string) string {
	text := "compared " + strings.Join(compared, ", ")
	if len(soft) > 0 {
		text += "; not compared: " + strings.Join(soft, ", ")
		text += "; the network compared is its class, not the address, so the same deployment is the operator's to give"
	}
	switch {
	case limit != "":
		text += "; not proven cpu scaling: " + limit
	case slices.ContainsFunc(soft, func(phrase string) bool { return strings.HasPrefix(phrase, "worker cpu") }):
		text += "; worker cpu was not measured and placement is unknown, so the ratio compares the deployment's sustained streams as placed, not proven cpu scaling"
	}
	return text
}

func established(value string) bool {
	return value != "" && value != "unknown" && value != "undeclared" && !strings.HasPrefix(value, "unknown")
}

// hostClass is the host the run's workers share with the runner, as a
// digest of its CPU model and count: comparable, and publishing no hardware.
// A target off this host is unknown.
func hostClass(network string) string {
	if network != "loopback" {
		return "unknown"
	}
	model := "unknown-cpu"
	if file, err := os.Open("/proc/cpuinfo"); err == nil {
		defer file.Close()
		lines := bufio.NewScanner(file)
		for lines.Scan() {
			if name, found := strings.CutPrefix(lines.Text(), "model name"); found {
				model = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), ":"))
				break
			}
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s x %d", model, runtime.NumCPU())))
	return "cpu class " + hex.EncodeToString(sum[:6])
}

// yearSuffix is the " (2026)" a film's file name carries and its name does not.
var yearSuffix = regexp.MustCompile(` \([0-9]{4}\)$`)

// mediaDigest identifies the films by content: the sha256 of each named
// film's one original under the folder (its file name, less extension and
// year, is its name), digested together in name order. A name with no
// original, or several, is an error: the run's media is then unknown.
func mediaDigest(states map[string]fileState, names []string) (string, error) {
	sums := map[string][]string{}
	for path, state := range states {
		stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		stem = yearSuffix.ReplaceAllString(stem, "")
		sums[stem] = append(sums[stem], state.Sum)
	}
	sorted := append([]string{}, names...)
	sort.Strings(sorted)
	whole := sha256.New()
	for _, name := range sorted {
		if len(sums[name]) != 1 {
			return "", fmt.Errorf("%d originals named like one of the films", len(sums[name]))
		}
		whole.Write([]byte(sums[name][0] + "\n"))
	}
	return hex.EncodeToString(whole.Sum(nil)[:8]), nil
}

// settingsOf is the run's own settings: the page (its statement and its
// rules, by hash) and the timings it was given.
func settingsOf(set runOptions, startTimeout time.Duration) string {
	page := sha256.Sum256([]byte(recoverPageScript + sustainPageScript))
	return fmt.Sprintf("page %s; step %v; start bound %v; hold %v; up to %d streams", hex.EncodeToString(page[:6]), set.StepWait, startTimeout, set.Duration, set.MaxStreams)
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
// or "": a stream refused as a re-encode, one the log shows was warm,
// started from made film or a copy, one that ran out of film, or streams of
// differing media or quality.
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

// workerLabels are the devserver labels of a declared worker count, as
// devserver names them: "worker" alone, else "worker-1" onwards.
func workerLabels(count int) []string {
	if count == 1 {
		return []string{"worker"}
	}
	var labels []string
	for number := 1; number <= count; number++ {
		labels = append(labels, fmt.Sprintf("worker-%d", number))
	}
	return labels
}

// cgroupCores is the CPU cap the kernel holds pid to: the smallest cpu.max
// of its cgroup and every ancestor, in cores to two places, "uncapped" when
// none has one, or "unknown" when it cannot be read.
func cgroupCores(pid int) string {
	own, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "unknown"
	}
	_, path, ok := strings.Cut(strings.TrimSpace(string(own)), "::")
	if !ok {
		return "unknown"
	}
	const root = "/sys/fs/cgroup"
	least := 0.0
	for dir := filepath.Join(root, path); strings.HasPrefix(dir, root); dir = filepath.Dir(dir) {
		raw, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
		if fields := strings.Fields(string(raw)); err == nil && len(fields) == 2 && fields[0] != "max" {
			quota, err1 := strconv.ParseFloat(fields[0], 64)
			period, err2 := strconv.ParseFloat(fields[1], 64)
			if err1 == nil && err2 == nil && period > 0 && (least == 0 || quota/period < least) {
				least = quota / period
			}
		}
		if dir == root {
			break
		}
	}
	if least == 0 {
		return "uncapped"
	}
	return strconv.FormatFloat(least, 'f', 2, 64)
}

// workerCaps is each declared worker's cap as its cgroup holds it, or
// "unknown" for one devserver did not start or that is gone.
func workerCaps(workers map[string]startedProcess, labels []string) map[string]string {
	caps := map[string]string{}
	entries, err := readProc()
	for _, label := range labels {
		caps[label] = "unknown"
		if pid := workerProcess(entries, workers[label]); err == nil && pid != 0 {
			caps[label] = cgroupCores(pid)
		}
	}
	return caps
}

// capsAsDeclared is the measured cap every declared worker shares when it
// is the one declared (or nothing was declared), else "": a run whose
// workers are not held to what it says compares with nothing.
func capsAsDeclared(caps map[string]string, declared string) string {
	shared := ""
	for _, value := range caps {
		if shared != "" && value != shared {
			return ""
		}
		shared = value
	}
	if !established(shared) || (declared != "undeclared" && shared != declared) {
		return ""
	}
	return shared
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

// cpuUse is the cores each declared worker and the client used between two
// times. Workers holds only the workers read at both ends.
type cpuUse struct {
	Labels      []string
	Workers     map[string]float64
	ClientCores float64
	Seconds     float64
}

// measured says whether every declared worker was read at both ends.
func (use cpuUse) measured() bool {
	for _, label := range use.Labels {
		if _, read := use.Workers[label]; !read {
			return false
		}
	}
	return len(use.Labels) > 0
}

// workersText is each declared worker's cores, or unknown.
func (use cpuUse) workersText() string {
	var parts []string
	for _, label := range use.Labels {
		if cores, read := use.Workers[label]; read {
			parts = append(parts, fmt.Sprintf("%s %.2f cores", label, cores))
		} else {
			parts = append(parts, label+" unknown")
		}
	}
	return strings.Join(parts, ", ")
}

// useBetween reads the samples around [from, to]: the last at or before
// from and the first at or after to, for each of the declared workers.
func useBetween(samples []cpuSample, from, to time.Time, labels []string) cpuUse {
	if len(samples) < 2 {
		return cpuUse{Labels: labels}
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
		return cpuUse{Labels: labels}
	}
	use := cpuUse{Labels: labels, Workers: map[string]float64{}, Seconds: seconds}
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
	for _, label := range labels {
		before, seen := start.WorkerTicks[label]
		after, still := end.WorkerTicks[label]
		if seen && still && after >= before {
			use.Workers[label] = float64(after-before) / userHZ / seconds
		}
	}
	return use
}

// bottleneckOf names what stopped the next step, from the CPU through the
// step or hold that failed: the workers when every declared worker was
// measured at busyShare of its cap, the client when it ran at busyShare of
// its own; otherwise unknown, with what was seen. behind is the
// falling-behind warnings of the run's own streams.
func bottleneckOf(workerCap, clientCap float64, failing cpuUse, failed sustainAttempt, didFail bool, behind int) string {
	busy := failing.measured() && workerCap > 0
	for _, cores := range failing.Workers {
		busy = busy && cores >= busyShare*workerCap
	}
	switch {
	case !didFail:
		return "unknown: no step failed (the run reached --max-streams)"
	case strings.HasPrefix(failed.Reason, "play-refused-"):
		// The server's own answer: it would not admit the next stream.
		return fmt.Sprintf("admission: the server refused the next stream (%s) with %s",
			strings.TrimPrefix(sanitizeReason(failed.Reason), "play-refused-"), failing.workersText())
	case busy:
		return fmt.Sprintf("workers: each at %.0f%% or more of its %.2f-core cap through the failing step (%s); %d falling-behind warnings for this run's streams",
			busyShare*100, workerCap, failing.workersText(), behind)
	case clientCap > 0 && failing.ClientCores >= busyShare*clientCap:
		return fmt.Sprintf("client: at %.0f%% of its %.2f-core cap through the failing step", failing.ClientCores/clientCap*100, clientCap)
	default:
		return fmt.Sprintf("unknown: %s, client %.2f cores through the failing step; %d falling-behind warnings for this run's streams",
			failing.workersText(), failing.ClientCores, behind)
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
// one), or — on a loopback run — any setting, network, host or cap that
// differs or was not established. A deployment baseline is refused only
// for other settings or another network class before measuring; what a
// deployment run cannot establish is reported as not compared instead.
// Media and quality are compared once the streams have answered.
var publishedWorkers = regexp.MustCompile(`([0-9]+) worker\(s\)`)

// publishedWorkerCount is the worker count a baseline's own label and detail
// publish, or 0 when neither names one: evidence the workers field must agree with.
func publishedWorkerCount(row gateRow) int {
	for _, text := range []string{row.Label, row.Detail} {
		if match := publishedWorkers.FindStringSubmatch(text); match != nil {
			count, _ := strconv.Atoi(match[1])
			return count
		}
	}
	return 0
}

func checkBaseline(baseline gateRow, workers int, basis sustainBasis) error {
	published := publishedWorkerCount(baseline)
	switch {
	case baseline.Basis == nil || baseline.Workers == nil || baseline.Sustaining == nil:
		return fmt.Errorf("the baseline holds no sustained count with its basis: rerun it with this runner")
	case baseline.Verdict == "invalid":
		return fmt.Errorf("the baseline run was invalid (%s): rerun it", baseline.Detail)
	case published != 0 && published != *baseline.Workers:
		return fmt.Errorf("the baseline publishes %d workers in its label and detail but its workers field says %d: rerun it", published, *baseline.Workers)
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

// loneVerdict is a run's verdict with no baseline to compare: a count, never
// judged, unless its hold was shorter than the gate's, which is
// insufficient.
func loneVerdict(hold time.Duration) string {
	if hold < sustainHold {
		return "insufficient"
	}
	return "no-gate"
}

// sustainVerdict reads the ratio of two workers' sustained count to one's
// against the gate, only for a hold of the gate's full 20 minutes: a
// shorter hold is insufficient before anything else is read. A count that
// reached --max-streams is a floor: the one-worker floor makes any ratio
// meaningless, the two-worker floor makes it a floor too, which passes only
// if it already reaches the gate.
func sustainVerdict(two, one int, twoHitMax, oneHitMax bool, hold time.Duration) (string, float64) {
	ratio := 0.0
	if one > 0 {
		ratio = float64(two) / float64(one)
	}
	switch {
	case hold < sustainHold:
		return "insufficient", ratio // Held less than the gate's 20 minutes: a ratio, never a verdict.
	case one < 1 || oneHitMax:
		return "incomparable", 0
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
	labels := workerLabels(set.Workers)
	// The caps the kernel holds the declared workers to, read before the run:
	// what is compared, never only what was declared. A deployment's own log
	// names no worker process, so its caps stay unknown.
	measuredCap := "unknown"
	if len(workers) > 0 {
		measuredCap = capsAsDeclared(workerCaps(workers, labels), set.WorkerCPU)
	}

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
	declaredCPU := basis.WorkerCPU
	basis.WorkerCPU = measuredCap
	workerCap, _ := capCores(measuredCap)
	clientCap, _ := capCores(basis.ClientCPU)
	stats, tail, err := sustainPlayback(ref, ctx, sustainConfig{
		ID: "g2", TitleIDs: ids, Tokens: tokens,
		StepWaitMs: set.StepWait.Milliseconds(), StartTimeoutMs: startTimeoutMs(ref.Timeout),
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
	basis.Media, basis.Quality = "unknown", strings.Join(quality, "; ")
	states, statesErr := snapshotOriginals(set.FilmsDir)
	digest, digestErr := mediaDigest(states, set.SustainTitles[:min(set.MaxStreams, len(set.SustainTitles))])
	if statesErr == nil && digestErr == nil {
		basis.Media = "films " + digest + ": " + strings.Join(media, "; ")
	}
	sustained := sustainedCount(stats.Holds, set.Duration.Milliseconds())
	hitMax := sustained > 0 && sustained == set.MaxStreams
	playbacks := map[string]bool{}
	for _, stream := range stats.Streams {
		playbacks[stream.PlaybackID] = true
	}
	versions := outputVersions(records, playbacks)
	basis.Engine = "unknown"
	if len(versions) == 1 {
		basis.Engine = "output version " + versions[0]
	}
	behind := behindWarnings(records, from, playbacks)
	failing, failed := failedAttempt(stats, sustained)
	use := useBetween(samples, millisTime(failing.StartAt), millisTime(failing.EndAt), labels)
	whole := cpuUse{Labels: labels}
	if len(samples) > 1 {
		whole = useBetween(samples, samples[0].At, samples[len(samples)-1].At, labels)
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
	bottleneck := bottleneckOf(workerCap, clientCap, use, failing, failed, behind)
	// The structured limit evidence a later run reads back by name: the
	// bottleneck kind, this run's logged refusal and cause, and each
	// worker's logged capacity across the whole log.
	row.Bottleneck = bottleneckKind(bottleneck)
	row.WorkerCapacity = workerCapacities(records)
	titlesInRun := map[string]bool{}
	for _, id := range ids {
		titlesInRun[id] = true
	}
	row.Refused, row.RefusedCause = refusalEvidence(records, from, titlesInRun)
	if row.Refused == "" {
		for _, attempt := range append(append([]sustainAttempt{}, stats.Steps...), stats.Holds...) {
			if reason, refusedPlay := strings.CutPrefix(attempt.Reason, "play-refused-"); refusedPlay && !attempt.OK {
				row.Refused, row.RefusedCause = sanitizeRefusal(reason), "unknown"
				break
			}
		}
	}
	moves := 0
	for _, stream := range stats.Streams {
		moves += stream.Moves
	}
	parts := []string{
		fmt.Sprintf("%s: sustained %d streams for %v", capsText(set.Workers, basis), sustained, set.Duration),
		fmt.Sprintf("stream moves %d", moves),
		"steps " + strings.Join(steps, ", "),
		"holds " + strings.Join(holds, ", "),
		"media " + basis.Media, "quality " + basis.Quality, "engine " + basis.Engine,
		"worker cap declared " + declaredCPU + ", held by the kernel to " + orUnknown(measuredCap),
		"bottleneck " + bottleneck,
		capacitiesText(row.WorkerCapacity),
		fmt.Sprintf("whole run: %s, client %.2f cores over %.0f s; falling-behind warnings for this run's streams %d",
			whole.workersText(), whole.ClientCores, whole.Seconds, behind),
	}
	if hitMax {
		parts = append(parts, fmt.Sprintf("reached --max-streams %d: the count is a floor", set.MaxStreams))
	}
	why := invalidReason(stats, records, media, quality)
	switch {
	case set.Rig:
		why = "rig" // Workers that misstate their capacity measure no capacity.
	case why != "":
	case len(workers) > 0 && !sameLabels(workers, labels):
		why = "workers-not-as-declared"
	case len(workers) > 0 && measuredCap == "":
		why = "worker-cap-not-as-declared"
	case statesErr != nil || digestErr != nil:
		why = "media-unidentified"
	case len(versions) != 1:
		why = "mixed-output-versions"
	}
	switch {
	case why != "":
		row.Verdict = "invalid"
		zero := 0
		row.Sustaining = &zero
		parts = append(parts, "invalid: "+sanitizeReason(why)+" — this run measured no like-for-like conversion capacity")
	case !hasBaseline:
		row.Verdict = loneVerdict(set.Duration)
	case hasBaseline:
		baseBasis := *baseline.Basis
		hard, soft, compared := compareBases(basis, baseBasis, true)
		if len(hard) > 0 {
			row.Verdict = "incomparable"
			parts = append(parts, "baseline refused: it differs in "+strings.Join(hard, ", "))
			break
		}
		two, one, twoMax, oneMax := sustained, *baseline.Sustaining, hitMax, baseline.HitMax
		if set.Workers == 1 {
			two, one, twoMax, oneMax = one, two, oneMax, twoMax
		}
		verdict, ratio := sustainVerdict(two, one, twoMax, oneMax, set.Duration)
		// The ratio always publishes; a cpu-scaling verdict only when neither
		// count was bounded by an admission estimate below the real cpu.
		limit := cpuScalingLimit(row, baseline)
		if limit != "" && (verdict == "pass" || verdict == "miss") {
			verdict = "incomparable"
		}
		row.Verdict = verdict
		if verdict != "incomparable" || ratio > 0 {
			row.Ratio = &ratio
		}
		parts = append(parts, fmt.Sprintf("baseline %s: sustained %d; two workers %d against one worker %d: ratio %.2f against %.1f (%s)",
			capsText(*baseline.Workers, baseBasis), *baseline.Sustaining, two, one, ratio, sustainGate, verdict))
		parts = append(parts, comparabilityText(compared, soft, limit))
	}
	if set.Duration < sustainHold {
		parts = append(parts, fmt.Sprintf("held %v, under the gate's %v", set.Duration, sustainHold))
	}
	if row.Verdict != "invalid" && !set.Rig {
		var note string
		row.Verdict, note = deploymentVerdict(set, row.Verdict)
		if note != "" {
			parts = append(parts, note)
		}
	}
	row.Detail = strings.Join(parts, "; ")
	return row, []string{tail}, nil
}

// sameLabels says whether the workers devserver started are exactly the
// declared ones.
func sameLabels(workers map[string]startedProcess, labels []string) bool {
	if len(workers) != len(labels) {
		return false
	}
	for _, label := range labels {
		if _, found := workers[label]; !found {
			return false
		}
	}
	return true
}

func orUnknown(value string) string {
	if value == "" {
		return "not what was declared, or not one cap"
	}
	return value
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
