package playback

import (
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/metrics"
)

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// A refused Play and a mid-film end are counted under the published reason
// and cause, with no title, viewer, device or link in a label.
func TestPlaybackEventsAreCountedByPublishedReasonAndCause(t *testing.T) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const (
		titleID    = "10000000-0000-4000-8000-000000000001"
		playbackID = "10000000-0000-4000-8000-000000000002"
	)
	service := &Service{}
	refusal := FilmUnreadable
	why := causeOf(refusal)
	refusedBefore := counterValue(t, playRefusals.WithLabelValues(string(refusal), why.why))
	service.logPlayRefused(titleID, "", refusal, why)
	if got := counterValue(t, playRefusals.WithLabelValues(string(refusal), why.why)) - refusedBefore; got != 1 {
		t.Errorf("a refused Play added %v refusals, want 1", got)
	}
	endedReason := FilmChanged
	endedWhy := causeOf(endedReason)
	endedBefore := counterValue(t, playbackEnds.WithLabelValues(string(endedReason), endedWhy.why))
	service.logEnded(playbackID, titleID, "", 1000, endedReason, endedWhy)
	if got := counterValue(t, playbackEnds.WithLabelValues(string(endedReason), endedWhy.why)) - endedBefore; got != 1 {
		t.Errorf("a mid-film end added %v ended, want 1", got)
	}
	// A cause that names nothing falls back to the refusal itself, still a
	// published word.
	fallbackBefore := counterValue(t, playRefusals.WithLabelValues(string(Invalid), string(Invalid)))
	countPlayRefusal(Invalid, cause{})
	if got := counterValue(t, playRefusals.WithLabelValues(string(Invalid), string(Invalid))) - fallbackBefore; got != 1 {
		t.Errorf("a cause without words added %v, want 1", got)
	}

	recorder := httptest.NewRecorder()
	metrics.Handler(Collectors(nil, Silence)...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	for _, forbidden := range []string{titleID, playbackID, "device", "secret"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("/metrics carries %q: %s", forbidden, body)
		}
	}
}

// A full trace queue drops the record and counts it, without blocking the
// event that produced it.
func TestDroppedTraceRecordsAreCounted(t *testing.T) {
	service := &Service{failCh: make(chan failureRecord)}
	before := counterValue(t, traceRecords.WithLabelValues("dropped"))
	if service.enqueueFailure(failureRecord{kind: "refused"}) {
		t.Fatal("a record was queued on a full queue")
	}
	if got := counterValue(t, traceRecords.WithLabelValues("dropped")) - before; got != 1 {
		t.Errorf("a dropped record added %v, want 1", got)
	}
}
