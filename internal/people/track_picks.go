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
	// SubtitlesOff keeps no subtitle at all, which is not the same as no choice.
	SubtitlesOff bool
	// Audio and Subtitle describe the named tracks.
	Audio, Subtitle *KeptTrack
}

const pickColumns = `pick.audio_track_id, pick.subtitle_track_id, COALESCE(pick.subtitles_off, false), pick.audio_track, pick.subtitle_track`

func scanPicks(row pgx.Row, more ...any) (TrackPicks, error) {
	var picks TrackPicks
	err := row.Scan(append([]any{&picks.AudioTrackID, &picks.SubtitleTrackID, &picks.SubtitlesOff, &picks.Audio, &picks.Subtitle}, more...)...)
	picks.Audio = described(picks.AudioTrackID, picks.Audio)
	picks.Subtitle = described(picks.SubtitleTrackID, picks.Subtitle)
	picks.SubtitlesOff = picks.SubtitlesOff && picks.SubtitleTrackID == nil
	return picks, err
}

// described is what is known of the kept track id names. A replica of an
// earlier release writes an id and leaves the description of the one before.
func described(id *string, kept *KeptTrack) *KeptTrack {
	switch {
	case id == nil:
		return nil
	case kept == nil || kept.ID != *id:
		return &KeptTrack{ID: *id}
	}
	return kept
}

// KeptPicks are, for each title, the picks the profile kept last under any of
// its ids, in one statement; a title with none has no entry.
func KeptPicks(ctx context.Context, pool *pgxpool.Pool, profileID string, under map[string][]string) (map[string]TrackPicks, error) {
	titles := map[string][]string{} // by an id they keep under
	var ids []string
	for title, each := range under {
		for _, id := range each {
			titles[id] = append(titles[id], title)
			ids = append(ids, id)
		}
	}
	rows, err := pool.Query(ctx, `SELECT `+pickColumns+`, pick.title_id::text FROM profile_track_picks AS pick
		WHERE pick.profile_id = $1::uuid AND pick.title_id = ANY($2::uuid[])
		ORDER BY pick.kept_seq`, profileID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]TrackPicks{}
	for rows.Next() {
		var id string
		picks, err := scanPicks(rows, &id)
		if err != nil {
			return nil, err
		}
		for _, title := range titles[id] {
			found[title] = picks // a later one replaces it
		}
	}
	return found, rows.Err()
}

// KeptTrack is a kept track as it was described when it was picked, so another
// device, or a show's next episode, can be given its like. One stored before
// descriptions were kept has only its ID.
type KeptTrack struct {
	ID               string `json:"id"`
	Language         string `json:"language,omitempty"`
	Title            string `json:"title,omitempty"`
	Forced           bool   `json:"forced,omitempty"`
	HearingImpaired  bool   `json:"hearingImpaired,omitempty"`
	AudioDescription bool   `json:"audioDescription,omitempty"`
	Commentary       bool   `json:"commentary,omitempty"`
}

// TrackPicks reads the kept picks for titleID under only the profile the
// signed-in device acts as, found in the statement that reads them: the viewer's
// was read before this request ran, and a purge since can leave it none. A title
// with none answers empty picks.
func (service *Service) TrackPicks(ctx context.Context, viewer Viewer, titleID string) (TrackPicks, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	// The device's row stays when it has no picks, so no row at all is a device that signed out.
	picks, err := scanPicks(service.pool.QueryRow(ctx,
		`SELECT `+pickColumns+`
		FROM devices JOIN accounts ON `+signedInPredicate+`
		LEFT JOIN profile_track_picks AS pick ON pick.profile_id = (`+actingProfileSQL+`) AND pick.title_id = $2::uuid
		WHERE devices.id = $1::uuid`, viewer.DeviceID, titleID))
	if errors.Is(err, pgx.ErrNoRows) {
		return TrackPicks{}, NotSignedIn
	}
	return picks, err
}

// SetTrackPicks keeps the whole choice for titleID under only the profile the
// device acts as, found under the account's lock, and answers what was kept. A
// film keeps no commentary: that side keeps what it held. Keeping nothing
// removes the row instead of keeping a tombstone. A new pair past
// the profile's bound evicts the least recently kept row; locking the profile
// serializes its writes so the bound always holds.
func (service *Service) SetTrackPicks(ctx context.Context, viewer Viewer, titleID string, picks TrackPicks, film bool) (TrackPicks, error) {
	var kept TrackPicks
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := lockedProfile(ctx, tx, viewer)
		if err != nil {
			return err
		}
		// FOR NO KEY UPDATE serializes this profile's writes without conflicting
		// with the FOR KEY SHARE checks foreign keys take on the profile row.
		if _, err := tx.Exec(ctx, `SELECT id FROM profiles WHERE id = $1::uuid FOR NO KEY UPDATE`, profileID); err != nil {
			return err
		}
		keeping := picks
		if film {
			before, err := scanPicks(tx.QueryRow(ctx, `SELECT `+pickColumns+` FROM profile_track_picks AS pick
				WHERE pick.profile_id = $1::uuid AND pick.title_id = $2::uuid`, profileID, titleID))
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if picks.Audio != nil && picks.Audio.Commentary {
				keeping.AudioTrackID, keeping.Audio = before.AudioTrackID, before.Audio
			}
			if picks.Subtitle != nil && picks.Subtitle.Commentary {
				keeping.SubtitleTrackID, keeping.Subtitle, keeping.SubtitlesOff = before.SubtitleTrackID, before.Subtitle, before.SubtitlesOff
			}
		}
		if keeping.AudioTrackID == nil && keeping.SubtitleTrackID == nil && !keeping.SubtitlesOff {
			_, err := tx.Exec(ctx, `DELETE FROM profile_track_picks
				WHERE profile_id = $1::uuid AND title_id = $2::uuid`, profileID, titleID)
			return err
		}
		kept, err = scanPicks(tx.QueryRow(ctx,
			`INSERT INTO profile_track_picks AS pick (profile_id, title_id, audio_track_id, subtitle_track_id, subtitles_off, audio_track, subtitle_track)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7)
			ON CONFLICT (profile_id, title_id) DO UPDATE SET
				audio_track_id = EXCLUDED.audio_track_id,
				subtitle_track_id = EXCLUDED.subtitle_track_id,
				subtitles_off = EXCLUDED.subtitles_off,
				audio_track = EXCLUDED.audio_track,
				subtitle_track = EXCLUDED.subtitle_track,
				kept_seq = EXCLUDED.kept_seq
			RETURNING `+pickColumns,
			profileID, titleID, keeping.AudioTrackID, keeping.SubtitleTrackID, keeping.SubtitlesOff, keeping.Audio, keeping.Subtitle))
		if err != nil {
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
