package playback

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/metrics"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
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
// and cause identifier, with no title, viewer, device or link in a label.
func TestPlaybackEventsAreCountedByPublishedReasonAndCause(t *testing.T) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const (
		titleID    = "10000000-0000-4000-8000-000000000001"
		versionID  = "10000000-0000-4000-8000-000000000003"
		playbackID = "10000000-0000-4000-8000-000000000002"
		dynamic    = "dynamic-value-7f3a9c2b"
	)
	service := &Service{}
	refusal := FilmUnreadable
	why := causeOf(refusal)
	refusedBefore := counterValue(t, playRefusals.WithLabelValues("other", string(refusal), why.code))
	service.logPlayRefused(titleID, versionID, refusal, why, "", "", nil)
	if got := counterValue(t, playRefusals.WithLabelValues("other", string(refusal), why.code)) - refusedBefore; got != 1 {
		t.Errorf("a refused Play added %v refusals, want 1", got)
	}
	endedReason := FilmChanged
	endedWhy := causeOf(endedReason)
	endedBefore := counterValue(t, playbackEnds.WithLabelValues("other", string(endedReason), endedWhy.code))
	service.logEnded(endedPlayback{ID: playbackID, TitleID: titleID, VersionID: versionID, PositionMs: 1000, Reason: string(endedReason)}, "", endedWhy)
	if got := counterValue(t, playbackEnds.WithLabelValues("other", string(endedReason), endedWhy.code)) - endedBefore; got != 1 {
		t.Errorf("a mid-film end added %v ended, want 1", got)
	}
	// An unknown reason and cause use the bounded fallbacks, never the dynamic values.
	unknownBefore := counterValue(t, playRefusals.WithLabelValues("other", "unknown", "other"))
	countPlayRefusal(Refusal(dynamic+" reason"), cause{code: dynamic + " code", why: dynamic + " cause"}, dynamic)
	if got := counterValue(t, playRefusals.WithLabelValues("other", "unknown", "other")) - unknownBefore; got != 1 {
		t.Errorf("an unknown reason and cause added %v, want 1 under unknown/other", got)
	}
	// A known reason with no named cause falls back to other.
	otherBefore := counterValue(t, playRefusals.WithLabelValues("other", string(FilmGone), "other"))
	countPlayRefusal(FilmGone, cause{}, "")
	if got := counterValue(t, playRefusals.WithLabelValues("other", string(FilmGone), "other")) - otherBefore; got != 1 {
		t.Errorf("a cause without an identifier added %v, want 1 under other", got)
	}

	recorder := httptest.NewRecorder()
	metrics.Handler(Collectors(nil, Silence)...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	for _, forbidden := range []string{titleID, versionID, playbackID, dynamic, "secret"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("/metrics carries %q: %s", forbidden, body)
		}
	}
}

