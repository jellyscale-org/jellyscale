package people

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

const trackPicksPerProfile = 1000

// TrackPicks are the audio and subtitle track choices a profile kept for one
// title. A nil field names no kept track.
type TrackPicks struct {
	AudioTrackID    *string
	SubtitleTrackID *string
}

// TrackPicks reads the kept picks for titleID under only the profile the
// signed-in device acts as, found in the statement that reads them: the viewer's
// was read before this request ran, and a purge since can leave it none. A title
// with none answers empty picks.
func (service *Service) TrackPicks(ctx context.Context, viewer Viewer, titleID string) (TrackPicks, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var picks TrackPicks
	// The device's row stays when it has no picks, so no row at all is a device that signed out.
	err := service.pool.QueryRow(ctx,
		`SELECT pick.audio_track_id, pick.subtitle_track_id
		FROM devices JOIN accounts ON `+signedInPredicate+`
		LEFT JOIN profile_track_picks AS pick ON pick.profile_id = (`+actingProfileSQL+`) AND pick.title_id = $2::uuid
		WHERE devices.id = $1::uuid`, viewer.DeviceID, titleID).Scan(&picks.AudioTrackID, &picks.SubtitleTrackID)
	if errors.Is(err, pgx.ErrNoRows) {
		return TrackPicks{}, NotSignedIn
	}
	return picks, err
}

// SetTrackPicks keeps the whole pair for titleID under only the profile the
// device acts as, found under the account's lock, and answers what was kept.
// Clearing both removes the row instead of keeping a tombstone. A new pair past
// the profile's bound evicts the least recently kept row; locking the profile
// serializes its writes so the bound always holds.
func (service *Service) SetTrackPicks(ctx context.Context, viewer Viewer, titleID string, picks TrackPicks) (TrackPicks, error) {
	var kept TrackPicks
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := lockedProfile(ctx, tx, viewer)
		if err != nil {
			return err
		}
		if picks.AudioTrackID == nil && picks.SubtitleTrackID == nil {
			_, err := tx.Exec(ctx, `DELETE FROM profile_track_picks
				WHERE profile_id = $1::uuid AND title_id = $2::uuid`, profileID, titleID)
			return err
		}
		// FOR NO KEY UPDATE serializes this profile's writes without conflicting
		// with the FOR KEY SHARE checks foreign keys take on the profile row.
		if _, err := tx.Exec(ctx, `SELECT id FROM profiles WHERE id = $1::uuid FOR NO KEY UPDATE`, profileID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			`INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id)
			VALUES ($1::uuid, $2::uuid, $3, $4)
			ON CONFLICT (profile_id, title_id) DO UPDATE SET
				audio_track_id = EXCLUDED.audio_track_id,
				subtitle_track_id = EXCLUDED.subtitle_track_id,
				kept_seq = EXCLUDED.kept_seq
			RETURNING audio_track_id, subtitle_track_id`,
			profileID, titleID, picks.AudioTrackID, picks.SubtitleTrackID).Scan(&kept.AudioTrackID, &kept.SubtitleTrackID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`DELETE FROM profile_track_picks
			WHERE profile_id = $1::uuid AND title_id NOT IN (
				SELECT title_id FROM profile_track_picks
				WHERE profile_id = $1::uuid
				ORDER BY kept_seq DESC, title_id
				LIMIT $2
			)`, profileID, trackPicksPerProfile)
		return err
	})
	if err != nil {
		return TrackPicks{}, err
	}
	return kept, nil
}
