package playback

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/people"
	"jellyscale/internal/place"
)

// A link secret is 32 bytes as unpadded base64url.
var secretShape = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// Report keeps the device's playback live at the position, on the version's own
// clock, and keeps it as the viewer's place. A playback that has ended refuses
// with why, and its position is still the place. One that fell silent has ended:
// the same statement records its end, so no later report revives it.
func (service *Service) Report(ctx context.Context, deviceID, playbackID string, positionMs int64) error {
	if !idShape.MatchString(playbackID) {
		return Ended
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var live bool
	var because, profileID, titleID string
	var fileStart int64
	err := service.Pool.QueryRow(ctx, `UPDATE playbacks SET
			reported_at = CASE WHEN `+liveSQL(4)+` THEN now() ELSE reported_at END,
			position_ms = CASE WHEN `+liveSQL(4)+` THEN $3 ELSE position_ms END,
			ended_because = CASE WHEN `+liveSQL(4)+` THEN NULL WHEN ended_at IS NULL THEN 'silent' ELSE ended_because END,
			ended_at = CASE WHEN `+liveSQL(4)+` THEN NULL ELSE COALESCE(ended_at, `+silentEndSQL(4)+`) END
		WHERE id = $1::uuid AND device_id = $2::uuid
		RETURNING ended_at IS NULL, COALESCE(ended_because, ''), profile_id::text, title_id::text, file_start_ms`,
		playbackID, deviceID, positionMs, service.silenceMs()).Scan(&live, &because, &profileID, &titleID, &fileStart)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ended
	}
	if err != nil {
		return err
	}
	if err := place.Record(ctx, service.Pool, profileID, titleID, max(0, positionMs-fileStart)); err != nil {
		return err
	}
	if live {
		return nil
	}
	return endedBecause(because)
}

// End ends the device's playback. Ending one that has already ended, or one the
// device doesn't have, changes nothing.
func (service *Service) End(ctx context.Context, deviceID, playbackID string) error {
	if !idShape.MatchString(playbackID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	_, err := service.Pool.Exec(ctx, `UPDATE playbacks SET
			ended_because = CASE WHEN `+liveSQL(3)+` THEN 'ended' ELSE 'silent' END,
			ended_at = CASE WHEN `+liveSQL(3)+` THEN now() ELSE `+silentEndSQL(3)+` END
		WHERE id = $1::uuid AND device_id = $2::uuid AND ended_at IS NULL`,
		playbackID, deviceID, service.silenceMs())
	return err
}

// Link is the live playback a link opens, and what it may send.
type Link struct {
	PlaybackID string
	Plan       Plan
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
	var deviceID string
	var plan []byte
	var live bool
	err := service.Pool.QueryRow(ctx, `SELECT id::text, device_id::text, plan, `+liveSQL(2)+`
		FROM playbacks WHERE link_hash = $1`, hashOf(secret), service.silenceMs()).Scan(&link.PlaybackID, &deviceID, &plan, &live)
	if errors.Is(err, pgx.ErrNoRows) {
		return Link{}, Ended
	}
	if err != nil {
		return Link{}, err
	}
	if !live {
		return Link{}, Ended
	}
	signedIn, err := people.DeviceSignedIn(ctx, service.Pool, deviceID)
	if err != nil {
		return Link{}, err
	}
	if !signedIn {
		return Link{}, Ended
	}
	return link, json.Unmarshal(plan, &link.Plan)
}

// EndBecause ends a live playback for what its link found: FilmChanged or FilmGone.
func (service *Service) EndBecause(ctx context.Context, playbackID string, reason Refusal) error {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	_, err := service.Pool.Exec(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = $2
		WHERE id = $1::uuid AND `+liveSQL(3), playbackID, string(reason), service.silenceMs())
	return err
}

// endedBecause is the refusal a report gets for how its playback ended.
func endedBecause(because string) error {
	switch Refusal(because) {
	case FilmChanged, FilmGone:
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
