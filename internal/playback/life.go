package playback

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/finding"
	"jellyscale/internal/people"
	"jellyscale/internal/place"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// A link secret is 32 bytes as unpadded base64url.
var secretShape = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// Report keeps the device's playback live and, when the position, on the
// version's own clock, has moved, moves the playback and the viewer's place there. A
// playback that has ended refuses with why, and its position still moves the
// place unless another playback has moved it since. One that fell silent has
// ended: the same statement records its end, so no later report revives it. A
// position no film reaches is refused and changes nothing.
//
// The returned ReportNotice carries optional additive notices: EndsSoon
// (ConversionStopped while its conversion is falling behind real time) and
// DeliveryRevision (positive while delivered playback differs from Play's plan).
func (service *Service) Report(ctx context.Context, deviceID, playbackID string, positionMs int64, paused bool) (ReportNotice, error) {
	return service.ReportAudio(ctx, deviceID, playbackID, positionMs, paused, "")
}

// ReportAudio is Report with the client's currently active STABLE-RENDITION-ID
// for separate video and audio delivery. It is treated as current state;
// unknown values are ignored and never end playback.
func (service *Service) ReportAudio(ctx context.Context, deviceID, playbackID string, positionMs int64, paused bool, hlsRenditionID string) (ReportNotice, error) {
	if !idShape.MatchString(playbackID) {
		return ReportNotice{}, Ended
	}
	playbackID = strings.ToLower(playbackID)
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var out reportOutcome
	err := pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
		var reportErr error
		out, reportErr = service.report(ctx, tx, deviceID, playbackID, positionMs, paused, hlsRenditionID, joinCheck, 0)
		return reportErr
	})
	if err != nil {
		return ReportNotice{}, err
	}
	if out.hold != nil {
		// A sample that fell behind leaves the first transaction without writing:
		// joining capacity is read and waited for on the pool, never while the
		// device lock, the playbacks row lock or a frozen transaction clock is
		// held, and a failed read cannot poison the write. Only the verdict
		// crosses to the second transaction, which samples afresh under both locks.
		hold := *out.hold
		end := service.joiningEnd(ctx, func() (bool, error) {
			return service.Making.JoiningIn(ctx, service.Pool, hold.hash, hold.version)
		})
		decision := joinExpired
		retiredVersion := 0
		var workerVersions []int
		if !end {
			decision = joinSpared // The join resolved: give it one report to prove itself.
		} else if workers, versionWorkers, liveVersions, ovErr := service.Making.LiveWorkerVersions(ctx, service.Pool, hold.version); ovErr == nil && workers > 0 && versionWorkers == 0 {
			decision = joinOtherVersion
			retiredVersion = hold.version
			workerVersions = liveVersions
		}
		err = pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
			var reportErr error
			out, reportErr = service.report(ctx, tx, deviceID, playbackID, positionMs, paused, hlsRenditionID, decision, retiredVersion)
			return reportErr
		})
		if err != nil {
			return ReportNotice{}, err
		}
		if out.otherVersion {
			out.workerVersions = workerVersions
		}
	}
	countReport(out)
	if out.forgiven != nil {
		service.recordRecovery(recoveryReset, playbackID, deviceID, out.app, cause{}, *out.forgiven)
	}
	service.emitBehind(out.behind, deviceID, out.app)
	if out.quietEnd != nil {
		logEnd(service.log(), *out.quietEnd, out.app)
	}
	if out.ended != nil {
		if out.otherVersion {
			playbackLog(service.log(), playbackID, deviceID, out.app).Warn("a conversion stopped: no worker of the job's output version is running",
				"spec", out.sample.hash,
				"job_output_version", out.sample.version,
				"replica_output_version", spec.OutputVersion,
				"worker_output_versions", out.workerVersions)
			service.logEnded(*out.ended, out.app, jobOutputVersionMismatch)
		} else {
			service.emitFallBehind(playbackLog(service.log(), playbackID, deviceID, out.app), out.notice, out.app)
			why := fellBehindMachines
			if out.notice != nil {
				switch out.notice.cause {
				case "store":
					why = fellBehindStore
				case "film":
					why = fellBehindFilm
				}
			}
			service.logEnded(*out.ended, out.app, why)
		}
		// This report ended the playback: cancel its own job and helpers at once
		// so the workers do not keep encoding for an ended playback.
		service.stopWork(ctx, playbackID, out.profileID, deviceID)
	} else if out.accessEnded {
		service.stopWork(ctx, playbackID, out.profileID, deviceID)
	}
	if out.refusal != "" {
		return ReportNotice{}, out.refusal
	}
	if service.Making != nil {
		if err := service.Making.TouchReservation(ctx, playbackID); err != nil {
			playbackLog(service.log(), playbackID, deviceID, out.app).Warn("refreshing an unfetched playback's reservation failed", "error", err)
		}
	}
	if out.nextEpisode != nil {
		service.enqueueNextEpisode(*out.nextEpisode)
	}
	return ReportNotice{EndsSoon: out.endsSoon, DeliveryRevision: out.deliveryRevision}, nil
}

