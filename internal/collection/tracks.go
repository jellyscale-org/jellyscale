package collection

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/media"
)

var (
	// ErrTrackGone is a track identity that none of the title's files holds any
	// more. Its list is loaded again.
	ErrTrackGone = errors.New("track-gone: the title has no such track any more")
	// ErrBeingChecked is a track identity of a file that is being checked. It is
	// asked for again.
	ErrBeingChecked = errors.New("being-checked: the file that held the track is being checked")
)

// Version is one of a title's versions: what was read of the files that agree on
// content and description.
type Version struct {
	ID    string
	State string // waiting, read, failed or unsupported.
	// Reason is why a failed one could not be read. What follows is set for a
	// version that was read.
	Reason   string
	LengthMs *int64
	Picture  Picture
	Tracks   []Track
	// Chapters are nil for a version not read, and empty for one without any.
	Chapters []Chapter
}

// Picture is a version's picture.
type Picture struct {
	Codec, Profile                 string
	Level, Width, Height, BitDepth int
	FrameRate                      float64
	Interlaced                     bool
	HDR                            string // SDR, HDR10, HDR10Plus, HLG or a kind of DOVI.
	DolbyVisionProfile             *int
	DolbyVisionBaseLayer           *int
}

// Track is an audio or subtitle track of one version.
type Track struct {
	ID               string
	Kind             string // Audio or Subtitle.
	Codec            string
	Channels         int
	Image            bool // A subtitle track of pictures, not of text.
	Beside           bool
	Language, Title  string
	Default, Forced  bool
	HearingImpaired  bool
	AudioDescription bool
	Commentary       bool
}

// Chapter is a chapter's start on the file's own clock, and its name as the
// file gives it, nil for none.
type Chapter struct {
	StartMs int64
	Name    *string
}

// listedSQL narrows a title's copies to those a viewer can be given.
const listedSQL = `item_id = $1::uuid AND state IN ('present', 'held')`

// Versions are the versions of a title's checked copies, the earliest added
// first.
func Versions(ctx context.Context, pool *pgxpool.Pool, titleID string) ([]Version, error) {
	rows, err := pool.Query(ctx, `SELECT reading_id::text, reading_state, COALESCE(reading_reason, ''),
			COALESCE(track_list_id::text, ''), length_ms, tracks, chapters
		FROM (SELECT DISTINCT ON (reading_id) * FROM checked_sources WHERE `+listedSQL+`
			ORDER BY reading_id, added_at, id) AS versions
		ORDER BY added_at, id`, titleID)
	if err != nil {
		return nil, err
	}
	var versions []Version
	var found Version
	var trackList string
	var length *int64
	var reading *media.Reading
	var chapters []Chapter
	_, err = pgx.ForEachRow(rows, []any{&found.ID, &found.State, &found.Reason, &trackList, &length, &reading, &chapters}, func() error {
		version := Version{ID: found.ID, State: found.State, Reason: found.Reason}
		if version.State == "read" && reading != nil {
			version.Reason, version.LengthMs, version.Chapters = "", length, chapters
			version.Picture = pictureOf(reading.Picture)
			for position, stream := range reading.Tracks {
				version.Tracks = append(version.Tracks, trackOf(trackList, position, stream))
			}
		}
		versions = append(versions, version)
		length, reading, chapters = nil, nil, nil
		return nil
	})
	if err != nil {
		return nil, err
	}
	return versions, addBesideTracks(ctx, pool, titleID, versions)
}

// usedBesideTracksSQL joins a title's checked copies to the files beside them
// that may be used: those checked, and read.
const usedBesideTracksSQL = ` FROM checked_sources c JOIN side_files s ON s.media_source_id = c.id
	JOIN readings r ON r.id = s.reading_id
	WHERE c.item_id = $1::uuid AND c.state IN ('present', 'held') AND c.reading_state = 'read'
		AND s.checked_token IS NOT NULL AND r.state = 'read'`

