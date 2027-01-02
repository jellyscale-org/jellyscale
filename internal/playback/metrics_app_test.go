package playback

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/transcode"
)

// byApp reads one metric's series that carry the given labels, by their app.
func byApp(t *testing.T, collectors []prometheus.Collector, metric string, labels map[string]string) map[string]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors...)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, family := range families {
		if family.GetName() != metric {
			continue
		}
	series:
		for _, each := range family.GetMetric() {
			got := map[string]string{}
			for _, pair := range each.GetLabel() {
				got[pair.GetName()] = pair.GetValue()
			}
			for name, value := range labels {
				if got[name] != value {
					continue series
				}
			}
			out[got["app"]] += each.GetCounter().GetValue()
		}
	}
	return out
}

// Each playback event is counted under the kind of app that played, and under
// other for an app of no known kind, so no app's own words become a label.
func TestPlaybackEventsAreCountedByTheKindOfApp(t *testing.T) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const id = "10000000-0000-4000-8000-000000000001"
	service := &Service{}
	apps := []string{"web", "android-tv", "android-mobile", "apple-mobile", "a-name-an-app-made-up", ""}
	want := map[string]float64{"web": 1, "android-tv": 1, "android-mobile": 1, "apple-mobile": 1, "other": 2}

	for _, event := range []struct {
		metric     string
		collectors []prometheus.Collector
		labels     map[string]string
		count      func(app string)
	}{
		{"jellyscale_play_refusals_total", Collectors(nil, Silence), map[string]string{"reason": "film-gone", "cause": "film_gone"},
			func(app string) { service.logPlayRefused(id, id, FilmGone, causeOf(FilmGone), id, app, nil) }},
		{"jellyscale_playback_ended_total", Collectors(nil, Silence), map[string]string{"reason": "film-changed", "cause": "film_changed"},
			func(app string) {
				service.logEnded(endedPlayback{ID: id, DeviceID: id, TitleID: id, VersionID: id, PositionMs: 1000, Reason: string(FilmChanged)}, app, causeOf(FilmChanged))
			}},
		{"jellyscale_playback_recoveries_total", Collectors(nil, Silence), map[string]string{"event": "started", "cause": "no_worker_took"},
			func(app string) { service.recordRecovery(recoveryStarted, id, id, app, noWorkerTook, time.Second) }},
		{"jellyscale_playback_fall_behind_total", transcode.Collectors(), map[string]string{"cause": "machine"},
			func(app string) {
				service.emitFallBehind(service.log(), &fallBehindNotice{cause: "machine"}, app)
				service.noteSlowEnd(context.Background(), Link{App: app}, "spec", "machine")
			}},
	} {
		before := byApp(t, event.collectors, event.metric, event.labels)
		for _, app := range apps {
			event.count(app)
		}
		after := byApp(t, event.collectors, event.metric, event.labels)
		times := 1.0
		if event.metric == "jellyscale_playback_fall_behind_total" {
			times = 2 // Counted by the report and by the stream.
		}
		added := map[string]float64{}
		total := 0.0
		for app, value := range after {
			if value != before[app] {
				added[app] = value - before[app]
			}
			total += value - before[app]
		}
		for app, n := range want {
			if added[app] != n*times {
				t.Errorf("%s{app=%q} rose by %v, want %v", event.metric, app, added[app], n*times)
			}
		}
		if len(added) != len(want) || total != float64(len(apps))*times {
			t.Errorf("%s rose by %v, want %d events in all and no other app", event.metric, added, len(apps)*int(times))
		}
	}
}