func planAllowsStreamMove(raw []byte) bool {
	var p Plan
	if json.Unmarshal(raw, &p) != nil {
		return false
	}
	return p.Delivery == "hls" && p.Escalation != nil && p.Escalation.RenditionID == nil
}

// reportOutcome is what one report found and wrote, after its transaction ends.
// hold is the sample that fell behind on a first pass, which wrote nothing: the
// end waits for joining capacity on the pool, and the verdict is written in a
// fresh transaction.
type reportOutcome struct {
	app              string // The reporting device's, empty once it signed out.
	refusal          Refusal
	profileID        string
	ended            *endedPlayback // Ended by this report as fallen behind.
	quietEnd         *endedPlayback // Ended by this report without a failure.
	accessEnded      bool
	notice           *fallBehindNotice
	behind           *behindNotice
	endsSoon         Refusal
	deliveryRevision int
	otherVersion     bool
	workerVersions   []int
	hold             *madeSample
	sample           madeSample     // What the report judged of a re-encode, for the operator's figures.
	forgiven         *time.Duration // The budget an incident had spent, when this report forgave it.
	nextEpisode      *nextEpisodeRequest
}

// report is one of Report's short transactions. The device lock comes before
// the row is read, so a report cannot refresh a playback a Play is counting or
// evicting. The clock is read after the lock too: now() is the transaction's
// start, which can be before a lock wait and would move reported_at backwards.
// A report is never timed before the ask held it read (held_at): one noted after
// the clock was read, while the row was waited for, is consumed by this report
// and not read again by the next.
// On the first pass a sample that fell behind returns a hold and writes nothing,
// so the bounded wait runs between transactions, not inside either one.
// A playback that is no longer live (already ended or past the silence limit)
// is never judged for falling behind, so a late report neither returns
// conversion-stopped for a silent playback nor writes a duplicate record.
func (service *Service) report(ctx context.Context, tx pgx.Tx, deviceID, playbackID string, positionMs int64, paused bool, hlsRenditionID string, decision joinDecision, retiredVersion int) (reportOutcome, error) {
	var out reportOutcome
	if err := lockDevice(ctx, tx, deviceID); err != nil {
		return out, err
	}
	var clock time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&clock); err != nil {
		return out, err
	}
	var move place.Move
	var versionID string
	var fileStart, lastMoved, lastReported int64
	var length *int64
	var neverMoved, wasLive, unended bool
	var plan []byte
	var deliveredRaw []byte
	var prevAudioTrack, prevHLSRend *string
	var spanBefore spanColumns
	var behindWarned *time.Time
	var held, wasPaused bool
	var reportedAt time.Time
	var incidentBefore incidentColumns
	var deliveryRevision int
	err := tx.QueryRow(ctx, `SELECT profile_id::text, title_id::text, version_id::text, file_start_ms,
			COALESCE(position_ms, file_start_ms), COALESCE(reported_position_ms, position_ms, file_start_ms),
			length_ms, moved_at = started_at, `+liveAtSQL(4, 3)+`, $4::timestamptz, plan,
			made_ms, made_at, recovery_ms, recovery_at, spent_ms, spent_at, behind_warned_at,
			COALESCE(held_at > reported_at, false), reported_at, paused, incident_used_ms, incident_at, incident_count, healthy_since, healthy_from_ms,
			delivery_revision, delivered_how, delivered_audio_track_id, delivered_hls_rendition_id, ended_at IS NULL
		FROM playbacks WHERE id = $1::uuid AND device_id = $2::uuid FOR UPDATE`,
		playbackID, deviceID, service.silenceMs(), clock).Scan(&move.ProfileID, &move.TitleID, &versionID, &fileStart, &lastMoved, &lastReported, &length, &neverMoved, &wasLive, &clock, &plan,
		&spanBefore.madeMs, &spanBefore.madeAt, &spanBefore.recoveryMs, &spanBefore.recoveryAt, &spanBefore.spentMs, &spanBefore.spentAt, &behindWarned, &held,
		&reportedAt, &wasPaused, &incidentBefore.usedMs, &incidentBefore.at, &incidentBefore.count, &incidentBefore.healthy, &incidentBefore.fromMs,
		&deliveryRevision, &deliveredRaw, &prevAudioTrack, &prevHLSRend, &unended)
	if errors.Is(err, pgx.ErrNoRows) {
		out.refusal = Ended
		return out, nil
	}
	if err != nil {
		return out, err
	}
	selectedProfile, app, err := people.DeviceProfileAppIn(ctx, tx, deviceID)
	if errors.Is(err, pgx.ErrNoRows) {
		// The device went away between its sign-in check and this report.
		selectedProfile = ""
	} else if err != nil {
		return out, err
	}
	out.app = app
	if wasLive && selectedProfile != "" {
		// Self-heal concurrent startPlayback vs revoke/block/unapprove races
		// (or transient end-disallowed errors on another replica) without
		// advancing places or keeping conversion reservations alive. A
		// concurrent sign-out clears selectedProfile above and keeps the
		// existing no-place-moved behavior without fabricating access-changed.
		allowed, err := people.DevicePlaybackAllowedIn(ctx, tx, deviceID, move.ProfileID)
		if err != nil {
			return out, err
		}
		if allowed {
			allowed, err = finding.PlaybackTitleAllowedIn(ctx, tx, move.ProfileID, move.TitleID, versionID)
			if err != nil {
				return out, err
			}
		}
		if !allowed {
			if _, err := tx.Exec(ctx, `UPDATE playbacks SET ended_at = $2::timestamptz, ended_because = $3
				WHERE id = $1::uuid AND ended_at IS NULL`,
				playbackID, clock, string(AccessChanged)); err != nil {
				return out, err
			}
			out.quietEnd = &endedPlayback{ID: playbackID, DeviceID: deviceID, TitleID: move.TitleID, VersionID: versionID,
				PositionMs: lastReported, Reason: string(AccessChanged)}
			out.refusal, out.profileID, out.accessEnded = AccessChanged, move.ProfileID, true
			return out, nil
		}
	}
	if positionMs > fileStart+furthest.Milliseconds() {
		out.refusal = Invalid
		return out, nil
	}
	// A player counting from zero reports a film whose clock starts before zero
	// as before its first moment; that is its beginning.
	positionMs = max(positionMs, fileStart)
	if length != nil {
		move.LengthMs = *length
	}
	move.PositionMs = positionMs - fileStart
	far := positionMs > lastMoved+moveMs || positionMs < lastMoved-moveMs
	// While the device acts as another profile, the playback keeps running and
	// its reported progress advances, but neither profile's place or watched
	// state moves and position_ms (where it last moved the place) stays put. A
	// profile removed meanwhile is the exception: it cannot be selected back,
	// so the playback keeps its place until the operator purges it.
	acts := move.ProfileID == selectedProfile
	if !acts && selectedProfile != "" {
		if acts, err = people.ProfileRemovedIn(ctx, tx, move.ProfileID); err != nil {
			return out, err
		}
	}
	moved := acts && (far || finishesNow(move, lastMoved-fileStart, neverMoved))

	var activeAudioTrack, activeHLSRend string
	if prevAudioTrack != nil {
		activeAudioTrack = *prevAudioTrack
	}
	if prevHLSRend != nil {
		activeHLSRend = *prevHLSRend
	}
	var updatedHow []byte
	audioChanged := false
	if wasLive && hlsRenditionID != "" {
		if trackID, rendID, nextHow, changed := applyReportedAudio(plan, deliveredRaw, activeAudioTrack, activeHLSRend, hlsRenditionID); changed {
			activeAudioTrack, activeHLSRend, updatedHow, audioChanged = trackID, rendID, nextHow, true
		}
	}

	var sample madeSample
	var nearing, fellBehind bool
	incidentNow := incidentBefore.incident()
	if wasLive {
		// A playback that waits out an incident is judged as a paused one: film that
		// is not made while no machine answers is the incident's, and the budget, not
		// the fall behind, says how long it is waited for.
		sample, fellBehind = service.fallBehindForAudio(ctx, tx, plan, activeAudioTrack, activeHLSRend, positionMs, lastReported, paused || incidentNow.open(clock), clock, spanBefore.span())
		sample.held = held
		switch {
		case fellBehind && decision == joinCheck:
			// Nothing is written: joining capacity is read on the pool, never
			// inside this transaction, whose locks and clock a wait would hold.
			out.hold = &sample
			return out, nil
		case fellBehind && decision == joinSpared:
			// The join resolved. The span is kept, so the next report shows
			// whether the new capacity saved the film.
			fellBehind = false
		case fellBehind && decision == joinOtherVersion && sample.version == retiredVersion:
			if planAllowsStreamMove(plan) {
				// Leave unlocked HLS playbacks alive so the next segment
				// fetch escalates cleanly to a new rendition stream instead of
				// ending with fell_behind_machine.
				fellBehind = false
				sample.write = false
			} else {
				out.otherVersion = true
				sample.restart()
			}
		case fellBehind:
			sample.restart() // The final made frontier goes on the ended row.
		}
		if !(decision == joinOtherVersion && sample.version == retiredVersion) {
			out.behind = service.fallingBehind(ctx, tx, playbackID, sample, behindWarned)
			nearing = sample.warns(behindWarned != nil)
		}
		out.sample = sample

		// A playback this report ends has nothing forgiven: its incident stays as it was.
		if !fellBehind {
			spent := incidentNow.used
			var forgiven bool
			incidentNow, forgiven = incidentNow.reported(clock, positionMs, reportInterval{
				elapsed: clock.Sub(reportedAt),
				advance: time.Duration(positionMs-lastReported) * time.Millisecond,
				paused:  wasPaused || paused,
			})
			if forgiven {
				out.forgiven = &spent
			}
		}
	}

	var live bool
	var because string
	written := sample.span.columns()
	incidentWritten := incidentNow.columns()
	var writeAudioTrack, writeHLSRend *string
	if audioChanged {
		writeAudioTrack, writeHLSRend = &activeAudioTrack, &activeHLSRend
	}
	// moved_at is taken at the row write, after the row lock: a move that
	// waited for the row is newer than one another device made meanwhile.
	err = tx.QueryRow(ctx, `UPDATE playbacks SET
			reported_at = CASE WHEN `+liveAtSQL(9, 8)+` THEN GREATEST($9::timestamptz, held_at) ELSE reported_at END,
			reported_position_ms = CASE WHEN `+liveAtSQL(9, 8)+` THEN $2 ELSE reported_position_ms END,
			position_ms = CASE WHEN `+liveAtSQL(9, 8)+` AND $3 THEN $2 ELSE position_ms END,
			paused = CASE WHEN `+liveAtSQL(9, 8)+` THEN $10 ELSE paused END,
			moved_at = CASE WHEN `+liveAtSQL(9, 8)+` AND $3 THEN GREATEST(clock_timestamp(), moved_at) ELSE moved_at END,
			made_ms = CASE WHEN `+liveAtSQL(9, 8)+` AND $6 THEN $4 ELSE made_ms END,
			made_at = CASE WHEN `+liveAtSQL(9, 8)+` AND $6 THEN $5 ELSE made_at END,
			recovery_ms = CASE WHEN `+liveAtSQL(9, 8)+` AND $6 THEN $11 ELSE recovery_ms END,
			recovery_at = CASE WHEN `+liveAtSQL(9, 8)+` AND $6 THEN $12 ELSE recovery_at END,
			spent_ms = CASE WHEN `+liveAtSQL(9, 8)+` AND $6 THEN $13 ELSE spent_ms END,
			spent_at = CASE WHEN `+liveAtSQL(9, 8)+` AND $6 THEN $14 ELSE spent_at END,
			incident_used_ms = CASE WHEN `+liveAtSQL(9, 8)+` THEN $15::bigint ELSE incident_used_ms END,
			incident_at = CASE WHEN `+liveAtSQL(9, 8)+` THEN $16::timestamptz ELSE incident_at END,
			incident_count = CASE WHEN `+liveAtSQL(9, 8)+` THEN $19::integer ELSE incident_count END,
			healthy_since = CASE WHEN `+liveAtSQL(9, 8)+` THEN $17::timestamptz ELSE healthy_since END,
			healthy_from_ms = CASE WHEN `+liveAtSQL(9, 8)+` THEN $18::bigint ELSE healthy_from_ms END,
			delivery_revision = CASE WHEN `+liveAtSQL(9, 8)+` AND $20 THEN delivery_revision + 1 ELSE delivery_revision END,
			delivered_how = CASE WHEN `+liveAtSQL(9, 8)+` AND $20 THEN $21::jsonb ELSE delivered_how END,
			delivered_audio_track_id = CASE WHEN `+liveAtSQL(9, 8)+` AND $20 THEN $22 ELSE delivered_audio_track_id END,
			delivered_hls_rendition_id = CASE WHEN `+liveAtSQL(9, 8)+` AND $20 THEN $23 ELSE delivered_hls_rendition_id END,
			ended_because = CASE WHEN `+liveAtSQL(9, 8)+` AND $7 THEN '`+string(ConversionStopped)+`'
				WHEN `+liveAtSQL(9, 8)+` THEN NULL
				WHEN ended_at IS NULL THEN 'silent' ELSE ended_because END,
			ended_at = CASE WHEN `+liveAtSQL(9, 8)+` AND $7 THEN $9::timestamptz
				WHEN `+liveAtSQL(9, 8)+` THEN NULL
				ELSE COALESCE(ended_at, `+silentEndSQL(8)+`) END
		WHERE id = $1::uuid
		RETURNING ended_at IS NULL, COALESCE(ended_because, ''), moved_at, delivery_revision`,
		playbackID, positionMs, moved, written.madeMs, written.madeAt, sample.write, fellBehind, service.silenceMs(), clock, paused,
		written.recoveryMs, written.recoveryAt, written.spentMs, written.spentAt,
		incidentWritten.usedMs, incidentWritten.at, incidentWritten.healthy, incidentWritten.fromMs, incidentWritten.count,
		audioChanged, updatedHow, writeAudioTrack, writeHLSRend).Scan(&live, &because, &move.At, &deliveryRevision)
	if err != nil {
		return out, err
	}
	if moved {
		if err := place.Record(ctx, tx, move); err != nil {
			return out, err
		}
	}
	endedNow := wasLive && fellBehind && !live
	if endedNow && !out.otherVersion {
		out.notice = service.recordFallBehind(ctx, tx, sample, spanBefore.madeAt)
	}
	if live {
		if !paused {
			_ = people.TouchDeviceActivity(ctx, tx, deviceID)
		}
		if audioChanged && service.Making != nil {
			if _, err := service.stopUnselectedAudioTx(ctx, tx, playbackID, plan, activeAudioTrack, activeHLSRend); err != nil {
				return out, err
			}
		}
		if audioChanged {
			nextReq := nextEpisodeRequestFromPlan(move.ProfileID, move.TitleID, versionID, plan, activeAudioTrack)
			out.nextEpisode = &nextReq
		}
		if nearing {
			out.endsSoon = ConversionStopped
		}
		out.deliveryRevision = deliveryRevision
		return out, nil
	}
	if endedNow {
		out.ended = &endedPlayback{ID: playbackID, DeviceID: deviceID, TitleID: move.TitleID, VersionID: versionID,
			PositionMs: positionMs, Reason: because}
	} else if unended && !wasLive {
		// This report found it silent and its UPDATE recorded the end.
		out.quietEnd = &endedPlayback{ID: playbackID, DeviceID: deviceID, TitleID: move.TitleID, VersionID: versionID,
			PositionMs: lastReported, Reason: because}
	}
	out.refusal, out.profileID = endedBecause(because), move.ProfileID
	return out, nil
}

