// The startup and resume gates: what is played, in which order, and against
// which threshold each measured start is read. Measurements only — a gate
// row records what happened; whether a release may claim from it is the
// reader's judgement, published beside the failed share.
package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// startTimeoutMs is a measured start's bound in the browser: past it the
// start is failed, and its bound is never read as its time.
func startTimeoutMs(timeout time.Duration) int64 {
	return timeout.Milliseconds()
}

// randomBetween is a uniform pick in [low, high] from the machine's own
// randomness, the way a viewer's stopping place is nobody's choosing.
func randomBetween(low, high int64) (int64, error) {
	if high <= low {
		return low, nil
	}
	pick, err := rand.Int(rand.Reader, big.NewInt(high-low))
	if err != nil {
		return 0, err
	}
	return low + pick.Int64(), nil
}

// runStartupGate plays the direct, cold-conversion and warm-conversion paths
// and returns their rows. Each path is warmed once uncounted — for the cold
// path there is no warming, because every start is a title never played —
// then measured starts times in the reference player.
func runStartupGate(ctx context.Context, api *client, ref *player, set runOptions, token string, titleIDs map[string]string) ([]gateRow, []string, error) {
	var rows []gateRow
	var scanTexts []string

	directID := titleIDs[set.Direct]
	warm := newGate("g1-direct", "G1 direct play (warm)", millis(2000))
	directJobs := makeJobs("direct", set.Starts, extraWarmup, directID, token, ref.timeout)
	outcomes, tail, err := ref.play(ctx, directJobs)
	if err != nil {
		return nil, scanTexts, err
	}
	scanTexts = append(scanTexts, tail)
	accountOutcomes(warm, outcomes, "direct-warmup", false)
	rows = append(rows, warm.row())

	coldIDs := make([]string, 0, set.Starts)
	for _, name := range set.ColdTitles {
		coldIDs = append(coldIDs, titleIDs[name])
	}
	cold := newGate("g1-cold-conversion", "G1 cold conversion (fresh copy per start)", millis(8000))
	coldJobs := make([]playJob, 0, len(coldIDs))
	for index, titleID := range coldIDs {
		coldJobs = append(coldJobs, playJob{
			ID: fmt.Sprintf("cold-%d", index), TitleID: titleID, Token: token, TimeoutMs: startTimeoutMs(ref.timeout),
		})
	}
	outcomes, tail, err = ref.play(ctx, coldJobs)
	if err != nil {
		return nil, scanTexts, err
	}
	scanTexts = append(scanTexts, tail)
	accountOutcomes(cold, outcomes, "", true)
	rows = append(rows, cold.row())

	conversionID := titleIDs[set.Conversion]
	warmed := newGate("g1-warm-conversion", "G1 warm conversion (reported, no gate)", nil)
	conversionJobs := makeJobs("conversion", set.Starts, extraWarmup, conversionID, token, ref.timeout)
	outcomes, tail, err = ref.play(ctx, conversionJobs)
	if err != nil {
		return nil, scanTexts, err
	}
	scanTexts = append(scanTexts, tail)
	accountOutcomes(warmed, outcomes, "conversion-warmup", false)
	rows = append(rows, warmed.row())

	return rows, scanTexts, nil
}

const extraWarmup = "warmup"

// makeJobs is prefix's measured starts at one title, preceded by one warmup
// start whose outcome the caller does not count.
func makeJobs(prefix string, starts int, warmupID, titleID, token string, timeout time.Duration) []playJob {
	jobs := []playJob{{
		ID: prefix + "-" + warmupID, TitleID: titleID, Token: token, TimeoutMs: startTimeoutMs(timeout),
	}}
	for index := 0; index < starts; index++ {
		jobs = append(jobs, playJob{
			ID: fmt.Sprintf("%s-%d", prefix, index), TitleID: titleID, Token: token, TimeoutMs: startTimeoutMs(timeout),
		})
	}
	return jobs
}

