package playback

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/people"
	"jellyscale/internal/place"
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
// endsSoon is the reason a live playback is forecast to end with
// (ConversionStopped while a conversion is heading to fall behind within a
// report interval), or "" when none. It never holds back an end.
func (service *Service) Report(ctx context.Context, deviceID, playbackID string, positionMs int64, paused bool) (endsSoon Refusal, err error) {
	if !idShape.MatchString(playbackID) {
		return "", Ended
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var refusal Refusal
	var profileID string
	var ended *fellBehindEnd
	var notice *fallBehindNotice
	var behind *behindNotice
	err = pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
		var err error
		refusal, profileID, ended, notice, behind, endsSoon, err = service.report(ctx, tx, deviceID, playbackID, positionMs, paused)
		return err
	})
	if err != nil {
		return "", err
	}
	service.emitBehind(behind)
	if ended != nil {
		service.emitFallBehind(notice)
		why := fellBehindMachines
		if notice != nil && notice.cause == "store" {
			why = fellBehindStore
		}
		service.logEnded(playbackID, ended.titleID, ended.versionID, ended.positionMs, ConversionStopped, why)
		// This report ended the playback: cancel its own job and helpers at once
		// so the workers do not keep encoding for an ended playback.
		service.stopWork(ctx, playbackID, profileID, deviceID)
	}
	if refusal != "" {
		return "", refusal
	}
	if service.Making != nil {
		if err := service.Making.TouchReservation(ctx, playbackID); err != nil {
			slog.Warn("refreshing an unfetched playback's reservation failed", "playback", playbackID, "error", err)
		}
	}
	return endsSoon, nil
}

// report is Report's one transaction. The device lock comes before the row is
// read, so a report cannot refresh a playback a Play is counting or evicting.
// The clock is read after the lock too: now() is the transaction's start, which
// can be before a lock wait and would move reported_at backwards.
// A playback that is no longer live (already ended or past the silence limit)
// is never judged for falling behind, so a late report neither returns
// conversion-stopped for a silent playback nor writes a duplicate record.
func (service *Service) report(ctx context.Context, tx pgx.Tx, deviceID, playbackID string, positionMs int64, paused bool) (Refusal, string, *fellBehindEnd, *fallBehindNotice, *behindNotice, Refusal, error) {
	if err := lockDevice(ctx, tx, deviceID); err != nil {
		return "", "", nil, nil, nil, "", err
	}
	var clock time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&clock); err != nil {
		return "", "", nil, nil, nil, "", err
	}
	var move place.Move
	var versionID string
	var fileStart, lastPosition int64
	var length *int64
	var neverMoved, wasLive bool
	var plan []byte
	var madeBefore *int64
	var madeAtBefore *time.Time
	var behindWarned *time.Time
	err := tx.QueryRow(ctx, `SELECT profile_id::text, title_id::text, version_id::text, file_start_ms, COALESCE(position_ms, file_start_ms),
			length_ms, moved_at = started_at, `+liveAtSQL(4, 3)+`, $4::timestamptz, plan, made_ms, made_at, behind_warned_at
		FROM playbacks WHERE id = $1::uuid AND device_id = $2::uuid FOR UPDATE`,
		playbackID, deviceID, service.silenceMs(), clock).Scan(&move.ProfileID, &move.TitleID, &versionID, &fileStart, &lastPosition, &length, &neverMoved, &wasLive, &clock, &plan, &madeBefore, &madeAtBefore, &behindWarned)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ended, "", nil, nil, nil, "", nil
	}
	if err != nil {
		return "", "", nil, nil, nil, "", err
	}
	if positionMs > fileStart+furthest.Milliseconds() {
		return Invalid, "", nil, nil, nil, "", nil
	}
	// A player counting from zero reports a film whose clock starts before zero
	// as before its first moment; that is its beginning.
	positionMs = max(positionMs, fileStart)
	if length != nil {
		move.LengthMs = *length
	}
	move.PositionMs = positionMs - fileStart
	far := positionMs > lastPosition+moveMs || positionMs < lastPosition-moveMs
	moved := far || finishesNow(move, lastPosition-fileStart, neverMoved)

	var sample madeSample
	var nearing, fellBehind bool
	var behind *behindNotice
	if wasLive {
		sample, fellBehind = service.fallBehind(ctx, tx, plan, positionMs, lastPosition, paused, clock, madeBefore, madeAtBefore)
		behind = service.fallingBehind(ctx, tx, playbackID, sample, behindWarned)
		nearing = sample.endsSoon()
	}

	var live bool
	var because string
	// moved_at is taken at the row write, after the row lock: a move that
	// waited for the row is newer than one another device made meanwhile.
	err = tx.QueryRow(ctx, `UPDATE playbacks SET
			reported_at = CASE WHEN `+liveAtSQL(9, 8)+` THEN $9::timestamptz ELSE reported_at END,
			position_ms = CASE WHEN `+liveAtSQL(9, 8)+` AND $3 THEN $2 ELSE position_ms END,
			moved_at = CASE WHEN `+liveAtSQL(9, 8)+` AND $3 THEN GREATEST(clock_timestamp(), moved_at) ELSE moved_at END,
			made_ms = CASE WHEN `+liveAtSQL(9, 8)+` AND $6 THEN $4 ELSE made_ms END,
			made_at = CASE WHEN `+liveAtSQL(9, 8)+` AND $6 THEN $5 ELSE made_at END,
			ended_because = CASE WHEN `+liveAtSQL(9, 8)+` AND $7 THEN '`+string(ConversionStopped)+`'
				WHEN `+liveAtSQL(9, 8)+` THEN NULL
				WHEN ended_at IS NULL THEN 'silent' ELSE ended_because END,
			ended_at = CASE WHEN `+liveAtSQL(9, 8)+` AND $7 THEN $9::timestamptz
				WHEN `+liveAtSQL(9, 8)+` THEN NULL
				ELSE COALESCE(ended_at, `+silentEndSQL(8)+`) END
		WHERE id = $1::uuid
		RETURNING ended_at IS NULL, COALESCE(ended_because, ''), moved_at`,
		playbackID, positionMs, moved, sample.madeMs, sample.at, sample.write, fellBehind, service.silenceMs(), clock).Scan(&live, &because, &move.At)
	if err != nil {
		return "", "", nil, nil, nil, "", err
	}
	if moved {
		if err := place.Record(ctx, tx, move); err != nil {
			return "", "", nil, nil, nil, "", err
		}
	}
	endedNow := wasLive && fellBehind && !live
	var notice *fallBehindNotice
	if endedNow {
		notice = service.recordFallBehind(ctx, tx, sample, madeAtBefore)
	}
	if live {
		var endsSoon Refusal
		if nearing {
			endsSoon = ConversionStopped
		}
		return "", "", nil, nil, behind, endsSoon, nil
	}
	var ended *fellBehindEnd
	if endedNow {
		ended = &fellBehindEnd{titleID: move.TitleID, versionID: versionID, positionMs: positionMs}
	}
	return endedBecause(because), move.ProfileID, ended, notice, behind, "", nil
}

