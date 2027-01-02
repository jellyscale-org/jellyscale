package playback

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/people"
)

// An operator follows one TV or browser through the log: every line about a
// playback names the device it runs on and that device's kind of app. They are
// log fields only, never metric labels, whose series would grow with every
// sign-in.

// playbackLog is the log of one playback's lines.
func playbackLog(log *slog.Logger, playbackID, deviceID, app string) *slog.Logger {
	return log.With("playback", playbackID, "device", deviceID, "app", people.AppKind(app))
}

func (service *Service) linkLog(link Link) *slog.Logger {
	return playbackLog(service.log(), link.PlaybackID, link.DeviceID, link.App)
}

// endedColumns is what a statement that ends playbacks returns, in the order of
// endedPlayback's fields, so each can write the ends it made.
const endedColumns = `id::text, profile_id::text, device_id::text, title_id::text, version_id::text,
	COALESCE(reported_position_ms, position_ms, file_start_ms), ended_because`

type endedPlayback struct {
	ID, ProfileID, DeviceID, TitleID, VersionID string
	PositionMs                                  int64
	Reason                                      string
}

// logEnd writes the one line of a playback that no failure ended; logEnded
// writes a failure's.
func logEnd(log *slog.Logger, ended endedPlayback, app string) {
	titleID, versionID := resolvedIDs(ended.TitleID, ended.VersionID)
	playbackLog(log, ended.ID, ended.DeviceID, app).Info("a playback ended",
		"title", titleID, "version", versionID, "reason", ended.Reason, "position_ms", ended.PositionMs)
}

// logEnds writes the end lines of playbacks ended by other than their own
// device's request, which did not name the app, so it is read once for all.
func logEnds(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, ended []endedPlayback) {
	if len(ended) == 0 {
		return
	}
	devices := make([]string, len(ended))
	for i, each := range ended {
		devices[i] = each.DeviceID
	}
	apps, err := people.DeviceApps(ctx, pool, devices)
	if err != nil {
		log.Warn("the apps of ended playbacks' devices could not be read; their lines say other", "error", err)
	}
	for _, each := range ended {
		logEnd(log, each, apps[each.DeviceID])
	}
}

// EndSilent ends every playback that fell silent with no request left to end it,
// and writes their end lines. One statement takes and ends each, so however many
// replicas run it, each line is written once.
func (service *Service) EndSilent(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := service.Pool.Query(ctx, `UPDATE playbacks SET ended_at = `+silentEndSQL(1)+`, ended_because = 'silent'
		WHERE ended_at IS NULL AND NOT `+liveSQL(1)+`
		RETURNING `+endedColumns, service.silenceMs())
	if err != nil {
		return err
	}
	ended, err := pgx.CollectRows(rows, pgx.RowToStructByPos[endedPlayback])
	if err != nil {
		return err
	}
	logEnds(ctx, service.Pool, service.log(), ended)
	return nil
}