// stopUnselectedAudioTx removes this playback's active viewer rows (and cancels
// any unshared audio jobs) for audio streams other than the reported active
// rendition so an in-session language switch frees its old slot at audioBound
// while still allowing the live playback to switch back later. It reports
// whether any viewer row or job for an unselected audio stream was left.
func (service *Service) stopUnselectedAudioTx(ctx context.Context, tx pgx.Tx, playbackID string, planRaw []byte, activeTrackID, activeRendID string) (bool, error) {
	var parsed Plan
	if err := json.Unmarshal(planRaw, &parsed); err != nil || !parsed.isSeparateAudio() {
		return false, nil
	}
	active, ok := findPlanAudioMember(parsed, activeTrackID, activeRendID)
	if !ok {
		return false, nil
	}
	activeHash := parsed.Streams[active.Stream].Hash
	stopped := map[string]bool{}
	changed := false
	for _, stream := range parsed.Streams {
		if !stream.Spec.AudioOnly || stream.Hash == "" || stream.Hash == activeHash || stopped[stream.Hash] {
			continue
		}
		stopped[stream.Hash] = true
		left, err := service.Making.LeaveSpecTx(ctx, tx, playbackID, stream.Hash)
		if err != nil {
			return changed, err
		}
		if left {
			changed = true
		}
	}
	return changed, nil
}