// fellBehindEnd is the playback a report ended as fallen behind, for the operator's log.
type fellBehindEnd struct {
	titleID, versionID string
	positionMs         int64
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
// device doesn't have, changes nothing.
func (service *Service) End(ctx context.Context, deviceID, playbackID string) error {
	if !idShape.MatchString(playbackID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := service.Pool.Query(ctx, `UPDATE playbacks SET
			ended_because = CASE WHEN `+liveSQL(3)+` THEN 'ended' ELSE 'silent' END,
			ended_at = CASE WHEN `+liveSQL(3)+` THEN now() ELSE `+silentEndSQL(3)+` END
		WHERE id = $1::uuid AND device_id = $2::uuid AND ended_at IS NULL
		RETURNING profile_id::text`,
		playbackID, deviceID, service.silenceMs())
	if err != nil {
		return err
	}
	ended, err := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, profileID := range ended {
		service.stopWork(ctx, playbackID, profileID, deviceID)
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
		slog.Warn("stopping an ended playback's conversion failed; it ends when nobody asks for it", "error", err)
	}
}

// Link is the live playback a link opens, and what it may send.
type Link struct {
	PlaybackID string
	TitleID    string
	ProfileID  string
	DeviceID   string
	Plan       Plan
	// PositionMs is where the playback last moved, on the version's clock.
	PositionMs int64
	// StoreFailing is whether its requests have found the made location failing.
	StoreFailing bool
}

// OpenLink is the playback the link secret opens: Ended unless it is live and
// its device still signed in. Both are asked of the database each time; an error
// is neither yes nor no.
func (service *Service) OpenLink(ctx context.Context, secret string) (Link, error) {
	if !secretShape.MatchString(secret) {
		return Link{}, Ended
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var link Link
	var plan []byte
	var live bool
	err := service.Pool.QueryRow(ctx, `SELECT id::text, title_id::text, profile_id::text, device_id::text, plan, `+liveSQL(2)+`,
			COALESCE(position_ms, file_start_ms), store_failing_since IS NOT NULL
		FROM playbacks WHERE link_hash = $1`, hashOf(secret), service.silenceMs()).
		Scan(&link.PlaybackID, &link.TitleID, &link.ProfileID, &link.DeviceID, &plan, &live, &link.PositionMs, &link.StoreFailing)
	if errors.Is(err, pgx.ErrNoRows) {
		return Link{}, Ended
	}
	if err != nil {
		return Link{}, err
	}
	if !live {
		return Link{}, Ended
	}
	signedIn, err := people.DeviceSignedIn(ctx, service.Pool, link.DeviceID)
	if err != nil {
		return Link{}, err
	}
	if !signedIn {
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
func (service *Service) EndBecause(ctx context.Context, playbackID string, reason Refusal) error {
	_, err := service.endBecause(ctx, playbackID, reason, causeOf(reason), nil)
	return err
}

// endBecause is EndBecause with the cause the operator's log names, and an
// optional hook called once, before stopWork cancels the jobs, only when this
// call ended a live playback.
func (service *Service) endBecause(ctx context.Context, playbackID string, reason Refusal, why cause, beforeStop func()) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := service.Pool.Query(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = $2
		WHERE id = $1::uuid AND `+liveSQL(3)+`
		RETURNING profile_id::text, device_id::text, title_id::text, version_id::text, COALESCE(position_ms, file_start_ms)`,
		playbackID, string(reason), service.silenceMs())
	if err != nil {
		return false, err
	}
	type ended struct {
		ProfileID, DeviceID, TitleID, VersionID string
		PositionMs                              int64
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ended])
	if err != nil {
		return false, err
	}
	for _, each := range found {
		service.logEnded(playbackID, each.TitleID, each.VersionID, each.PositionMs, reason, why)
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
	case FilmChanged, FilmGone, ConversionStopped:
		return Refusal(because)
	}
	return Ended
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
