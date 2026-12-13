// What a run measured, and how it is written down: every gate counts its
// attempts, its successes and its failures by reason, and takes its
// percentiles over the successes alone with the failed share beside them, so
// a failed start is never read as a fast one. A timeout is a failure; its
// value never enters a percentile.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"jellyscale/internal/stress"
)

// evidenceLabel says what the browser measurements are: a stand-in player in
// a test browser, standing in for a client app until Octave Web reports its
// own first frame. Every gate row carries it so no number is read as more.
const evidenceLabel = "reference-player evidence"

// rigLabel marks everything measured against a devserver started with
// -rig-slow-worker, whose workers misstate their capacity on purpose: it
// exercises the runner, and is never exit evidence.
const rigLabel = "rig: forced frontier, not exit evidence"

// rigMarker is the line devserver prints when that rig is on.
const rigMarker = "rig-slow-worker: on"

// unverifiedVerdict replaces a gate verdict read from a log that cannot show
// the deployment is not the slow-worker rig: a collected deployment log
// carries no devserver pid lines, so the rig's marker being absent from it
// proves nothing. The measured verdict stays in the row's detail.
const unverifiedVerdict = "unverified-deployment"

// failureCount is one refusal reason and how often a gate met it.
type failureCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// refusalVocabulary is the refusal vocabulary the target's contract published
// when this run began. A reason reaches the results only through it: anything
// else a server or a player said is recorded as unknown, so no answer text —
// a title, a link, a credential — can travel into a published result.
var refusalVocabulary map[string]bool

// pilotReasons are the runner's own failure codes, never the server's: a
// start past its bound, a player that could not play, and a cold start the
// server did not convert.
var pilotReasons = map[string]bool{
	"timeout": true, "player-error": true, "player-unavailable": true,
	"hls-unavailable": true, "not-a-conversion": true,
	// The recovery gate's own codes: the holder could not be found or
	// killed, the playback could not continue, or a confirmation missed.
	"holder-not-found": true, "kill-failed": true, "no-spare-capacity": true,
	"source-unreachable": true, "no-resume": true, "position-drift": true,
	"audio-mismatch": true, "subtitle-mismatch": true, "not-hls": true,
	"audio-not-playing": true, "takeover-unproven": true, "not-a-reencode": true,
	"buffer-covered": true, "kill-not-needed": true, "frontier-not-reached": true,
	"stalled-before-kill": true, "film-too-short": true, "frontier-wait": true,
	"stall-unmeasured": true, "seek-or-jump": true,
	"subtitle-baseline-not-served": true, "subtitle-baseline-no-subtitle-link": true,
	"subtitle-baseline-empty": true,
	// The sustain gate's own codes.
	"rebuffer": true, "start-timeout": true, "rebuffer-during-hold": true, "fatal": true,
	"warm": true, "copy": true, "never-started": true, "made-before": true, "cached-start": true,
	"mixed-media-or-quality": true, "rig": true, "worker-cap-not-as-declared": true,
	"media-unidentified": true, "workers-not-as-declared": true, "mixed-output-versions": true,
}

// reasonPrefixes are the gates' own namings of whose failure a reason is;
// what follows must still be a contract reason or a pilot code.
var reasonPrefixes = []string{"play-refused-", "a-play-", "a-report-", "b-"}

// sanitizeReason admits a reason into the results only if it is in the
// contract's vocabulary (behind at most one of the gates' prefixes), is one
// of the pilot's own codes, or is a bare status code the pilot generated.
// Everything else becomes unknown.
func sanitizeReason(reason string) string {
	if reason == "" {
		return "unknown"
	}
	for _, prefix := range reasonPrefixes {
		if strings.HasPrefix(reason, prefix) {
			rest := strings.TrimPrefix(reason, prefix)
			if refusalVocabulary[rest] || pilotReasons[rest] {
				return reason
			}
			return prefix + "unknown"
		}
	}
	if refusalVocabulary[reason] || pilotReasons[reason] || strings.HasPrefix(reason, "status-") {
		return reason
	}
	return "unknown"
}

// sanitizeRefusal admits a bare server refusal reason (no gate prefix) into
// a detail or a result: the vocabulary, or unknown.
func sanitizeRefusal(reason string) string {
	if refusalVocabulary[reason] {
		return reason
	}
	return "unknown"
}

