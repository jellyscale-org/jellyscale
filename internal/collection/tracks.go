package collection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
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
	Reason string
	// ReadAgain says a failed one is read again without its file changing.
	ReadAgain bool
	LengthMs  *int64
	Picture   Picture
	Tracks    []Track
	// Chapters are nil for a version not read, and empty for one without any.
	Chapters []Chapter
	// ChapterPictures are the pictures made of Chapters, in the same order: one
	// not made is zero. It may be shorter than Chapters.
	ChapterPictures []PictureFile
	// ChapterPicturesToCome says which copies may still make pictures: by films
	// location, the first of Chapters that a copy there has not handled.
	ChapterPicturesToCome map[string]int
	// OverServerLimit says the picture is larger than the server's largest.
	OverServerLimit bool
}

// Picture is a version's picture.
type Picture struct {
	Codec         string
	Width, Height int
	HDR           string // sdr, hdr10, hdr10-plus, hlg or dolby-vision.
}

// Track is an audio or subtitle track of one version.
type Track struct {
	ID               string
	Kind             string // audio or subtitle.
	Codec            string
	Profile          string // ffprobe's profile; empty when the file gives none.
	Channels         int
	Text             bool // A subtitle track of text.
	Image            bool // A subtitle track of pictures.
	Beside           bool
	Language, Title  string
	Default, Forced  bool
	HearingImpaired  bool
	AudioDescription bool
	Commentary       bool
	// Original says whether the sound is in the film's original language, nil when
	// nothing says; OriginalSource is who says so, empty when nothing does.
	Original       *bool
	OriginalSource string // file or provider.
	// Derived marks the text track read from a picture subtitle (see DerivedTrack),
	// and DerivedFrom is that picture subtitle's identity.
	Derived     bool
	DerivedFrom string
}

// Chapter is a chapter's start on the file's own clock, and its name as the
// file gives it, nil for none.
type Chapter = media.Chapter

// listedSQL narrows a title's copies to those a viewer can be given.
const listedSQL = `item_id = $1::uuid AND state IN ('present', 'held')`

// listedInSQL is listedSQL for many titles.
const listedInSQL = `item_id = ANY($1::uuid[]) AND state IN ('present', 'held')`

// Versions are the versions of a title's checked copies, the earliest added
// first.
func Versions(ctx context.Context, pool *pgxpool.Pool, titleID string) ([]Version, error) {
	all, err := VersionsOf(ctx, pool, []string{titleID})
	for _, only := range all { // Keyed as the database writes the id, not as asked.
		return only, err
	}
	return nil, err
}

// VersionsOf is Versions for many titles in the same three statements, by title
// id; a title with none has no entry.
func VersionsOf(ctx context.Context, pool *pgxpool.Pool, titleIDs []string) (map[string][]Version, error) {
	enrichments, err := EnrichmentsOf(ctx, pool, titleIDs)
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, `SELECT item_id::text, reading_id::text, reading_state, COALESCE(reading_reason, ''),
			COALESCE(track_list_id::text, ''), length_ms, tracks, chapters,
			reading_state = 'failed' AND EXISTS (SELECT 1 FROM readings WHERE id = versions.reading_id AND retry_at IS NOT NULL)
		FROM (SELECT DISTINCT ON (item_id, reading_id) * FROM checked_sources WHERE `+listedInSQL+`
			ORDER BY item_id, reading_id, added_at, id) AS versions
		ORDER BY added_at, id`, titleIDs)
	if err != nil {
		return nil, err
	}
	versions := map[string][]Version{}
	var titleID string
	var found Version
	var trackList string
	var length *int64
	var tracks, chapters []byte
	_, err = pgx.ForEachRow(rows, []any{&titleID, &found.ID, &found.State, &found.Reason, &trackList, &length, &tracks, &chapters, &found.ReadAgain}, func() error {
		version := Version{ID: found.ID, State: found.State, Reason: found.Reason, ReadAgain: found.ReadAgain}
		if version.State == "read" {
			providerLanguage := media.Val(enrichments[titleID].Facts.OriginalLanguage)
			version = readVersionWithOriginal(found.ID, trackList, length, tracks, chapters, providerLanguage)
		}
		versions[titleID] = append(versions[titleID], version)
		length = nil
		return nil
	})
	if err != nil {
		return nil, err
	}
	return versions, addBesideTracks(ctx, pool, titleIDs, versions)
}

// readVersion is a version that was read. Each is decoded on its own, so that
// one whose stored facts do not decode is a failed one and hides no other.
func readVersion(id, trackList string, length *int64, tracks, chapters []byte) Version {
	return readVersionWithOriginal(id, trackList, length, tracks, chapters, "")
}

