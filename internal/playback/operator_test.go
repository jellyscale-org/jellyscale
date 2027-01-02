package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// logged runs write with the default logger captured, and is its JSON lines.
func logged(t *testing.T, write func()) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	write()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var each map[string]any
		if err := json.Unmarshal([]byte(line), &each); err != nil {
			t.Fatalf("a log line that is not JSON: %q", line)
		}
		lines = append(lines, each)
	}
	return lines
}

// A refused Play writes one line an operator matches to a viewer's report: the
// title, the version refused, the reason, the cause and, for a cause only the
// operator can change, the change. Its time is the record's, and nothing in it
// names the viewer or their device.
func TestARefusedPlayIsLoggedWithItsTitleVersionCauseAndFix(t *testing.T) {
	const title, asked, other = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002", "10000000-0000-4000-8000-000000000003"
	versions := func(ids ...string) []candidate {
		var all []candidate
		for _, id := range ids {
			all = append(all, candidate{version: collection.Version{ID: id}})
		}
		return all
	}
	busy := versions(other, asked)
	busy[0].refusal, busy[0].cause = MachinesBusy, admissionCause(spec.NoWorkerWithFreeCores)
	busy[1].refusal, busy[1].cause = MachinesBusy, admissionCause(spec.NoWorkerWithFreeCores)
	slow := versions(asked)
	slow[0].refusal, slow[0].cause = MachinesTooSlow, admissionCause(spec.NoWorkerHoldsIt)
	store := versions(asked)
	store[0].refusal, store[0].cause = CannotConvertNow, admissionCause(spec.StoreCannotKeepUp)
	unreadable := versions(asked)
	unreadable[0].refusal = FilmUnreadable
	cannot := versions(asked)
	cannot[0].refusal = DeviceCannotPlay

	expired, cancel := context.WithTimeout(context.Background(), -time.Second)
	defer cancel()
	for _, each := range []struct {
		name           string
		askedVersion   string
		all            []candidate
		err            error
		ctx            context.Context
		version        string
		reason         string
		cause, fix     string
		operatorChange bool
	}{
		{"every worker busy, the asked version named", asked, busy, MachinesBusy, context.Background(), asked, "machines-busy", workersBusy.why, workersBusy.fix, true},
		{"too slow for the film", "", slow, MachinesTooSlow, context.Background(), asked, "machines-too-slow", tooSlow.why, tooSlow.fix, true},
		{"a slow made location", "", store, CannotConvertNow, context.Background(), asked, "cannot-convert-now", storeSlow.why, storeSlow.fix, true},
		{"a database that didn't answer, no version resolved to name", asked, nil, fmt.Errorf("reading copies: %w", &pgconn.PgError{Code: "08006"}), context.Background(), "", "unavailable", databaseAway.why, databaseAway.fix, true},
		{"a connection that ran out its wait", "", nil, fmt.Errorf("reading copies at db.internal.example: %w", &net.OpError{Op: "dial", Err: context.DeadlineExceeded}), context.Background(), "", "unavailable", databaseAway.why, databaseAway.fix, true},
		{"a worker's lock not retaken within the wait", "", nil, fmt.Errorf("%w: %w", transcode.ErrLockWaitExpired, context.DeadlineExceeded), context.Background(), "", "unavailable", "a worker's lock was not retaken within the wait", "", false},
		{"the request's own wait ran out", "", nil, fmt.Errorf("reading copies at db.internal.example: %w", context.DeadlineExceeded), expired, "", "unavailable", "the request's wait ran out", "", false},
		{"a wait inside the request ran out", "", nil, fmt.Errorf("reading copies at db.internal.example: %w", context.DeadlineExceeded), context.Background(), "", "unavailable", "timed out while starting the playback", "", false},
		{"an unreadable film", "", unreadable, FilmUnreadable, context.Background(), asked, "film-unreadable", causeOf(FilmUnreadable).why, causeOf(FilmUnreadable).fix, true},
		{"a device that can't play it", "", cannot, DeviceCannotPlay, context.Background(), asked, "device-cannot-play", "device-cannot-play", "", false},
		// Admission, not a version, refuses it: no candidate carries the refusal, so no version is named.
		{"an account at its playback limit", asked, versions(asked), AccountStreamLimit, context.Background(), "", "account-stream-limit", causeOf(AccountStreamLimit).why, causeOf(AccountStreamLimit).fix, true},
	} {
		t.Run(each.name, func(t *testing.T) {
			const device = "10000000-0000-4000-8000-00000000000d"
			request := Request{TitleID: title, VersionID: each.askedVersion, App: "web", deviceID: device}
			lines := logged(t, func() { (&Service{}).logRefused(each.ctx, request, each.all, each.err) })
			if len(lines) != 1 {
				t.Fatalf("%d lines, want one: %v", len(lines), lines)
			}
			line := lines[0]
			want := map[string]any{"msg": "a Play was refused", "title": title, "version": each.version,
				"reason": each.reason, "cause": each.cause, "fix": each.fix, "device": device, "app": "web"}
			for key, value := range want {
				if line[key] != value {
					t.Errorf("%s = %v, want %v", key, line[key], value)
				}
			}
			if each.operatorChange && each.fix == "" {
				t.Errorf("a cause only the operator can change names no change")
			}
			if _, ok := line["time"]; !ok {
				t.Errorf("the line has no time")
			}
			for _, key := range []string{"profile", "playback", "link", "secret"} {
				if _, ok := line[key]; ok {
					t.Errorf("the line names %s", key)
				}
			}
		})
	}
}