// stopUnselectedAudio runs stopUnselectedAudioTx when playbackID is live and
// has an explicitly reported active audio rendition matching streamName.
// Requests sent before any switch report (both delivered columns empty) leave
// concurrent audio overlap untouched.
func (service *Service) stopUnselectedAudio(ctx context.Context, playbackID, streamName string) (bool, error) {
	if service.Pool == nil || service.Making == nil || playbackID == "" || streamName == "" {
		return false, nil
	}
	var changed bool
	err := pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
		var planRaw []byte
		var trackID, rendID *string
		if err := tx.QueryRow(ctx, `SELECT plan, delivered_audio_track_id, delivered_hls_rendition_id
			FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL FOR SHARE`, playbackID).Scan(&planRaw, &trackID, &rendID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		var t, r string
		if trackID != nil {
			t = *trackID
		}
		if rendID != nil {
			r = *rendID
		}
		if t == "" && r == "" {
			return nil
		}
		var parsed Plan
		if err := json.Unmarshal(planRaw, &parsed); err != nil || !parsed.isSeparateAudio() {
			return nil
		}
		active, ok := findPlanAudioMember(parsed, t, r)
		if !ok || active.Stream != streamName {
			return nil
		}
		var err error
		changed, err = service.stopUnselectedAudioTx(ctx, tx, playbackID, planRaw, t, r)
		return err
	})
	return changed, err
}