// gateRow is one gate's published account: how often it was tried, how often
// it succeeded, why it failed when it did, and the percentiles of the
// successes against the gate's threshold, when there is one.
type gateRow struct {
	ID       string         `json:"id"`
	Label    string         `json:"label"`
	Evidence string         `json:"evidence,omitempty"`
	GateMs   *int64         `json:"gateMs"`
	Delivery string         `json:"delivery,omitempty"`
	Attempts int            `json:"attempts"`
	OK       int            `json:"ok"`
	Failed   []failureCount `json:"failed"`
	// Apart are attempts that are neither samples nor failures, reported
	// on their own: a recovery trial the buffer covered, say.
	Apart       []failureCount `json:"reportedApart,omitempty"`
	FailedShare float64        `json:"failedShare"`
	P50Ms       *int64         `json:"p50Ms"`
	P95Ms       *int64         `json:"p95Ms"`
	MaxMs       *int64         `json:"maxMs"`
	Verdict     string         `json:"verdict"`
	Detail      string         `json:"detail,omitempty"`
	// The sustain gate's counts, named so a later run can read the other
	// worker count's number out of this run's file and take the ratio.
	Sustaining *int          `json:"sustainingStreams,omitempty"`
	HitMax     bool          `json:"hitMaxStreams,omitempty"`
	Workers    *int          `json:"workers,omitempty"`
	Basis      *sustainBasis `json:"basis,omitempty"`
	Ratio      *float64      `json:"ratioTwoToOne,omitempty"`
	// What limited the run, as structured evidence a later run reads back by
	// name: the bottleneck kind, the refusal that bounded it and its cause,
	// and each worker's logged capacity. A row written before these were
	// recorded carries none of them.
	Bottleneck     string           `json:"bottleneck,omitempty"`
	Refused        string           `json:"refused,omitempty"`
	RefusedCause   string           `json:"refusedCause,omitempty"`
	WorkerCapacity []workerCapacity `json:"workerCapacity,omitempty"`
}

// workerCapacity is one worker's logged conversion capacity: its figure, where
// it came from and the processors it may use, from its "transcode capacity"
// start line as any "transcode capacity moved" line later revised it.
type workerCapacity struct {
	Worker     string  `json:"worker,omitempty"`
	Cores      float64 `json:"cores"`
	Source     string  `json:"source"`
	Processors float64 `json:"processors,omitempty"`
}

// gateAccum gathers one gate's attempts before its row is struck.
type gateAccum struct {
	id         string
	label      string
	gateMs     *int64
	detail     string
	attempts   int
	samples    []time.Duration
	failures   map[string]int
	apartBy    map[string]int
	deliveries map[string]bool
}

func newGate(id, label string, gateMs *int64) *gateAccum {
	return &gateAccum{id: id, label: label, gateMs: gateMs, failures: map[string]int{}, apartBy: map[string]int{}, deliveries: map[string]bool{}}
}

// delivered notes how the server sent one attempt: the row publishes it, so
// a cold row that quietly played as a file cannot pose as a conversion.
func (gate *gateAccum) delivered(delivery string) {
	if delivery != "" {
		gate.deliveries[delivery] = true
	}
}

// ok records one success measured at duration. Only these are sampled.
func (gate *gateAccum) ok(duration time.Duration) {
	gate.attempts++
	gate.samples = append(gate.samples, duration)
}

// fail records one attempt that produced nothing to measure, by its reason:
// a refusal, a player failure, or a timeout past the start bound. The reason
// is admitted only through the contract's vocabulary.
func (gate *gateAccum) fail(reason string) {
	gate.attempts++
	gate.failures[sanitizeReason(reason)]++
}

// apart records one attempt that is neither a sample nor a failure, by its
// reason, reported on its own and never in the failed share.
func (gate *gateAccum) apart(reason string) {
	gate.attempts++
	gate.apartBy[sanitizeReason(reason)]++
}

// counted turns reason counts into a list, the most frequent first.
func counted(counts map[string]int) []failureCount {
	list := []failureCount{}
	for reason, count := range counts {
		list = append(list, failureCount{Reason: reason, Count: count})
	}
	sort.Slice(list, func(first, second int) bool {
		if list[first].Count != list[second].Count {
			return list[first].Count > list[second].Count
		}
		return list[first].Reason < list[second].Reason
	})
	return list
}

// row strikes the gate's account: percentiles over the successes alone, the
// failed share beside them, and the verdict against the gate's threshold. A
// gate with no threshold is reported, never judged.
func (gate *gateAccum) row() gateRow {
	row := gateRow{
		ID: gate.id, Label: gate.label, Evidence: evidenceLabel, GateMs: gate.gateMs,
		Attempts: gate.attempts, OK: len(gate.samples), Failed: counted(gate.failures), Detail: gate.detail,
	}
	if len(gate.apartBy) > 0 {
		row.Apart = counted(gate.apartBy)
	}
	failed := 0
	for _, count := range gate.failures {
		failed += count
	}
	if len(gate.deliveries) > 0 {
		names := make([]string, 0, len(gate.deliveries))
		for delivery := range gate.deliveries {
			names = append(names, delivery)
		}
		sort.Strings(names)
		row.Delivery = strings.Join(names, ",")
	}
	if gate.attempts > 0 {
		row.FailedShare = float64(failed) / float64(gate.attempts)
	}
	if len(gate.samples) > 0 {
		p50 := stress.Percentile(gate.samples, 50).Milliseconds()
		p95 := stress.Percentile(gate.samples, 95).Milliseconds()
		fastest := stress.Percentile(gate.samples, 100).Milliseconds()
		row.P50Ms, row.P95Ms, row.MaxMs = &p50, &p95, &fastest
	}
	switch {
	case gate.attempts == 0:
		row.Verdict = "not-run"
	case gate.gateMs == nil:
		row.Verdict = "no-gate"
	case row.P95Ms != nil && *row.P95Ms <= *gate.gateMs:
		row.Verdict = "pass"
	default:
		row.Verdict = "miss"
	}
	return row
}

