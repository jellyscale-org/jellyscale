// The sustain gate: one worker against two, the same films, the same
// per-stream statement, the same client machine. Players step up until
// the first rebuffers, then the highest sustaining step is held for the
// run's duration. One invocation measures the deployment as it stands —
// the operator declares its worker count and each worker's CPU cap, runs
// it once per count, and hands the first run's results to the second with
// --baseline-results, which is where the ratio against 1.8× is read. The
// bottleneck is read from the machines themselves: each worker's CPU
// (its process tree's kernel accounting, ffmpeg included) against its
// cap, the client's against one core, and the falling-behind warnings
// the server's own log recorded meanwhile.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// cpuSample is one process tree's CPU accounting at one instant.
type cpuSample struct {
	WorkerTicks map[string]int64 // Worker label -> ticks (tree included).
	ClientTicks int64            // The browser driver's tree.
	At          time.Time
	OK          bool
}

// sampleCPU reads the trees now: the workers devserver named by pid, and
// the browser driver (node and the browser under it).
func sampleCPU(workerPIDs map[string]int, clientPID int) cpuSample {
	sample := cpuSample{WorkerTicks: map[string]int64{}}
	entries, err := readProc()
	if err != nil {
		return sample
	}
	sample.At = time.Now()
	sample.OK = true
	for label, startedPID := range workerPIDs {
		if pid := workerProcess(entries, startedPID); pid != 0 {
			sample.WorkerTicks[label] = cpuTicks(entries, pid)
		}
	}
	if clientPID != 0 {
		sample.ClientTicks = cpuTicks(entries, clientPID)
	}
	return sample
}

// cpuPercents turns two samples into use: per-worker cores as a percent
// of the declared cap (nil when undeclared), and each side in cores.
func cpuPercents(capCores float64, hasCap bool, before, after cpuSample) (workerCores, clientCores float64, pctOfCap *float64) {
	if !before.OK || !after.OK || after.At.Before(before.At) {
		return 0, 0, nil
	}
	elapsed := after.At.Sub(before.At).Seconds()
	if elapsed <= 0 {
		return 0, 0, nil
	}
	const ticksPerSecond = 100.0 // USER_HZ on the hosts this runs on.
	var workerDelta int64
	workers := 0
	for label, ticks := range after.WorkerTicks {
		if start, seen := before.WorkerTicks[label]; seen && ticks >= start {
			workerDelta += ticks - start
			workers++
		}
	}
	clientDelta := after.ClientTicks - before.ClientTicks
	if clientDelta < 0 {
		clientDelta = 0
	}
	clientCores = float64(clientDelta) / ticksPerSecond / elapsed
	if workers == 0 {
		return 0, clientCores, nil
	}
	workerCores = float64(workerDelta) / ticksPerSecond / elapsed / float64(workers)
	if hasCap && capCores > 0 {
		pct := workerCores / capCores * 100
		pctOfCap = &pct
	}
	return workerCores, clientCores, pctOfCap
}

// parseCapCores reads a declared per-worker cap ("1", "2.72") as cores.
// "undeclared" and "uncapped" name the absence of one.
func parseCapCores(text string) (float64, bool) {
	cores, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || cores <= 0 {
		return 0, false
	}
	return cores, true
}

// bottleneckDecision names what held the streams back, from the workers'
// share of their cap, the client's share of a core, and the server log's
// falling-behind warnings. It only ever claims what the numbers show.
func bottleneckDecision(pctOfCap *float64, workerCores, clientCores float64, fallingBehind int) string {
	switch {
	case pctOfCap != nil && *pctOfCap >= 80:
		if fallingBehind > 0 {
			return fmt.Sprintf("workers cpu-bound at %.0f%% of cap and falling behind (%d log warnings)", *pctOfCap, fallingBehind)
		}
		return fmt.Sprintf("workers cpu-bound at %.0f%% of cap", *pctOfCap)
	case fallingBehind > 0:
		return fmt.Sprintf("conversion falling behind real time (%d log warnings); cpu not saturated", fallingBehind)
	case clientCores > workerCores && clientCores >= 1:
		return fmt.Sprintf("client-bound: the reference player used %.1f core(s) against the workers' %.1f", clientCores, workerCores)
	case pctOfCap != nil:
		return fmt.Sprintf("undetermined: workers at %.0f%% of cap, no falling-behind warnings", *pctOfCap)
	default:
		return "undetermined: per-worker cpu unmeasured here; no falling-behind warnings"
	}
}

// loadBaseline reads an earlier run's sustained count for the other worker
// count out of its results.json.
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
		if gate.ID == "g2-sustain" && gate.Sustaining != nil {
			return gate, true, nil
		}
	}
	return gateRow{}, false, fmt.Errorf("--baseline-results %s holds no g2-sustain count: run the other worker count first", path)
}

