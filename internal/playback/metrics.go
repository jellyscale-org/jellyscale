package playback

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/people"
)

// Play, ending and failure-trace counters belong to the process that handled
// the event. The active-playback gauge is read from Postgres at scrape time, so
// every role reports the same cluster-wide state.
var (
	playRefusals = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_play_refusals_total",
		Help: "Refused Plays, by the kind of app and the published reason and cause.",
	}, []string{"app", "reason", "cause"})
	playCapped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_play_capped_total",
		Help: "Started Plays under a viewer's data cap that left the delivery to the server, by what was delivered: file, copy (the film's picture over HLS) or prepared, or a re-encode and why the film's own picture was not sent (unmeasured, counting, over_cap or no_copy).",
	}, []string{"result"})
	playbackEnds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_playback_ended_total",
		Help: "Playbacks that ended mid-film, by the kind of app and the published reason and cause.",
	}, []string{"app", "reason", "cause"})
	traceRecords = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_playback_trace_records_total",
		Help: "Playback failure-trace records by result: saved, failed or dropped (the writer's queue was full).",
	}, []string{"result"})
	traceRecoveries = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "jellyscale_playback_trace_recoveries_total",
		Help: "Times the playback failure-trace writer recorded a trace again after a failed write.",
	})
	databaseRetries = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "jellyscale_playback_database_retries_total",
		Help: "Times a playback request's read of Postgres was made again after Postgres went away.",
	})
	reportFilmAhead = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "jellyscale_playback_report_film_ahead_seconds",
		Help:    "Film made ahead of the viewer in each report of a re-encoded playback, by what the report brought (ok, warned or ended) and whether a segment ask was held since the report before.",
		Buckets: []float64{1, 2, 4, 8, 12, 16, 20, 30, 45, 60, 120, 300},
	}, []string{"event", "held"})
	heldAfterWarning = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "jellyscale_playback_held_after_warning_total",
		Help: "Reports that warned of a fall behind, after which a segment ask was held for more than 4 s. Counted once per stall, by the stream role.",
	})
	recoveries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_playback_recoveries_total",
		Help: "Incidents of playbacks that wait out what the server cannot give them yet, by the kind of app, event and cause: started (a refused ask began an incident, counted once however often the player asks again), escalated (the playback moved to a sustainable alternative rendition), exhausted (its recovery budget was spent and the playback ended at the viewer's position) or reset (healthy playback forgave it). A reset has no cause: none.",
	}, []string{"app", "event", "cause"})
	recoverySpent = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "jellyscale_playback_recovery_spent_seconds",
		Help:    "Recovery budget an incident had spent when it ended, by event: exhausted (the playback ended) or reset (healthy playback forgave it).",
		Buckets: []float64{1, 2, 4, 8, 12, 16, 20, 30, 60},
	}, []string{"event"})
	activeDesc = prometheus.NewDesc(
		"jellyscale_playbacks_active",
		"Live playbacks now, by the kind of app, state (playing or paused) and delivery kind (file, converted or reencoded). Read from Postgres at scrape time, so every role reports the same number: take one, not a sum.",
		[]string{"app", "state", "delivery"}, nil)
)

// Collectors returns the playback counters and the cluster-wide active gauge.
func Collectors(pool *pgxpool.Pool, silence time.Duration) []prometheus.Collector {
	return []prometheus.Collector{playRefusals, playCapped, playbackEnds, traceRecords, traceRecoveries, databaseRetries, reportFilmAhead, heldAfterWarning, recoveries, recoverySpent, Active{Pool: pool, Silence: silence}}
}

func countPlayRefusal(r Refusal, why cause, app string) {
	playRefusals.WithLabelValues(people.AppKind(app), playRefusalReason(r), causeLabel(why)).Inc()
}

func countPlaybackEnded(r Refusal, why cause, app string) {
	playbackEnds.WithLabelValues(people.AppKind(app), playbackEndReason(r), causeLabel(why)).Inc()
}

// playRefusalReason is the closed reason vocabulary of a refused Play:
// refusals Service.Start can answer, and unknown for anything else.
func playRefusalReason(r Refusal) string {
	switch r {
	case NotReady, CannotPlayYet, DeviceCannotPlay, FilmUnreadable, VersionNotFound, TrackNotFound,
		TrackUnavailable, RenditionUnavailable, FilmGone, MachinesBusy, MachinesTooSlow, CannotConvertNow, DataCapNotMet, PictureLimitNotMet, ServerPictureLimitNotMet, AccountStreamLimit, WaitAgain:
		return string(r)
	}
	return "unknown"
}