// VersionFromReading builds a Version from an already-decoded media.Reading,
// matching Versions without re-decoding tracks JSON.
func VersionFromReading(id, trackList string, length *int64, reading media.Reading, providerLanguage string) Version {
	version := Version{ID: id, State: "read", LengthMs: length}
	if reading.Picture != nil {
		version.Picture = pictureOf(*reading.Picture)
	}
	version.Tracks = tracksOf(trackList, reading.Tracks, providerLanguage)
	return version
}

func readVersionWithOriginal(id, trackList string, length *int64, tracks, chapters []byte, providerLanguage string) Version {
	reading, found, err := decodeFacts(tracks, chapters)
	if err != nil {
		slog.Warn("a film's stored facts do not decode", "reading", id, "error", err)
		return Version{ID: id, State: "failed", Reason: "read-failed"}
	}
	version := Version{ID: id, State: "read", LengthMs: length, Chapters: found}
	if reading.Picture != nil {
		version.Picture = pictureOf(*reading.Picture)
	}
	version.Tracks = tracksOf(trackList, reading.Tracks, providerLanguage)
	return version
}

// decodeFacts reads a video's stored tracks and chapters.
func decodeFacts(tracks, chapters []byte) (media.Reading, []Chapter, error) {
	var reading media.Reading
	if err := json.Unmarshal(tracks, &reading); err != nil {
		return media.Reading{}, nil, fmt.Errorf("tracks: %w", err)
	}
	found := []Chapter{}
	if chapters == nil {
		return reading, found, nil
	}
	if err := json.Unmarshal(chapters, &found); err != nil {
		return media.Reading{}, nil, fmt.Errorf("chapters: %w", err)
	}
	return reading, found, nil
}

// ReadyTitles are those of the titles with a version that was read, asked for
// all of them at once. It does not decode what was read.
func ReadyTitles(ctx context.Context, pool *pgxpool.Pool, titleIDs []string) (map[string]bool, error) {
	rows, err := pool.Query(ctx, `SELECT DISTINCT item_id::text FROM checked_sources
		WHERE item_id = ANY($1::uuid[]) AND state IN ('present', 'held') AND reading_state = 'read'`, titleIDs)
	if err != nil {
		return nil, err
	}
	ready := map[string]bool{}
	var id string
	_, err = pgx.ForEachRow(rows, []any{&id}, func() error {
		ready[id] = true
		return nil
	})
	return ready, err
}

// usedBesideTracksSQL joins a title's checked copies to the files beside them
// that may be used: those checked, and read.
const usedBesideTracksSQL = besideTracksSQL + ` AND c.item_id = $1::uuid`

const besideTracksSQL = ` FROM checked_sources c JOIN side_files s ON s.media_source_id = c.id
	JOIN readings r ON r.id = s.reading_id
	WHERE c.state IN ('present', 'held') AND c.reading_state = 'read'
		AND s.checked_token IS NOT NULL AND r.state = 'read'`

// addBesideTracks lists, after the tracks inside each read version, those
// beside each of its copies, every one.
func addBesideTracks(ctx context.Context, pool *pgxpool.Pool, titleIDs []string, all map[string][]Version) error {
	rows, err := pool.Query(ctx, "SELECT c.item_id::text, c.reading_id::text, r.track_list_id::text, r.tracks"+besideTracksSQL+
		" AND c.item_id = ANY($1::uuid[]) ORDER BY c.added_at, c.id, lower(s.key), s.key", titleIDs)
	if err != nil {
		return err
	}
	var titleID, versionID, trackList string
	var tracks []byte
	_, err = pgx.ForEachRow(rows, []any{&titleID, &versionID, &trackList, &tracks}, func() error {
		versions := all[titleID]
		at := slices.IndexFunc(versions, func(version Version) bool { return version.ID == versionID })
		if at < 0 || versions[at].State != "read" {
			return nil
		}
		var reading media.Reading
		if err := json.Unmarshal(tracks, &reading); err != nil {
			slog.Warn("the stored tracks of a file beside a film do not decode", "reading", versionID, "error", err)
			return nil
		}
		versions[at].Tracks = append(versions[at].Tracks, tracksOf(trackList, reading.Tracks, "")...)
		return nil
	})
	return err
}

