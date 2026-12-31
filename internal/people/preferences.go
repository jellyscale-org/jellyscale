package people

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// LanguagePreferences are the language facts a profile keeps. Modes say what a
// client asks for; the server never resolves them into a track pick.
type LanguagePreferences struct {
	AudioMode                 string
	PreferredAudioLanguage    *string
	SubtitleMode              string
	PreferredSubtitleLanguage *string
}

const (
	AudioOriginal   = "original"
	AudioPreferred  = "preferred"
	SubtitlesOff    = "off"
	SubtitlesNeeded = "when-needed"
	SubtitlesAlways = "always"
)

// LanguagePreferences reads only the profile the signed-in device acts as. The
// viewer's was read before this request ran, and a purge since can leave it
// nothing to read, so the device's profile is found in the statement that reads it.
func (service *Service) LanguagePreferences(ctx context.Context, viewer Viewer) (LanguagePreferences, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	preferences, err := readPreferences(ctx, service.pool,
		`SELECT profiles.audio_mode, profiles.preferred_audio_language, profiles.subtitle_mode, profiles.preferred_subtitle_language
		FROM devices JOIN accounts ON `+signedInPredicate+`
		JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
		WHERE devices.id = $1::uuid`, viewer.DeviceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return LanguagePreferences{}, NotSignedIn
	}
	return preferences, err
}

// ProfileLanguagePreferences reads the stored language preferences for an
// active account's non-removed profileID.
func ProfileLanguagePreferences(ctx context.Context, q rowQuerier, profileID string) (LanguagePreferences, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	preferences, err := readPreferences(ctx, q,
		`SELECT profiles.audio_mode, profiles.preferred_audio_language, profiles.subtitle_mode, profiles.preferred_subtitle_language
		FROM profiles
		JOIN accounts ON accounts.id = profiles.account_id
		WHERE profiles.id = $1::uuid AND profiles.hidden_at IS NULL AND accounts.state = 'active'`, profileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return LanguagePreferences{}, NotSignedIn
	}
	return preferences, err
}

// SetLanguagePreferences keeps the whole set for only the profile the device
// acts as, found under the account's lock, and answers what was kept.
func (service *Service) SetLanguagePreferences(ctx context.Context, viewer Viewer, preferences LanguagePreferences) (LanguagePreferences, error) {
	var kept LanguagePreferences
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := lockedProfile(ctx, tx, viewer)
		if err != nil {
			return err
		}
		kept, err = readPreferences(ctx, tx,
			`UPDATE profiles SET audio_mode = $2, preferred_audio_language = $3,
				subtitle_mode = $4, preferred_subtitle_language = $5
			WHERE id = $1::uuid
			RETURNING audio_mode, preferred_audio_language, subtitle_mode, preferred_subtitle_language`,
			profileID, preferences.AudioMode, preferences.PreferredAudioLanguage,
			preferences.SubtitleMode, preferences.PreferredSubtitleLanguage)
		return err
	})
	return kept, err
}

func readPreferences(ctx context.Context, from rowQuerier, statement string, args ...any) (LanguagePreferences, error) {
	var preferences LanguagePreferences
	err := from.QueryRow(ctx, statement, args...).Scan(
		&preferences.AudioMode, &preferences.PreferredAudioLanguage,
		&preferences.SubtitleMode, &preferences.PreferredSubtitleLanguage)
	return preferences, err
}