func millis(milliseconds int64) *int64 { return &milliseconds }

func millisecondsOf(value *int64) string {
	if value == nil {
		return "-"
	}
	return fmt.Sprint(*value)
}

// check is one privacy, hard-limit or originals question and its answer. A
// not-run check says why it was not asked; nothing is quietly passed.
type check struct {
	ID     string `json:"id"`
	Status string `json:"status"` // pass, fail, or not-run.
	Detail string `json:"detail"`
}

// report is everything one run writes: the gates' rows and the checks'
// answers, and nothing a credential or a link could be read from.
type report struct {
	Target    string    `json:"targetNetwork"` // A class (networkClass), never the address.
	StartedAt string    `json:"startedAt"`
	Evidence  string    `json:"evidence"`
	Rig       string    `json:"rig,omitempty"`
	Gates     []gateRow `json:"gates"`
	Checks    []check   `json:"checks"`
}

// write puts results.json and summary.md in dir, and names them.
func (rep report) write(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "results.json"), append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "summary.md"), []byte(rep.markdown()), 0o644)
}

// markdown is the summary beside the machine-readable results: the same
// numbers in reading order, every row labelled for what measured it.
func (rep report) markdown() string {
	var out strings.Builder
	out.WriteString("# Pilot measurements\n\n")
	fmt.Fprintf(&out, "Target network: %s. Started: %s.\n\n", rep.Target, rep.StartedAt)
	if rep.Rig != "" {
		fmt.Fprintf(&out, "**%s.** The workers were set to misstate their capacity; nothing below is a gate measurement.\n\n", rep.Rig)
	}
	fmt.Fprintf(&out, "Every browser timing here is %s: measurements from the stand-in player, not a client app.\n\n", evidenceLabel)
	out.WriteString("| Gate | Gate (ms) | Delivery | Attempts | Ok | Failed | Failed share | p50 (ms) | p95 (ms) | Max (ms) | Verdict |\n")
	out.WriteString("|---|---:|:---|---:|---:|---:|---:|---:|:---|---|\n")
	for _, gate := range rep.Gates {
		failed := 0
		for _, each := range gate.Failed {
			failed += each.Count
		}
		delivery := gate.Delivery
		if delivery == "" {
			delivery = "-"
		}
		fmt.Fprintf(&out, "| %s | %s | %s | %d | %d | %d | %.0f%% | %s | %s | %s | %s |\n",
			gate.Label, millisecondsOf(gate.GateMs), delivery, gate.Attempts, gate.OK, failed,
			gate.FailedShare*100, millisecondsOf(gate.P50Ms), millisecondsOf(gate.P95Ms),
			millisecondsOf(gate.MaxMs), gate.Verdict)
	}
	out.WriteString("\nFailures by reason:\n\n")
	anyFailure := false
	for _, gate := range rep.Gates {
		for _, each := range gate.Failed {
			anyFailure = true
			fmt.Fprintf(&out, "- %s: %s x%d\n", gate.ID, each.Reason, each.Count)
		}
	}
	if !anyFailure {
		out.WriteString("- none\n")
	}
	anyApart := false
	for _, gate := range rep.Gates {
		for _, each := range gate.Apart {
			if !anyApart {
				out.WriteString("\nReported apart (neither samples nor failures):\n\n")
				anyApart = true
			}
			fmt.Fprintf(&out, "- %s: %s x%d\n", gate.ID, each.Reason, each.Count)
		}
	}
	anyDetail := false
	for _, gate := range rep.Gates {
		if gate.Detail != "" {
			anyDetail = true
		}
	}
	if anyDetail {
		out.WriteString("\nGate details:\n\n")
		for _, gate := range rep.Gates {
			if gate.Detail != "" {
				fmt.Fprintf(&out, "- %s: %s\n", gate.ID, gate.Detail)
			}
		}
	}
	out.WriteString("\nChecks:\n\n")
	for _, each := range rep.Checks {
		fmt.Fprintf(&out, "- %s: %s", each.ID, each.Status)
		if each.Detail != "" {
			fmt.Fprintf(&out, " — %s", each.Detail)
		}
		out.WriteString("\n")
	}
	out.WriteString("\nPercentiles are over successful attempts only; failed attempts are counted separately and never count as fast.\n")
	return out.String()
}