// LookUpTrack is the track an identity names among the title's checked copies.
// It never answers with another track.
func LookUpTrack(ctx context.Context, pool *pgxpool.Pool, titleID, trackID string) (Track, error) {
	trackList, position, derived, ok := ParseTrackID(trackID)
	if !ok {
		return Track{}, ErrTrackGone
	}
	var reading *media.Reading
	err := pool.QueryRow(ctx, `SELECT tracks FROM checked_sources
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
	providerLanguage := ""
	target := reading.Tracks[position]
	if !derived && target.Kind == "audio" && !target.Beside && target.Original == nil {
		enrichment, err := EnrichmentOf(ctx, pool, titleID)
		if err != nil {
			return Track{}, err
		}
		providerLanguage = media.Val(enrichment.Facts.OriginalLanguage)
	}
	track := tracksOf(trackList, reading.Tracks, providerLanguage)[position]
	if !derived {
		return track, nil
	}
	if track, ok = DerivedTrack(track); !ok {
		return Track{}, ErrTrackGone // Nothing was ever read from this track.
	}
	return track, nil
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

func pictureOf(picture media.Picture) Picture {
	return Picture{
		Codec:  picture.Codec,
		Width:  picture.Width,
		Height: picture.Height,
		HDR:    picture.HDR(),
	}
}

func isAmbiguousOriginalLanguage(code string) bool {
	switch code {
	case "", "xx", "cn", "sh", "hbs", "und", "mul", "mis", "zxx":
		return true
	}
	return false
}

// normalizedOriginalLanguage reduces a provider or track language value to a
// lower-case ISO 639-3 base code, or "" when absent, undetermined, invalid, or
// ambiguous (TMDB's "xx" and "cn", Serbo-Croatian "sh"/"hbs" which x/text
// otherwise folds to Serbian, and non-single-language codes "mul", "mis" and
// "zxx").
func normalizedOriginalLanguage(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	rawBase, _, _ := strings.Cut(lower, "-")
	if isAmbiguousOriginalLanguage(rawBase) {
		return ""
	}
	base, _, _ := strings.Cut(library.NormalizeLanguage(lower), "-")
	if isAmbiguousOriginalLanguage(base) {
		return ""
	}
	return base
}

// originalLanguageBase normalizes a track or provider language to the base
// ISO 639-3 code used to match original audio tracks. Subtags are stripped,
// nob/nno fold to nor, and cmn folds to zho so equivalent codes match without
// crossing distinct languages such as Cantonese (yue). Ambiguous, undetermined,
// and non-single-language codes return "".
func originalLanguageBase(raw string) string {
	base := normalizedOriginalLanguage(raw)
	switch base {
	case "nob", "nno":
		return "nor"
	case "cmn":
		return "zho"
	}
	return base
}

// tracksOf are the tracks one reading lists, each named by the list and its
// place in it. The film's own marks say which sound is original: a track it
// marks original is, one it marks a dub is not, and once it marks one track
// original, the sound tracks it leaves unmarked are not. When the film marks
// no audio track original, a valid provider original language answers for
// unmarked single-language audio tracks inside the film, excluding commentary
// and audio-description tracks.
func tracksOf(trackList string, stored []media.Track, providerLanguage string) []Track {
	marked := slices.ContainsFunc(stored, func(track media.Track) bool {
		return track.Kind == "audio" && track.Original != nil && *track.Original
	})
	providerBase := ""
	if !marked {
		providerBase = originalLanguageBase(providerLanguage)
	}
	var tracks []Track
	for position, track := range stored {
		listed := trackOf(trackList, position, track)
		if track.Original != nil {
			listed.Original, listed.OriginalSource = track.Original, "file"
		} else if marked && track.Kind == "audio" {
			listed.Original, listed.OriginalSource = media.Ptr(false), "file"
		} else if providerBase != "" && track.Kind == "audio" && !track.Beside && !track.Commentary && !track.AudioDescription {
			if trackBase := originalLanguageBase(track.Language); trackBase != "" {
				listed.Original, listed.OriginalSource = media.Ptr(trackBase == providerBase), "provider"
			}
		}
		tracks = append(tracks, listed)
	}
	return tracks
}

func trackOf(trackList string, position int, track media.Track) Track {
	// Combine the container flag, any name-derived SDH bit recorded by the
	// probe (including MP4/MOV tags.name), and title-based derivation for rows
	// read before that bit was stored, without altering stored track identities.
	hearingImpaired := track.HearingImpaired || track.HearingImpairedFromTitle ||
		(track.Kind == "subtitle" && media.IsSDHTitle(track.Title))
	return Track{
		ID: trackList + "." + strconv.Itoa(position), Kind: track.Kind, Codec: track.Codec, Profile: track.Profile, Channels: track.Channels,
		Text: track.Text, Image: track.Image, Beside: track.Beside, Language: track.Language, Title: track.Title,
		Default: track.Default, Forced: track.Forced, HearingImpaired: hearingImpaired,
		AudioDescription: track.AudioDescription, Commentary: track.Commentary,
	}
}
