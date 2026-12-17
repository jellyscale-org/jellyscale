package people

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const trackPicksPerProfile = 1000

// TrackPicks are the audio and subtitle track choices a profile kept for one
// title. A nil field names no kept track.
type TrackPicks struct {
	AudioTrackID    *string
	SubtitleTrackID *string
}

// TrackPicks reads the kept picks for titleID under only the signed-in
// device's profile. A title with none answers empty picks.
func (service *Service) TrackPicks(ctx context.Context, viewer Viewer, titleID string) (TrackPicks, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return readTrackPicks(ctx, service.pool,
		`SELECT audio_track_id, subtitle_track_id FROM profile_track_picks
		WHERE profile_id = $1::uuid AND title_id = $2::uuid`, viewer.ProfileID, titleID)
}

// SetTrackPicks keeps the whole pair for titleID under only that profile, and
// answers what was kept. Clearing both removes the row instead of keeping a
// tombstone. A new pair past the profile's bound evicts the least recently kept
// row; locking the profile serializes its writes so the bound always holds.
func (service *Service) SetTrackPicks(ctx context.Context, viewer Viewer, titleID string, picks TrackPicks) (TrackPicks, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	if picks.AudioTrackID == nil && picks.SubtitleTrackID == nil {
		_, err := service.pool.Exec(ctx, `DELETE FROM profile_track_picks
			WHERE profile_id = $1::uuid AND title_id = $2::uuid`, viewer.ProfileID, titleID)
		return TrackPicks{}, err
	}
	var kept TrackPicks
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		// FOR NO KEY UPDATE serializes this profile's writes without conflicting
		// with the FOR KEY SHARE checks foreign keys take on the profile row.
		if _, err := tx.Exec(ctx, `SELECT id FROM profiles WHERE id = $1::uuid FOR NO KEY UPDATE`, viewer.ProfileID); err != nil {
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
			viewer.ProfileID, titleID, picks.AudioTrackID, picks.SubtitleTrackID).Scan(&kept.AudioTrackID, &kept.SubtitleTrackID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`DELETE FROM profile_track_picks
			WHERE profile_id = $1::uuid AND title_id NOT IN (
				SELECT title_id FROM profile_track_picks
				WHERE profile_id = $1::uuid
				ORDER BY kept_seq DESC, title_id
				LIMIT $2
			)`, viewer.ProfileID, trackPicksPerProfile)
		return err
	})
	if err != nil {
		return TrackPicks{}, err
	}
	return kept, nil
}

func readTrackPicks(ctx context.Context, pool *pgxpool.Pool, statement string, args ...any) (TrackPicks, error) {
	var picks TrackPicks
	err := pool.QueryRow(ctx, statement, args...).Scan(&picks.AudioTrackID, &picks.SubtitleTrackID)
	if errors.Is(err, pgx.ErrNoRows) {
		return TrackPicks{}, nil
	}
	return picks, err
}