// A viewer who went away, or a failure that is not the database's, is no
// refused Play to log.
func TestAPlayNobodyWaitsForIsNotLoggedAsRefused(t *testing.T) {
	for _, err := range []error{context.Canceled, fmt.Errorf("a plan that won't marshal")} {
		if lines := logged(t, func() { (&Service{}).logRefused(context.Background(), Request{TitleID: "t"}, nil, err) }); len(lines) != 0 {
			t.Errorf("%v: logged %v", err, lines)
		}
	}
}

// Every reason Making gives for refusing a conversion is told to the operator
// with a change they can make.
func TestEveryAdmissionRefusalNamesAnOperatorChange(t *testing.T) {
	for _, reason := range []string{spec.NoWorkerRunning, spec.NoWorkerWithFreeCores, spec.NoWorkerHoldsIt, spec.StoreCannotKeepUp,
		spec.TranscodeStoreMismatch, spec.RememberedFailure, spec.WorkersAtCopyBound, spec.NoWorkerOfThisOutputVersion,
		spec.NoTranscodeStore, "SomethingNew"} {
		if got := admissionCause(reason); got.why == "" || got.fix == "" {
			t.Errorf("%s: %+v", reason, got)
		}
	}
}

// A full failure queue drops and counts rather than waiting: handing a
// record over never blocks the Play or report that produced it.
func TestFailureRecordsDropWhenTheQueueIsFull(t *testing.T) {
	service := &Service{failCh: make(chan failureRecord, 1)}
	if !service.enqueueFailure(failureRecord{kind: "refused"}) {
		t.Fatal("the first record was dropped with the queue empty")
	}
	if service.enqueueFailure(failureRecord{kind: "ended"}) {
		t.Error("a record was queued with the queue full")
	}
	if got := service.failUnsaved.Load(); got != 1 {
		t.Errorf("%d records dropped, want one counted", got)
	}
}

// A raw requested value is the device's own words: it reaches neither the
// shared log line nor the ids the line and record carry.
func TestARawRequestedVersionReachesNoLogLine(t *testing.T) {
	const title = "10000000-0000-4000-8000-000000000001"
	lines := logged(t, func() {
		(&Service{}).logRefused(context.Background(),
			Request{TitleID: title, VersionID: "some film title the device typed"}, nil, VersionNotFound)
	})
	if len(lines) != 1 {
		t.Fatalf("%d lines, want one: %v", len(lines), lines)
	}
	if lines[0]["version"] != "" {
		t.Errorf("the line names version %v, want none resolved", lines[0]["version"])
	}
}