// buildSustainRow strikes the gate's account from one sizing run: the
// sustaining count against the steps attempted, the rebuffers beside it,
// and — with a baseline from the other worker count — the ratio against
// 1.8× as the verdict. Percentiles are meaningless here and stay empty.
func buildSustainRow(set runOptions, stats sustainStats, baseline gateRow, hasBaseline bool, cpu string, fallingBehind int, distinctFilms, tokens int) gateRow {
	failures := map[string]int{}
	attempts := stats.Attempted
	switch {
	case stats.Reason == "timeout" && attempts == 0:
		attempts = 1
		failures["timeout"]++
	case stats.FailKind != "":
		failures[sanitizeReason(stats.FailKind)]++
	}
	if stats.HoldRebuffers > 0 {
		attempts++
		failures["rebuffer-during-hold"]++
	}
	if attempts < stats.Sustaining {
		attempts = stats.Sustaining
	}
	failedList := []failureCount{}
	failedTotal := 0
	for reason, count := range failures {
		failedList = append(failedList, failureCount{Reason: reason, Count: count})
		failedTotal += count
	}
	sort.Slice(failedList, func(first, second int) bool {
		if failedList[first].Count != failedList[second].Count {
			return failedList[first].Count > failedList[second].Count
		}
		return failedList[first].Reason < failedList[second].Reason
	})

	row := gateRow{
		ID:       "g2-sustain",
		Label:    fmt.Sprintf("G2 sustained streams (%d worker(s), cpu %s per worker)", set.Workers, set.WorkerCPU),
		Evidence: evidenceLabel,
		Attempts: attempts, OK: stats.Sustaining, Failed: failedList,
		Verdict: "no-gate",
	}
	if attempts > 0 {
		row.FailedShare = float64(failedTotal) / float64(attempts)
		if row.FailedShare > 1 {
			row.FailedShare = 1
		}
	}
	sustaining := stats.Sustaining
	row.Sustaining = &sustaining
	workers := set.Workers
	row.Workers = &workers
	row.CPUCap = set.WorkerCPU

	parts := []string{
		fmt.Sprintf("workers %d; cpu per worker %s", set.Workers, set.WorkerCPU),
		fmt.Sprintf("sustaining %d streams (attempted %d, distinct films %d, devices %d)", stats.Sustaining, stats.Attempted, distinctFilms, tokens),
		fmt.Sprintf("rebuffers step %d, hold %d; stalled errors %d; fatal streams %d", stats.StepRebuffers, stats.HoldRebuffers, stats.StalledErrors, stats.FatalStreams),
		fmt.Sprintf("falling-behind log warnings %d", fallingBehind),
		cpu,
	}
	if stats.HitMax {
		parts = append(parts, fmt.Sprintf("hit --max-streams %d without a rebuffer: the count is a floor, not a ceiling", set.MaxStreams))
	}
	if hasBaseline && baseline.Workers != nil && *baseline.Workers != set.Workers && baseline.Sustaining != nil && *baseline.Sustaining > 0 {
		ratio := float64(stats.Sustaining) / float64(*baseline.Sustaining)
		row.Ratio = &ratio
		if ratio >= 1.8 {
			row.Verdict = "pass"
		} else {
			row.Verdict = "miss"
		}
		parts = append(parts, fmt.Sprintf("baseline %d worker(s) sustained %d; ratio %.2f against 1.8", *baseline.Workers, *baseline.Sustaining, ratio))
	} else if hasBaseline {
		parts = append(parts, "baseline named the same worker count; no ratio taken")
	}
	row.Detail = strings.Join(parts, "; ")
	return row
}

// runSustainGate sizes the deployment and holds the sustaining step.
func runSustainGate(ctx context.Context, ref *player, set runOptions, tokens []string, titleIDs map[string]string, baseline gateRow, hasBaseline bool) (gateRow, []string, error) {
	var ids []string
	for _, name := range set.SustainTitles {
		ids = append(ids, titleIDs[name])
	}
	fallingBefore := 0
	pidsByLabel := map[string]int{}
	if text, err := readLogs(set.Logs); err == nil {
		fallingBefore = countFallingBehind(text)
		pidsByLabel = workerPIDs(text)
	}

	var holdStart, holdEnd cpuSample
	clientPID := 0
	onPhase := func(phase string, sustaining int, nodePID int) {
		clientPID = nodePID
		switch phase {
		case "hold":
			holdStart = sampleCPU(pidsByLabel, nodePID)
		case "done":
			holdEnd = sampleCPU(pidsByLabel, nodePID)
		}
	}
	stats, tail, err := ref.sustain(ctx, sustainConfig{
		ID: "g2", TitleIDs: ids, Tokens: tokens,
		StepWaitMs: set.StepWait.Milliseconds(), StartTimeoutMs: startTimeoutMs(ref.timeout),
		MaxStreams: set.MaxStreams, HoldMs: set.Duration.Milliseconds(),
	}, onPhase)
	if err != nil {
		return gateRow{}, []string{tail}, err
	}
	if !holdEnd.OK {
		holdEnd = sampleCPU(pidsByLabel, clientPID)
	}

	falling := 0
	if text, readErr := readLogs(set.Logs); readErr == nil {
		falling = countFallingBehind(text) - fallingBefore
		if falling < 0 {
			falling = 0
		}
	}
	capCores, hasCap := parseCapCores(set.WorkerCPU)
	workerCores, clientCores, pctOfCap := cpuPercents(capCores, hasCap, holdStart, holdEnd)
	var cpuText string
	if holdStart.OK && holdEnd.OK && len(holdStart.WorkerTicks) > 0 {
		if pctOfCap != nil {
			cpuText = fmt.Sprintf("cpu workers %.1f%% of cap (%.2f core(s) each), client %.1f core(s)", *pctOfCap, workerCores, clientCores)
		} else {
			cpuText = fmt.Sprintf("cpu workers %.2f core(s) each (cap %s), client %.1f core(s)", workerCores, set.WorkerCPU, clientCores)
		}
	} else {
		cpuText = fmt.Sprintf("cpu workers unmeasured here (cap %s), client %.1f core(s)", set.WorkerCPU, clientCores)
	}
	cpuText = "bottleneck: " + bottleneckDecision(pctOfCap, workerCores, clientCores, falling) + "; " + cpuText

	distinct := map[string]bool{}
	for _, id := range ids {
		distinct[id] = true
	}
	row := buildSustainRow(set, stats, baseline, hasBaseline, cpuText, falling, len(distinct), len(tokens))
	return row, []string{tail}, nil
}