// accountOutcomes counts outcomes into gate, skipping the warmup start
// without counting it as an attempt. With mustConvert, a start the server
// did not send as a conversion (HLS) fails as not-a-conversion however fast
// it presented: the cold path proves nothing by playing a file.
func accountOutcomes(gate *gateAccum, outcomes []playOutcome, skipID string, mustConvert bool) {
	for _, outcome := range outcomes {
		if skipID != "" && outcome.ID == skipID {
			continue
		}
		if strings.HasSuffix(outcome.ID, "-"+extraWarmup) || outcome.ID == extraWarmup {
			continue
		}
		gate.delivered(outcome.Delivery)
		if !outcome.OK {
			gate.fail(outcome.Reason)
			continue
		}
		if mustConvert && outcome.Delivery != "hls" {
			gate.fail("not-a-conversion")
			continue
		}
		gate.ok(time.Duration(outcome.Ms) * time.Millisecond)
	}
}

// runResumeGate is the paired cross-device trial: device A plays to a place
// nobody chose and waits for the server to keep it, then device B — a second
// credential of the same person — presses Play with no start of its own, and
// the distance between where B's first frame lands and where A's last
// acknowledged report put the place is the measurement, against 5 s.
func runResumeGate(ctx context.Context, api *client, ref *player, set runOptions, tokenA, tokenB string, titleIDs map[string]string) (gateRow, []string, error) {
	gate := newGate("g4-resume", "G4 cross-device resume (paired trials)", millis(5000))
	var scanTexts []string
	titleID := titleIDs[set.ResumeTitle]
	var lastAcked int64 = -1
	for trial := 0; trial < set.ResumeTrials; trial++ {
		started, reason, _, err := api.play(ctx, tokenA, titleID, nil, []string{"file", "hls"})
		if err != nil {
			return gate.row(), scanTexts, err
		}
		if reason != "" {
			gate.fail("a-play-" + reason)
			continue
		}
		lengthMs := started.LengthMs
		if lengthMs <= 0 {
			lengthMs = 30 * 60 * 1000
		}
		low := lengthMs / 10
		high := lengthMs * 9 / 10
		positionMs, err := randomBetween(low, high)
		if err != nil {
			return gate.row(), scanTexts, err
		}
		// A place the server already keeps moves nothing: keep each
		// trial's report a real move from the last acknowledged one.
		if lastAcked >= 0 && positionMs-lastAcked <= 2000 && lastAcked-positionMs <= 2000 {
			positionMs += 30_000
			if positionMs > high {
				positionMs = high
			}
		}
		reportReason, status, err := api.report(ctx, tokenA, started.ID, positionMs, true)
		if err != nil {
			api.end(ctx, tokenA, started.ID)
			return gate.row(), scanTexts, err
		}
		if status != 204 {
			gate.fail("a-report-" + refusalOr(reportReason, status))
			api.end(ctx, tokenA, started.ID)
			continue
		}
		lastAcked = positionMs

		outcomes, tail, err := ref.play(ctx, []playJob{{
			ID: fmt.Sprintf("resume-%d", trial), TitleID: titleID, Token: tokenB, TimeoutMs: startTimeoutMs(ref.timeout),
		}})
		scanTexts = append(scanTexts, tail)
		api.end(ctx, tokenA, started.ID)
		if err != nil {
			return gate.row(), scanTexts, err
		}
		if len(outcomes) != 1 {
			gate.fail("b-player-error")
			continue
		}
		outcome := outcomes[0]
		gate.delivered(outcome.Delivery)
		if !outcome.OK {
			gate.fail("b-" + refusalOr(outcome.Reason, 0))
			continue
		}
		difference := outcome.PositionMs - lastAcked
		if difference < 0 {
			difference = -difference
		}
		gate.ok(time.Duration(difference) * time.Millisecond)
	}
	return gate.row(), scanTexts, nil
}

func refusalOr(reason string, status int) string {
	if reason != "" {
		return reason
	}
	return fmt.Sprintf("status-%d", status)
}