// finishesNow says that a report in the last 5 % finishes the title though it
// moved less than moveMs: it crossed into the last 5 %, or its playback started
// there and has not moved the place yet. Once it has, a player paused in the
// credits doesn't move the place again.
func finishesNow(move place.Move, lastPositionMs int64, neverMoved bool) bool {
	if !place.Finishes(move.PositionMs, move.LengthMs) {
		return false
	}
	return neverMoved || !place.Finishes(max(0, lastPositionMs), move.LengthMs)
}

// End ends the device's playback. Ending one that has already ended, or one the
// device doesn't have, changes nothing. app is the device's, for the log.
func (service *Service) End(ctx context.Context, deviceID, app, playbackID string) error {
	if !idShape.MatchString(playbackID) {
		return nil
	}
	playbackID = strings.ToLower(playbackID)
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := service.Pool.Query(ctx, `UPDATE playbacks SET
			ended_because = CASE WHEN `+liveSQL(3)+` THEN 'ended' ELSE 'silent' END,
			ended_at = CASE WHEN `+liveSQL(3)+` THEN now() ELSE `+silentEndSQL(3)+` END
		WHERE id = $1::uuid AND device_id = $2::uuid AND ended_at IS NULL
		RETURNING `+endedColumns,
		playbackID, deviceID, service.silenceMs())
	if err != nil {
		return err
	}
	ended, err := pgx.CollectRows(rows, pgx.RowToStructByPos[endedPlayback])
	for _, each := range ended {
		logEnd(service.log(), each, app)
		service.stopWork(ctx, playbackID, each.ProfileID, deviceID)
	}
	return err
}