// A refusal for want of memory or scratch, or of a price, names its own cause and fix, never the generic line.
func TestABudgetRefusalNamesItsOwnCause(t *testing.T) {
	generic := admissionCause("SomethingNew")
	for _, reason := range []string{spec.NoWorkerWithFreeMemory, spec.NoWorkerWithFreeScratch, spec.NoWorkerHasTheMemory, spec.NoWorkerHasTheScratch, spec.JobNotPriced} {
		if got := admissionCause(reason); got.fix == generic.fix || got.why == "" {
			t.Errorf("%s: %+v, the generic line", reason, got)
		}
	}
}

// A track-unavailable refusal names which resolved picked track(s) could not
// be delivered, without leaking unrelated tracks or viewer/device fields.
func TestATrackUnavailableRefusalLogsTheRequestedTrack(t *testing.T) {
	const (
		title       = "10000000-0000-4000-8000-000000000001"
		versionID   = "10000000-0000-4000-8000-000000000002"
		audioID     = "list.1"
		subtitleID  = "list.2"
		derivedSub  = "list.2.ocr"
		otherReason = "list.9"
	)
	audio := collection.Track{ID: audioID, Kind: "audio", Codec: "eac3", Channels: 6}
	sub := collection.Track{ID: subtitleID, Kind: "subtitle", Codec: "pgs", Image: true}

	t.Run("missing audio bind", func(t *testing.T) {
		each := assess(Request{TitleID: title, VersionID: versionID, AudioTrackID: &[]string{audioID}[0]},
			collection.Version{ID: versionID, State: "read", Tracks: []collection.Track{audio}},
			[]collection.Copy{{VersionID: versionID, TrackList: "other"}})
		lines := logged(t, func() {
			(&Service{}).logRefused(context.Background(), Request{TitleID: title, VersionID: versionID}, []candidate{each}, TrackUnavailable)
		})
		if len(lines) != 1 {
			t.Fatalf("%d lines, want one: %v", len(lines), lines)
		}
		if lines[0]["reason"] != string(TrackUnavailable) || lines[0]["audio_track"] != audioID {
			t.Errorf("got %v, want reason=%s audio_track=%s", lines[0], TrackUnavailable, audioID)
		}
		if _, has := lines[0]["subtitle_track"]; has {
			t.Errorf("unexpected subtitle_track in %v", lines[0])
		}
	})

	t.Run("missing subtitle bind and audio bind together", func(t *testing.T) {
		audioPick, subPick := audioID, subtitleID
		each := assess(Request{TitleID: title, VersionID: versionID, AudioTrackID: &audioPick, SubtitleTrackID: &subPick},
			collection.Version{ID: versionID, State: "read", Tracks: []collection.Track{audio, sub}},
			[]collection.Copy{{VersionID: versionID, TrackList: "other"}})
		lines := logged(t, func() {
			(&Service{}).logRefused(context.Background(), Request{TitleID: title, VersionID: versionID}, []candidate{each}, TrackUnavailable)
		})
		if len(lines) != 1 {
			t.Fatalf("%d lines, want one: %v", len(lines), lines)
		}
		if lines[0]["audio_track"] != audioID || lines[0]["subtitle_track"] != subtitleID {
			t.Errorf("got %v, want audio_track=%s subtitle_track=%s", lines[0], audioID, subtitleID)
		}
		for _, forbidden := range []string{"profile", "playback", "link", "secret"} {
			if _, ok := lines[0][forbidden]; ok {
				t.Errorf("the line names %s", forbidden)
			}
		}
	})

	t.Run("offerWebVTT refuses unreadable derived subtitle", func(t *testing.T) {
		each := candidate{version: collection.Version{ID: versionID}, drawsWebVTT: true, picks: trackPicks{subtitle: collection.Track{ID: derivedSub, Kind: "subtitle", Derived: true}}}
		each.offerWebVTT()
		if each.cause != subtitleNotWebVTT {
			t.Errorf("cause = %+v, want %+v", each.cause, subtitleNotWebVTT)
		}
		lines := logged(t, func() {
			(&Service{}).logRefused(context.Background(), Request{TitleID: title, VersionID: versionID}, []candidate{each}, TrackUnavailable)
		})
		if len(lines) != 1 {
			t.Fatalf("%d lines, want one: %v", len(lines), lines)
		}
		if lines[0]["subtitle_track"] != derivedSub {
			t.Errorf("got %v, want subtitle_track=%s", lines[0], derivedSub)
		}
		if _, has := lines[0]["audio_track"]; has {
			t.Errorf("unexpected audio_track in %v", lines[0])
		}
	})

	t.Run("offerWebVTT distinguishes bitmap-unsupported, webvtt-unsupported, and unreadable", func(t *testing.T) {
		cases := []struct {
			name string
			each candidate
			want cause
		}{
			{
				name: "picture subtitle without bitmap-cues-png",
				each: candidate{
					version: collection.Version{ID: versionID},
					picks:   trackPicks{subtitle: sub, subtitleStream: media.Track{Index: 2, Kind: "subtitle", Image: true}},
				},
				want: subtitleBitmapUnsupported,
			},
			{
				name: "text subtitle when device refuses WebVTT",
				each: candidate{
					version: collection.Version{ID: versionID},
					picks:   trackPicks{subtitle: collection.Track{ID: subtitleID, Kind: "subtitle", Text: true}, subtitleStream: media.Track{Index: 2, Kind: "subtitle", Text: true}},
				},
				want: subtitleWebVTTUnsupported,
			},
			{
				name: "unreadable subtitle",
				each: candidate{
					version: collection.Version{ID: versionID},
					picks:   trackPicks{subtitle: sub, subtitleStream: media.Track{Index: 2, Kind: "subtitle", Image: true, Unreadable: true}},
				},
				want: subtitleUnreadable,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tc.each.offerWebVTT()
				if tc.each.refusal != TrackUnavailable || tc.each.cause != tc.want {
					t.Fatalf("got refusal=%q cause=%+v, want %q %+v", tc.each.refusal, tc.each.cause, TrackUnavailable, tc.want)
				}
				if tc.each.unavailableSubtitle != subtitleID {
					t.Errorf("unavailableSubtitle = %q, want %q", tc.each.unavailableSubtitle, subtitleID)
				}
			})
		}
	})

	t.Run("beside non-text pick sets besideTrackNotDelivered without rescan fix", func(t *testing.T) {
		besidePic := collection.Track{ID: "beside.0", Kind: "subtitle", Codec: "vobsub", Image: true, Beside: true}
		besideAudio := collection.Track{ID: "beside.1", Kind: "audio", Codec: "ac3", Channels: 6, Beside: true}
		besideText := collection.Track{ID: "beside.2", Kind: "subtitle", Codec: "subrip", Text: true, Beside: true}
		version := collection.Version{ID: versionID, State: "read", Tracks: []collection.Track{besidePic, besideAudio, besideText}}
		copies := []collection.Copy{{VersionID: versionID, TrackList: "other"}}

		picID, audID, txtID := besidePic.ID, besideAudio.ID, besideText.ID
		if each := assess(Request{TitleID: title, VersionID: versionID, SubtitleTrackID: &picID}, version, copies); each.refusal != TrackUnavailable || each.cause != besideTrackNotDelivered || each.cause.fix != "" {
			t.Errorf("beside picture: got refusal=%q cause=%+v, want besideTrackNotDelivered with empty fix", each.refusal, each.cause)
		}
		if each := assess(Request{TitleID: title, VersionID: versionID, AudioTrackID: &audID}, version, copies); each.refusal != TrackUnavailable || each.cause != besideTrackNotDelivered || each.cause.fix != "" {
			t.Errorf("beside audio: got refusal=%q cause=%+v, want besideTrackNotDelivered with empty fix", each.refusal, each.cause)
		}
		if each := assess(Request{TitleID: title, VersionID: versionID, SubtitleTrackID: &txtID}, version, copies); each.refusal != TrackUnavailable || each.cause != trackMissingOnCopy {
			t.Errorf("missing beside text: got refusal=%q cause=%+v, want trackMissingOnCopy", each.refusal, each.cause)
		}
	})

	t.Run("missing track on copy sets trackMissingOnCopy", func(t *testing.T) {
		audioPick := audioID
		each := assess(Request{TitleID: title, VersionID: versionID, AudioTrackID: &audioPick},
			collection.Version{ID: versionID, State: "read", Tracks: []collection.Track{audio}},
			[]collection.Copy{{VersionID: versionID, TrackList: "other"}})
		if each.refusal != TrackUnavailable || each.cause != trackMissingOnCopy {
			t.Fatalf("got refusal=%q cause=%+v, want %q %+v", each.refusal, each.cause, TrackUnavailable, trackMissingOnCopy)
		}
	})

	t.Run("track-not-found records only missing kind booleans", func(t *testing.T) {
		badAudio, badSub := "raw-untrusted-audio-id", "raw-untrusted-sub-id"
		version := collection.Version{ID: versionID, State: "read", Tracks: []collection.Track{audio, sub}}
		for _, tc := range []struct {
			name             string
			audio, sub       *string
			wantAudioMissing bool
			wantSubMissing   bool
		}{
			{"audio only", &badAudio, nil, true, false},
			{"subtitle only", nil, &badSub, false, true},
			{"both", &badAudio, &badSub, true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				each := assess(Request{TitleID: title, VersionID: versionID, AudioTrackID: tc.audio, SubtitleTrackID: tc.sub}, version, nil)
				if each.refusal != TrackNotFound {
					t.Fatalf("refusal = %q, want %q", each.refusal, TrackNotFound)
				}
				if each.audioMissing != tc.wantAudioMissing || each.subtitleMissing != tc.wantSubMissing {
					t.Errorf("got audioMissing=%v subtitleMissing=%v, want %v %v",
						each.audioMissing, each.subtitleMissing, tc.wantAudioMissing, tc.wantSubMissing)
				}
			})
		}
	})

	t.Run("stale track field omitted for other refusal", func(t *testing.T) {
		each := candidate{version: collection.Version{ID: versionID}, refusal: DeviceCannotPlay, unavailableAudio: otherReason}
		lines := logged(t, func() {
			(&Service{}).logRefused(context.Background(), Request{TitleID: title, VersionID: versionID}, []candidate{each}, DeviceCannotPlay)
		})
		if len(lines) != 1 {
			t.Fatalf("%d lines, want one: %v", len(lines), lines)
		}
		if _, has := lines[0]["audio_track"]; has {
			t.Errorf("unexpected audio_track in %v for %s", lines[0], DeviceCannotPlay)
		}
	})

	t.Run("applyReencodeAudio refuses explicit audio pick", func(t *testing.T) {
		each := candidate{
			version:    collection.Version{ID: versionID},
			picks:      trackPicks{audio: audio},
			conversion: &conversion{sound: SoundSent{Codec: "ac3", Channels: 6}},
		}
		applyReencodeAudio(Request{Device: Device{Video: []VideoCapability{{Codec: "h264"}}, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}}}, &each)
		if each.cause != audioNotPlayedOverHLS {
			t.Errorf("cause = %+v, want %+v", each.cause, audioNotPlayedOverHLS)
		}
		lines := logged(t, func() {
			(&Service{}).logRefused(context.Background(), Request{TitleID: title, VersionID: versionID}, []candidate{each}, TrackUnavailable)
		})
		if len(lines) != 1 {
			t.Fatalf("%d lines, want one: %v", len(lines), lines)
		}
		if lines[0]["audio_track"] != audioID {
			t.Errorf("got %v, want audio_track=%s", lines[0], audioID)
		}
	})
}

// An unlisted admission reason gets a bounded cause: its text is never
// interpolated into the operator's log or a metric label.
func TestUnknownAdmissionReasonIsNotInterpolated(t *testing.T) {
	const dynamic = "SomeNewAdmissionReason-7f3a"
	got := admissionCause(dynamic)
	if got.code != "admission_other" {
		t.Errorf("unknown admission reason code = %q, want admission_other", got.code)
	}
	if strings.Contains(got.why, dynamic) || strings.Contains(got.fix, dynamic) {
		t.Errorf("unknown admission reason was interpolated into %+v", got)
	}
}
