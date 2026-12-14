package people

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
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

// LanguagePreferences reads only the signed-in device's profile.
func (service *Service) LanguagePreferences(ctx context.Context, viewer Viewer) (LanguagePreferences, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return readPreferences(ctx, service.pool,
		`SELECT audio_mode, preferred_audio_language, subtitle_mode, preferred_subtitle_language
		FROM profiles WHERE id = $1::uuid`, viewer.ProfileID)
}

// SetLanguagePreferences keeps the whole set for only that profile, and answers
// what was kept.
func (service *Service) SetLanguagePreferences(ctx context.Context, viewer Viewer, preferences LanguagePreferences) (LanguagePreferences, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return readPreferences(ctx, service.pool,
		`UPDATE profiles SET audio_mode = $2, preferred_audio_language = $3,
			subtitle_mode = $4, preferred_subtitle_language = $5
		WHERE id = $1::uuid
		RETURNING audio_mode, preferred_audio_language, subtitle_mode, preferred_subtitle_language`,
		viewer.ProfileID, preferences.AudioMode, preferences.PreferredAudioLanguage,
		preferences.SubtitleMode, preferences.PreferredSubtitleLanguage)
}

func readPreferences(ctx context.Context, pool *pgxpool.Pool, statement string, args ...any) (LanguagePreferences, error) {
	var preferences LanguagePreferences
	err := pool.QueryRow(ctx, statement, args...).Scan(
		&preferences.AudioMode, &preferences.PreferredAudioLanguage,
		&preferences.SubtitleMode, &preferences.PreferredSubtitleLanguage)
	return preferences, err
}