// stopWork ends at once what Making does for the playback and nobody else
// watches. A failure leaves the work to end when nobody asks for it.
func (service *Service) stopWork(ctx context.Context, playbackID, profileID, deviceID string) {
	if service.Making == nil {
		return
	}
	if err := service.Making.Stop(ctx, profileID, playbackID, deviceID, ""); err != nil {
		service.log().Warn("stopping an ended playback's conversion failed; it ends when nobody asks for it",
			"playback", playbackID, "device", deviceID, "error", err)
	}
}

// Live is one live playback as the operator's list shows it: its title, how it
// is delivered, whether it is playing or paused, and the profile and device it
// belongs to. It names no link, viewer history or preference.
type LivePlayback struct {
	ID         string
	ProfileID  string
	DeviceID   string
	Title      string
	Delivery   string // file, converted or reencoded, as the active gauge names them.
	State      string // playing or paused.
	StartedAt  time.Time
	ReportedAt time.Time
}

// ErrNoLivePlayback is an id that names no live playback.
var ErrNoLivePlayback = errors.New("no live playback has that id")

// Live lists the playbacks that are live now, oldest start first.
func Live(ctx context.Context, pool *pgxpool.Pool) ([]LivePlayback, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := pool.Query(ctx, `SELECT p.id::text, p.profile_id::text, p.device_id::text, COALESCE(i.name, ''),
			CASE WHEN COALESCE(NULLIF(p.plan->>'delivery', ''), 'file') = 'file' THEN 'file'
				WHEN COALESCE((p.plan->>'reencoded')::boolean, false) THEN 'reencoded'
				ELSE 'converted' END,
			CASE WHEN p.paused THEN 'paused' ELSE 'playing' END,
			p.started_at, p.reported_at
		FROM playbacks p LEFT JOIN items i ON i.id = p.title_id
		WHERE `+liveSQL(1)+`
		ORDER BY p.started_at, p.id`, Silence.Milliseconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[LivePlayback])
}