// addBesideTracks lists, after the tracks inside each read version, those
// beside each of its copies, every one.
func addBesideTracks(ctx context.Context, pool *pgxpool.Pool, titleID string, versions []Version) error {
	rows, err := pool.Query(ctx, "SELECT c.reading_id::text, r.track_list_id::text, r.tracks"+usedBesideTracksSQL+
		" ORDER BY c.added_at, c.id, lower(s.key), s.key", titleID)
	if err != nil {
		return err
	}
	var versionID, trackList string
	var reading media.Reading
	_, err = pgx.ForEachRow(rows, []any{&versionID, &trackList, &reading}, func() error {
		at := slices.IndexFunc(versions, func(version Version) bool { return version.ID == versionID })
		if at >= 0 && versions[at].State == "read" {
			for position, stream := range reading.Tracks {
				versions[at].Tracks = append(versions[at].Tracks, trackOf(trackList, position, stream))
			}
		}
		reading = media.Reading{}
		return nil
	})
	return err
}

// LookUpTrack is the track an identity names among the title's checked copies.
// It never answers with another track.
func LookUpTrack(ctx context.Context, pool *pgxpool.Pool, titleID, trackID string) (Track, error) {
	trackList, at, found := strings.Cut(trackID, ".")
	position, err := strconv.Atoi(at)
	if !found || err != nil || position < 0 || strconv.Itoa(position) != at {
		return Track{}, ErrTrackGone
	}
	var reading *media.Reading
	err = pool.QueryRow(ctx, `SELECT tracks FROM checked_sources
		WHERE `+listedSQL+` AND track_list_id::text = $2 AND reading_state = 'read' LIMIT 1`, titleID, trackList).Scan(&reading)
	if errors.Is(err, pgx.ErrNoRows) {
		err = pool.QueryRow(ctx, "SELECT r.tracks"+usedBesideTracksSQL+" AND r.track_list_id::text = $2 LIMIT 1",
			titleID, trackList).Scan(&reading)
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Track{}, absentTrack(ctx, pool, titleID, trackList)
	case err != nil:
		return Track{}, err
	case reading == nil || position >= len(reading.Tracks):
		return Track{}, ErrTrackGone
	}
	return trackOf(trackList, position, reading.Tracks[position]), nil
}

// absentTrack says why no checked copy holds a track list: a copy that last
// used it is being checked, or it is gone.
func absentTrack(ctx context.Context, pool *pgxpool.Pool, titleID, trackList string) error {
	var checking bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_sources m JOIN readings r ON r.id = m.reading_id
		WHERE m.item_id = $1::uuid AND m.state IN ('present', 'held') AND r.track_list_id::text = $2
			AND NOT EXISTS (SELECT 1 FROM checked_sources c WHERE c.id = m.id))
		OR EXISTS (SELECT 1 FROM media_sources m JOIN side_files s ON s.media_source_id = m.id
			JOIN readings r ON r.id = s.reading_id
			WHERE m.item_id = $1::uuid AND m.state IN ('present', 'held') AND r.track_list_id::text = $2
				AND (s.checked_token IS NULL OR NOT EXISTS (SELECT 1 FROM checked_sources c WHERE c.id = m.id)))`,
		titleID, trackList).Scan(&checking)
	switch {
	case err != nil:
		return err
	case checking:
		return ErrBeingChecked
	}
	return ErrTrackGone
}

func pictureOf(stream media.MediaStream) Picture {
	return Picture{
		Codec: stream.Codec, Profile: stream.Profile, Level: stream.Level, Width: stream.Width, Height: stream.Height,
		BitDepth: stream.BitDepth, FrameRate: stream.AverageFrameRate, Interlaced: stream.IsInterlaced,
		HDR: stream.VideoRangeType, DolbyVisionProfile: stream.DvProfile, DolbyVisionBaseLayer: stream.DvBlSignalCompatibilityID,
	}
}

func trackOf(trackList string, position int, stream media.MediaStream) Track {
	return Track{
		ID: trackList + "." + strconv.Itoa(position), Kind: stream.Type, Codec: stream.Codec, Channels: stream.Channels,
		Image: stream.IsImage(), Beside: stream.IsBeside, Language: stream.Language, Title: stream.Title,
		Default: stream.IsDefault, Forced: stream.IsForced, HearingImpaired: stream.IsHearingImpaired,
		AudioDescription: stream.IsAudioDescription, Commentary: stream.IsCommentary,
	}
}