// Every cause a playback can record has an identifier in the closed label
// vocabulary, and every reason has its published list with a bounded fallback.
func TestPlaybackLabelVocabulariesAreClosed(t *testing.T) {
	causes := []cause{
		noRoleConverts, workersBusy, capacityJoining, rehearsalUnconfirmed, tooSlow, storeSlow, lastFailed, noWorker,
		noWorkerTook, jobOutputVersionMismatch, jobFailed, storeKeptFailing, indexChanged, fellBehindMachines, fellBehindStore, fellBehindFilm,
		databaseAway, capTooLow, capSoundNotPlayed, capNotReencoded, capRenditionNotMet, capOriginalUnmeasured, capOriginalCounting,
		renditionUnavailable, renditionLockedUnsustainable, lockWaitExpired,
		requestWaitRanOut, timedOutStarting,
		admissionCause(spec.NoWorkerWithFreeMemory), admissionCause(spec.NoWorkerWithFreeScratch),
		admissionCause(spec.NoWorkerHasTheMemory), admissionCause(spec.NoWorkerHasTheScratch),
		admissionCause(spec.JobNotPriced), admissionCause(spec.NoWorkerOfThisOutputVersion),
		admissionCause(spec.TranscodeStoreMismatch), admissionCause(spec.NoTranscodeStore),
		admissionCause("SomethingNew"), causeOf(FilmUnreadable), causeOf(FilmGone), causeOf(FilmChanged),
		causeOf(AccountStreamLimit),
		subtitleBitmapUnsupported, subtitleWebVTTUnsupported,
		subtitleUnreadable, subtitleNotWebVTT, audioNotPlayedOverHLS, audioNotConverted, besideTrackNotDelivered, trackMissingOnCopy,
	}
	codeShape := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	for _, why := range causes {
		if why.code == "" || !codeShape.MatchString(why.code) {
			t.Errorf("cause %+v has no valid identifier", why)
			continue
		}
		if got := causeLabel(why); got != why.code {
			t.Errorf("cause %q is outside the closed vocabulary: label %q", why.code, got)
		}
	}
	for _, reason := range []Refusal{NotReady, CannotPlayYet, DeviceCannotPlay, FilmUnreadable, VersionNotFound,
		TrackNotFound, TrackUnavailable, RenditionUnavailable, FilmGone, MachinesBusy, MachinesTooSlow, CannotConvertNow, DataCapNotMet, WaitAgain,
		AccountStreamLimit, PictureLimitNotMet} {
		if got := playRefusalReason(reason); got != string(reason) {
			t.Errorf("play refusal reason %q labelled %q", reason, got)
		}
	}
	for _, reason := range []Refusal{Invalid, Ended, ConversionStopped, NotOffered, "new-reason"} {
		if got := playRefusalReason(reason); got != "unknown" {
			t.Errorf("play refusal reason %q labelled %q, want unknown", reason, got)
		}
	}
	for _, reason := range []Refusal{ConversionStopped, FilmChanged, FilmGone} {
		if got := playbackEndReason(reason); got != string(reason) {
			t.Errorf("playback end reason %q labelled %q", reason, got)
		}
	}
	for _, reason := range []Refusal{NotReady, MachinesBusy, Invalid, "new-reason"} {
		if got := playbackEndReason(reason); got != "unknown" {
			t.Errorf("playback end reason %q labelled %q, want unknown", reason, got)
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

func segmentRefusalCount(t *testing.T, reason string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	for _, c := range transcode.StreamCollectors() {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "jellyscale_segment_requests_refused_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, lbl := range m.GetLabel() {
				if lbl.GetName() == "reason" && lbl.GetValue() == reason {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	t.Fatalf("missing jellyscale_segment_requests_refused_total{reason=%q}", reason)
	return 0
}

func TestSegmentRefusalsCountEveryBoundedReasonWithoutDoubleCounting(t *testing.T) {
	service := &Service{}
	link := Link{
		PlaybackID: "10000000-0000-4000-8000-000000000010",
		Plan: Plan{
			Delivery: "hls",
			Streams: map[string]PlanStream{
				"video": {Reencoded: true, LengthMs: 60000},
				"old":   {Reencoded: true, LengthMs: 60000},
			},
			ActiveStream: "video",
		},
	}

	// Unknown stream -> not_offered.
	beforeNotOffered := segmentRefusalCount(t, "not_offered")
	if _, err := service.Segment(context.Background(), link, "missing", "0"); !errors.Is(err, NotOffered) {
		t.Fatalf("missing stream err = %v, want NotOffered", err)
	}
	if got := segmentRefusalCount(t, "not_offered") - beforeNotOffered; got != 1 {
		t.Errorf("not_offered rose by %v, want 1", got)
	}

	// Bad segment number -> not_offered.
	if _, err := service.Segment(context.Background(), link, "video", "bad"); !errors.Is(err, NotOffered) {
		t.Fatalf("bad segment err = %v, want NotOffered", err)
	}
	if got := segmentRefusalCount(t, "not_offered") - beforeNotOffered; got != 2 {
		t.Errorf("not_offered rose by %v after bad segment, want 2", got)
	}

	// Retired stream -> stream_moved.
	beforeMoved := segmentRefusalCount(t, "stream_moved")
	if _, err := service.Segment(context.Background(), link, "old", "0"); !errors.Is(err, StreamMoved) {
		t.Fatalf("retired stream err = %v, want StreamMoved", err)
	}
	if got := segmentRefusalCount(t, "stream_moved") - beforeMoved; got != 1 {
		t.Errorf("stream_moved rose by %v, want 1", got)
	}

	// Transcode errors not already counted in transcode count in playback.
	beforeUnavail := segmentRefusalCount(t, "unavailable")
	if err := service.segmentFailed(context.Background(), link, "video", link.Plan.Streams["video"], segmentAsk{}, transcode.ErrTimeout); !errors.Is(err, WaitAgain) {
		t.Fatalf("timeout err = %v, want WaitAgain", err)
	}
	if got := segmentRefusalCount(t, "unavailable") - beforeUnavail; got != 1 {
		t.Errorf("unavailable rose by %v on timeout, want 1", got)
	}

	// ErrStopped is already counted by transcode and must NOT be double-counted as playback_ended.
	beforeEnded := segmentRefusalCount(t, "playback_ended")
	if err := service.segmentFailed(context.Background(), link, "video", link.Plan.Streams["video"], segmentAsk{}, transcode.ErrStopped); !errors.Is(err, Ended) {
		t.Fatalf("stopped err = %v, want Ended", err)
	}
	if got := segmentRefusalCount(t, "playback_ended") - beforeEnded; got != 0 {
		t.Errorf("playback_ended rose by %v on ErrStopped (double-count!), want 0", got)
	}
}
