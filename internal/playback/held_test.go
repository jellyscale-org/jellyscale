package playback

import (
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// reportedAhead is how many film-ahead figures the report histogram holds under
// an event and whether an ask was held, and their sum in seconds.
func reportedAhead(t *testing.T, event string, held bool) (uint64, float64) {
	t.Helper()
	observer, err := reportFilmAhead.GetMetricWith(prometheus.Labels{"event": event, "held": strconv.FormatBool(held)})
	if err != nil {
		t.Fatal(err)
	}
	var m dto.Metric
	if err := observer.(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

// A report that judged a re-encode adds the film it found ahead of the viewer, in
// seconds, under what the report brought (nothing, a warning or the end) and
// whether a segment ask was held since the report before. A report that judged
// nothing adds no figure, since it has none.
func TestAJudgedReportIsCountedByWhatItBroughtAndWhetherAnAskWasHeld(t *testing.T) {
	judged := func(held bool) madeSample { return madeSample{valid: true, aheadMs: 12_500, held: held} }
	for _, row := range []struct {
		name  string
		out   reportOutcome
		event string // "" when the report is not counted.
		held  bool
	}{
		{"nothing brought, no ask held", reportOutcome{sample: judged(false)}, "ok", false},
		{"nothing brought, an ask held", reportOutcome{sample: judged(true)}, "ok", true},
		{"a warning, no ask held", reportOutcome{sample: judged(false), behind: &behindNotice{}}, "warned", false},
		{"a warning, an ask held", reportOutcome{sample: judged(true), behind: &behindNotice{}}, "warned", true},
		{"the end, an ask held", reportOutcome{sample: judged(true), ended: &fellBehindEnd{}}, "ended", true},
		{"the end that also warned is the end", reportOutcome{sample: judged(false), behind: &behindNotice{}, ended: &fellBehindEnd{}}, "ended", false},
		{"nothing judged", reportOutcome{sample: madeSample{aheadMs: 99_000, held: true}}, "", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			type series struct {
				event string
				held  bool
			}
			counts, sums := map[series]uint64{}, map[series]float64{}
			for _, event := range []string{"ok", "warned", "ended"} {
				for _, held := range []bool{false, true} {
					counts[series{event, held}], sums[series{event, held}] = reportedAhead(t, event, held)
				}
			}
			countReport(row.out)
			for each := range counts {
				count, sum := reportedAhead(t, each.event, each.held)
				wantCount, wantSum := uint64(0), 0.0
				if each == (series{row.event, row.held}) {
					wantCount, wantSum = 1, 12.5
				}
				if count-counts[each] != wantCount || sum-sums[each] != wantSum {
					t.Errorf("event %q held %v took %d figures summing %v, want %d summing %v",
						each.event, each.held, count-counts[each], sum-sums[each], wantCount, wantSum)
				}
			}
		})
	}
}