// StopLive ends one live playback by id, leaving its device signed in and its
// account and other playbacks as they are, and stops the conversion work that
// only this playback watched. A playback that is no longer live is not stopped.
func StopLive(ctx context.Context, pool *pgxpool.Pool, playbackID string) error {
	if !idShape.MatchString(playbackID) {
		return ErrNoLivePlayback
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = 'ended'
			WHERE id = $1::uuid AND `+liveSQL(2)+`
			RETURNING id::text, profile_id::text, device_id::text`, playbackID, Silence.Milliseconds())
		if err != nil {
			return err
		}
		type stoppedPlayback struct{ ID, ProfileID, DeviceID string }
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stoppedPlayback])
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return ErrNoLivePlayback
		}
		making := &transcode.Jobs{Pool: pool}
		for _, each := range found {
			if err := making.StopTx(ctx, tx, each.ProfileID, each.ID, each.DeviceID, ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// ErrPersonPlaying is a purge of a person one of whose playbacks is live: it
// ends nothing that someone watches.
var ErrPersonPlaying = errors.New("a playback of that person is live")

// ForgetPersonIn deletes what a purged person's viewing left behind, inside the
// purge's own transaction: their playbacks, the places those moved, and the
// conversion work's record of who watched. A playback that is live refuses it,
// and the purge's transaction ends without deleting anything.
func ForgetPersonIn(ctx context.Context, tx pgx.Tx, profileID string) error {
	// The playbacks go before the places they moved: a report in flight holds its
	// playback until it has written its place, so it finishes before they go,
	// and one that comes after finds no playback and writes none. Each is judged
	// by the delete that takes it, not by a look beforehand: one that is live by
	// the time the delete reaches it refuses the purge, and the rollback keeps it.
	var playing bool
	if err := tx.QueryRow(ctx, `WITH gone AS (DELETE FROM playbacks WHERE profile_id = $1::uuid RETURNING `+liveSQL(2)+` AS live)
		SELECT COALESCE(bool_or(live), false) FROM gone`, profileID, Silence.Milliseconds()).Scan(&playing); err != nil {
		return err
	}
	if playing {
		return ErrPersonPlaying
	}
	if err := place.ForgetIn(ctx, tx, profileID); err != nil {
		return err
	}
	return transcode.ForgetPersonIn(ctx, tx, profileID)
}

// Link is the live playback a link opens, and what it may send.
type Link struct {
	PlaybackID string
	TitleID    string
	VersionID  string
	ProfileID  string
	DeviceID   string
	// App is the device's app, for the operator's counters.
	App  string
	Plan Plan
	// PositionMs is where the playback last reported, on the version's clock.
	PositionMs int64
	// StoreFailing is whether its requests have found the made location failing.
	StoreFailing bool
	// DeliveryRevision is 0 while delivery still matches Play's plan and > 0
	// once a mid-play change has been persisted.
	DeliveryRevision int
	// FallbackRecorded is true once a copy fallback re-encode has been recorded
	// in delivered_how (independent of earlier non-picture changes).
	FallbackRecorded bool
}

// OpenLink is the playback the link secret opens: Ended unless it is live and
// its device still signed in. Both are asked of the database each time; an error
// is neither yes nor no. A database that goes away for a moment is waited for.
func (service *Service) OpenLink(ctx context.Context, secret string) (Link, error) {
	if !secretShape.MatchString(secret) {
		return Link{}, Ended
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var link Link
	var plan []byte
	var live, signedIn bool
	err := service.readAgain(ctx, func() error {
		err := service.Pool.QueryRow(ctx, `SELECT id::text, title_id::text, version_id::text, profile_id::text, device_id::text, plan, `+liveSQL(2)+`,
				COALESCE(reported_position_ms, position_ms, file_start_ms), store_failing_since IS NOT NULL,
				delivery_revision, COALESCE(delivered_how->'why' ? $3, false)
			FROM playbacks WHERE link_hash = $1`, hashOf(secret), service.silenceMs(), fallbackWhyCode).
			Scan(&link.PlaybackID, &link.TitleID, &link.VersionID, &link.ProfileID, &link.DeviceID, &plan, &live, &link.PositionMs, &link.StoreFailing, &link.DeliveryRevision, &link.FallbackRecorded)
		if err != nil || !live {
			return err
		}
		signedIn, link.App, err = people.DevicePlaybackAllowed(ctx, service.Pool, link.DeviceID, link.ProfileID)
		if err != nil || !signedIn {
			return err
		}
		signedIn, err = finding.PlaybackTitleAllowed(ctx, service.Pool, link.ProfileID, link.TitleID, link.VersionID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Link{}, Ended
	}
	if err != nil {
		return Link{}, err
	}
	if !live || !signedIn {
		return Link{}, Ended
	}
	if err := json.Unmarshal(plan, &link.Plan); err != nil {
		return Link{}, err
	}
	// A newer replica's plan: a retry reaches one that reads it.
	if link.Plan.Revision > planRevision {
		return Link{}, WaitAgain
	}
	return link, nil
}

// EndBecause ends a live playback for what its link found: FilmChanged,
// FilmGone or ConversionStopped.
func (service *Service) EndBecause(ctx context.Context, link Link, reason Refusal) error {
	_, err := service.endBecause(ctx, link, reason, causeOf(reason), nil)
	return err
}

// endBecause is EndBecause with the cause the operator's log names, and an
// optional hook called once, before stopWork cancels the jobs, only when this
// call ended a live playback.
func (service *Service) endBecause(ctx context.Context, link Link, reason Refusal, why cause, beforeStop func()) (bool, error) {
	playbackID := link.PlaybackID
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := service.Pool.Query(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = $2
		WHERE id = $1::uuid AND `+liveSQL(3)+`
		RETURNING `+endedColumns,
		playbackID, string(reason), service.silenceMs())
	if err != nil {
		return false, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[endedPlayback])
	if err != nil {
		return false, err
	}
	for _, each := range found {
		service.logEnded(each, link.App, why)
	}
	if len(found) > 0 && beforeStop != nil {
		beforeStop()
	}
	for _, each := range found {
		service.stopWork(ctx, playbackID, each.ProfileID, each.DeviceID)
	}
	return len(found) > 0, nil
}

// endedBecause is the refusal a report gets for how its playback ended.
func endedBecause(because string) Refusal {
	switch Refusal(because) {
	case FilmChanged, FilmGone, ConversionStopped, AccessChanged:
		return Refusal(because)
	}
	return Ended
}

// DevicePlaying reports whether deviceID currently has at least one live,
// unpaused playback. Used to pause shared-device idle timeouts while a film
// is actively playing.
func DevicePlaying(ctx context.Context, pool *pgxpool.Pool, deviceID string) (bool, error) {
	if !idShape.MatchString(deviceID) {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var playing bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM playbacks
		WHERE device_id = $1::uuid AND NOT paused AND `+liveSQL(2)+`
	)`, deviceID, Silence.Milliseconds()).Scan(&playing)
	return playing, err
}

// EndForDevice ends every live playback on deviceID with reason and stops
// conversion work that nobody else watches.
func EndForDevice(ctx context.Context, pool *pgxpool.Pool, deviceID string, reason Refusal) error {
	if !idShape.MatchString(deviceID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var ended []endedPlayback
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := lockDevice(ctx, tx, deviceID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = $2
			WHERE device_id = $1::uuid AND `+liveSQL(3)+`
			RETURNING `+endedColumns,
			deviceID, string(reason), Silence.Milliseconds())
		if err != nil {
			return err
		}
		ended, err = pgx.CollectRows(rows, pgx.RowToStructByPos[endedPlayback])
		if err != nil || len(ended) == 0 {
			return err
		}
		making := &transcode.Jobs{Pool: pool}
		for _, each := range ended {
			if err := making.StopTx(ctx, tx, each.ProfileID, each.ID, deviceID, ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		logEnds(ctx, pool, slog.Default(), ended)
	}
	return err
}