// playbackEndReason is the closed reason vocabulary of a playback ended
// mid-film: what EndBecause and a fall-behind end use, and unknown for anything else.
func playbackEndReason(r Refusal) string {
	switch r {
	case ConversionStopped, FilmChanged, FilmGone:
		return string(r)
	}
	return "unknown"
}

// causeLabel is the closed cause vocabulary of playback counters: the cause's
// stable identifier, or other when it has none this release publishes.
func causeLabel(why cause) string {
	if _, ok := causeCodes[why.code]; ok {
		return why.code
	}
	return "other"
}

var causeCodes = map[string]struct{}{
	"role_cannot_convert":            {},
	"workers_busy":                   {},
	"capacity_joining":               {},
	"rehearsal_unconfirmed":          {},
	"machines_too_slow":              {},
	"store_slow":                     {},
	"last_failed":                    {},
	"no_worker":                      {},
	"no_worker_took":                 {},
	"job_failed":                     {},
	"store_failing":                  {},
	"index_changed":                  {},
	"fell_behind_machine":            {},
	"fell_behind_store":              {},
	"fell_behind_film":               {},
	"database_away":                  {},
	"cap_too_low":                    {},
	"cap_sound_not_played":           {},
	"cap_not_reencoded":              {},
	"cap_rendition_not_met":          {},
	"cap_original_unmeasured":        {},
	"cap_original_counting":          {},
	"rendition_unavailable":          {},
	"rendition_locked_unsustainable": {},
	"lock_wait_expired":              {},
	"request_wait_ran_out":           {},
	"timed_out_starting":             {},
	"workers_memory_busy":            {},
	"workers_scratch_busy":           {},
	"no_worker_has_memory":           {},
	"no_worker_has_scratch":          {},
	"job_not_priced":                 {},
	"no_worker_of_output_version":    {},
	"transcode_store_mismatch":       {},
	"no_transcode_store":             {},
	"admission_other":                {},
	"film_unreadable":                {},
	"film_gone":                      {},
	"film_changed":                   {},
	"account_stream_limit":           {},
	"subtitle_bitmap_unsupported":    {},
	"subtitle_webvtt_unsupported":    {},
	"subtitle_unreadable":            {},
	"subtitle_not_webvtt":            {},
	"audio_not_played_over_hls":      {},
	"audio_not_converted":            {},
	"beside_track_not_delivered":     {},
	"track_missing_on_copy":          {},
}

// Active reports live playbacks by app, state and delivery kind at scrape time.
// A playback is live while it has no end and its last report is within silence.
type Active struct {
	Pool    *pgxpool.Pool
	Silence time.Duration
}

func (Active) Describe(chan<- *prometheus.Desc) {}

func (a Active) Collect(ch chan<- prometheus.Metric) {
	if a.Pool == nil {
		return
	}
	silence := a.Silence
	if silence <= 0 {
		silence = Silence
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rows, err := a.Pool.Query(ctx, `SELECT device_id::text, CASE
			WHEN COALESCE(NULLIF(plan->>'delivery', ''), 'file') = 'file' THEN 'file'
			WHEN COALESCE((plan->>'reencoded')::boolean, false) THEN 'reencoded'
			ELSE 'converted' END,
		CASE WHEN paused THEN 'paused' ELSE 'playing' END,
		count(*)
		FROM playbacks
		WHERE `+liveSQL(1)+`
		GROUP BY 1, 2, 3`, silence.Milliseconds())
	if err != nil {
		return
	}
	type live struct {
		DeviceID, Delivery, State string
		Count                     int64
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[live])
	if err != nil {
		return
	}
	devices := make([]string, len(found))
	for i, each := range found {
		devices[i] = each.DeviceID
	}
	// People's table is People's to read. A device signed out meanwhile is not
	// there, and its playback counts as other.
	apps, err := people.DeviceApps(ctx, a.Pool, devices)
	if err != nil {
		return
	}
	type series struct{ app, state, delivery string }
	counts := map[series]int64{}
	for _, each := range found {
		counts[series{people.AppKind(apps[each.DeviceID]), each.State, each.Delivery}] += each.Count
	}
	for _, app := range people.AppKinds() {
		for _, state := range []string{"playing", "paused"} {
			for _, delivery := range []string{"file", "converted", "reencoded"} {
				ch <- prometheus.MustNewConstMetric(activeDesc, prometheus.GaugeValue, float64(counts[series{app, state, delivery}]), app, state, delivery)
			}
		}
	}
}
