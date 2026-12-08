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
func (service *Service) Report(ctx context.Context, deviceID, playbackID string, positionMs int64) error {
	if !idShape.MatchString(playbackID) {
		return Ended
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var refusal Refusal
	var profileID string
	var endedNow bool
	err := pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
		var err error
		refusal, profileID, endedNow, err = service.report(ctx, tx, deviceID, playbackID, positionMs)
		return err
	})
	if err != nil {
		return err
	}
	if endedNow {
		// This report ended the playback: the film's own job and its helpers hold no room past it.
		service.stopWork(ctx, playbackID, profileID, deviceID)
	}
	if refusal != "" {
		return refusal
	}
	return nil
}

// report is Report's one transaction. The playback's row is held from the
// first statement, so two reports of one playback land in the order the
// database took them, and the place's time is read only once it is held.
func (service *Service) report(ctx context.Context, tx pgx.Tx, deviceID, playbackID string, positionMs int64) (Refusal, string, bool, error) {
	var move place.Move
	var fileStart, lastPosition int64
	var length *int64
	var neverMoved, wasLive bool
	var plan []byte
	var madeBefore *int64
	var madeAtBefore *time.Time
	err := tx.QueryRow(ctx, `SELECT profile_id::text, title_id::text, file_start_ms, COALESCE(position_ms, file_start_ms),
			length_ms, moved_at = started_at, ended_at IS NULL, plan, made_ms, made_at
		FROM playbacks WHERE id = $1::uuid AND device_id = $2::uuid FOR UPDATE`,
		playbackID, deviceID).Scan(&move.ProfileID, &move.TitleID, &fileStart, &lastPosition, &length, &neverMoved, &wasLive, &plan, &madeBefore, &madeAtBefore)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ended, "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if positionMs > fileStart+furthest.Milliseconds() {
		return Invalid, "", false, nil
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
	sample, ended := service.fallBehind(ctx, plan, positionMs, lastPosition, madeBefore, madeAtBefore)
	var live bool
	var because string
	err = tx.QueryRow(ctx, `UPDATE playbacks SET
			reported_at = CASE WHEN `+liveSQL(8)+` THEN now() ELSE reported_at END,
			position_ms = CASE WHEN `+liveSQL(8)+` AND $3 THEN $2 ELSE position_ms END,
			moved_at = CASE WHEN `+liveSQL(8)+` AND $3 THEN GREATEST(clock_timestamp(), moved_at) ELSE moved_at END,
			made_ms = CASE WHEN `+liveSQL(8)+` AND $6 THEN $4 ELSE made_ms END,
			made_at = CASE WHEN `+liveSQL(8)+` AND $6 THEN $5 ELSE made_at END,
			ended_because = CASE WHEN $7 AND ended_at IS NULL THEN '`+string(ConversionStopped)+`'
				WHEN `+liveSQL(8)+` THEN NULL
				WHEN ended_at IS NULL THEN 'silent' ELSE ended_because END,
			ended_at = CASE WHEN $7 AND ended_at IS NULL THEN now()
				WHEN `+liveSQL(8)+` THEN NULL
				ELSE COALESCE(ended_at, `+silentEndSQL(8)+`) END
		WHERE id = $1::uuid
		RETURNING ended_at IS NULL, COALESCE(ended_because, ''), moved_at`,
		playbackID, positionMs, moved, sample.madeMs, sample.at, sample.write, ended, service.silenceMs()).Scan(&live, &because, &move.At)
	if err != nil {
		return "", "", false, err
	}
	if moved {
		if err := place.Record(ctx, tx, move); err != nil {
			return "", "", false, err
		}
	}
	// Only the report that ends a live playback writes the cause and counts the end; a report after the end changes neither.
	endedNow := ended && wasLive
	if endedNow {
		service.noteFallBehind(ctx, tx, plan, sample)
	}
	if live {
		return "", "", false, nil
	}
	return endedBecause(because), move.ProfileID, endedNow, nil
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
	err := service.Pool.QueryRow(ctx, `SELECT id::text, profile_id::text, device_id::text, plan, `+liveSQL(2)+`,
			COALESCE(position_ms, file_start_ms), store_failing_since IS NOT NULL
		FROM playbacks WHERE link_hash = $1`, hashOf(secret), service.silenceMs()).
		Scan(&link.PlaybackID, &link.ProfileID, &link.DeviceID, &plan, &live, &link.PositionMs, &link.StoreFailing)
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
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := service.Pool.Query(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = $2
		WHERE id = $1::uuid AND `+liveSQL(3)+` RETURNING profile_id::text, device_id::text`, playbackID, string(reason), service.silenceMs())
	if err != nil {
		return err
	}
	type ended struct{ ProfileID, DeviceID string }
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ended])
	for _, each := range found {
		service.stopWork(ctx, playbackID, each.ProfileID, each.DeviceID)
	}
	return err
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
// Keep ago. A live playback is never deleted, and a deleted one's link and
// reports are refused as any ended one's are.
func (service *Service) DeleteOld(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err := service.Pool.Exec(ctx, `DELETE FROM playbacks
		WHERE COALESCE(ended_at, `+silentEndSQL(1)+`) < now() - $2::bigint * interval '1 millisecond'`,
		service.silenceMs(), Keep.Milliseconds())
	return err
}