// EndForProfile ends every live playback belonging to profileID with reason
// and stops conversion work that nobody else watches.
func EndForProfile(ctx context.Context, pool *pgxpool.Pool, profileID string, reason Refusal) error {
	if !idShape.MatchString(profileID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var ended []endedPlayback
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = $2
			WHERE profile_id = $1::uuid AND `+liveSQL(3)+`
			RETURNING `+endedColumns,
			profileID, string(reason), Silence.Milliseconds())
		if err != nil {
			return err
		}
		ended, err = pgx.CollectRows(rows, pgx.RowToStructByPos[endedPlayback])
		if err != nil || len(ended) == 0 {
			return err
		}
		making := &transcode.Jobs{Pool: pool}
		for _, each := range ended {
			if err := making.StopTx(ctx, tx, profileID, each.ID, each.DeviceID, ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		logEnds(ctx, pool, slog.Default(), ended)
	}
	return err
}

// EndDisallowedForProfile ends every live playback belonging to profileID
// whose title or version is no longer allowed according to isAllowed, with
// reason, and stops conversion work that nobody else watches.
func EndDisallowedForProfile(ctx context.Context, pool *pgxpool.Pool, profileID string,
	isAllowed func(ctx context.Context, tx pgx.Tx, profileID, titleID, versionID string) (bool, error), reason Refusal) error {
	if !idShape.MatchString(profileID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var ended []endedPlayback
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text, device_id::text, title_id::text, version_id::text
			FROM playbacks
			WHERE profile_id = $1::uuid AND `+liveSQL(2)+`
			FOR UPDATE`,
			profileID, Silence.Milliseconds())
		if err != nil {
			return err
		}
		type liveRow struct{ ID, DeviceID, TitleID, VersionID string }
		liveRows, err := pgx.CollectRows(rows, pgx.RowToStructByPos[liveRow])
		if err != nil || len(liveRows) == 0 {
			return err
		}
		var stop []liveRow
		for _, each := range liveRows {
			allowed, err := isAllowed(ctx, tx, profileID, each.TitleID, each.VersionID)
			if err != nil {
				return err
			}
			if !allowed {
				stop = append(stop, each)
			}
		}
		if len(stop) == 0 {
			return nil
		}
		stopIDs := make([]string, len(stop))
		for i, each := range stop {
			stopIDs[i] = each.ID
		}
		updated, err := tx.Query(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = $2
			WHERE id = ANY($1::uuid[]) AND ended_at IS NULL
			RETURNING `+endedColumns,
			stopIDs, string(reason))
		if err != nil {
			return err
		}
		if ended, err = pgx.CollectRows(updated, pgx.RowToStructByPos[endedPlayback]); err != nil {
			return err
		}
		making := &transcode.Jobs{Pool: pool}
		for _, each := range stop {
			if err := making.StopTx(ctx, tx, profileID, each.ID, each.DeviceID, ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		logEnds(ctx, pool, slog.Default(), ended)
	}
	return err
}

// EndForAccount ends every live playback belonging to accountID with reason
// and stops conversion work that nobody else watches.
func EndForAccount(ctx context.Context, pool *pgxpool.Pool, accountID string, reason Refusal) error {
	if !idShape.MatchString(accountID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE playbacks p SET ended_at = now(), ended_because = $2
			FROM devices d
			WHERE p.device_id = d.id AND d.account_id = $1::uuid AND `+liveSQL(3)+`
			RETURNING p.id::text, p.profile_id::text, p.device_id::text`,
			accountID, string(reason), Silence.Milliseconds())
		if err != nil {
			return err
		}
		type stoppedPlayback struct{ ID, ProfileID, DeviceID string }
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stoppedPlayback])
		if err != nil || len(found) == 0 {
			return err
		}
		making := &transcode.Jobs{Pool: pool}
		for _, each := range found {
			if err := making.StopTx(ctx, tx, each.ProfileID, each.ID, each.DeviceID, ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// Keep is how long a playback's record stays after it ended or fell silent.
const Keep = 7 * 24 * time.Hour

// DeleteOld deletes the records of playbacks that ended, or fell silent, over
// Keep ago, and the failure traces of that age. A live playback is never
// deleted, and a deleted one's link and reports are refused as any ended
// one's are.
func (service *Service) DeleteOld(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := service.Pool.Exec(ctx, `DELETE FROM playbacks
		WHERE COALESCE(ended_at, `+silentEndSQL(1)+`) < now() - $2::bigint * interval '1 millisecond'`,
		service.silenceMs(), Keep.Milliseconds()); err != nil {
		return err
	}
	_, err := service.Pool.Exec(ctx, `DELETE FROM playback_failures
		WHERE at < now() - $1::bigint * interval '1 millisecond'`, Keep.Milliseconds())
	return err
}
