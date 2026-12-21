package library

import (
	"strconv"
	"strings"

	"jellyscale/internal/media"
)

// BesideReadError is a read of a file beside a film, asked for at one version,
// that failed. If the file changed it is that file which is checked again, and
// not the film.
type BesideReadError struct {
	Source, Path, Version string
	Err                   error
}

func (failed *BesideReadError) Error() string { return failed.Err.Error() }
func (failed *BesideReadError) Unwrap() error { return failed.Err }

// BesideColumn is a column, for a query that calls media_sources by the name
// copies, of the files beside each copy and whether each may be used now: it and
// its copy are checked, and it was read. It is a column so that a copy and its
// files can be asked about in one statement.
func BesideColumn(copies string) string {
	return `(SELECT jsonb_agg(jsonb_build_object(
			'usable', s.checked_token IS NOT NULL AND r.state IS NOT DISTINCT FROM 'read'
				AND EXISTS (SELECT 1 FROM checked_sources checked WHERE checked.id = s.media_source_id),
			'trackList', r.track_list_id, 'numbers', s.numbers, 'reading', r.tracks) ORDER BY s.key)
		FROM side_files s LEFT JOIN readings r ON r.id = s.reading_id WHERE s.media_source_id = ` + copies + `.id)`
}

// Besides are the files beside one copy, as BesideColumn gives them.
type Besides []struct {
	Usable    bool           `json:"usable"`
	TrackList string         `json:"trackList"`
	Numbers   []int          `json:"numbers"`
	Reading   *media.Reading `json:"reading"`
}

// TextTrack is the text subtitle beside the copy that a track identity names,
// under the number the engine knows it by. A track of another kind, one in a
// file that can't be used now, and one the identity doesn't name are none: they
// are listed, and never delivered. A text subtitle that can't be read is found,
// marked so.
func (files Besides) TextTrack(id string) (media.Track, bool) {
	list, at, found := strings.Cut(id, ".")
	position, err := strconv.Atoi(at)
	if !found || err != nil || position < 0 {
		return media.Track{}, false
	}
	for _, file := range files {
		if !file.Usable || file.Reading == nil || file.TrackList != list || position >= min(len(file.Reading.Tracks), len(file.Numbers)) {
			continue
		}
		track := file.Reading.Tracks[position]
		if track.Kind != "subtitle" || !track.Text {
			return media.Track{}, false
		}
		track.Index = file.Numbers[position]
		return track, true
	}
	return media.Track{}, false
}

// Streams are the tracks beside the copy that the engine is given, under the
// numbers it knows them by. Until it can deliver them it is given no sound file
// and no track of a pair after the first, so it never delivers another track in
// one's place. unknown says a file's tracks can't be used now.
func (files Besides) Streams() (streams []media.MediaStream, unknown bool) {
	for _, file := range files {
		if !file.Usable || file.Reading == nil {
			unknown = true
			continue
		}
		for position, track := range file.Reading.Tracks {
			if position >= len(file.Numbers) || track.Kind != "subtitle" || track.PairPosition != 0 {
				continue
			}
			stream := track.Stream()
			stream.Index = file.Numbers[position]
			streams = append(streams, stream)
		}
	}
	return streams, unknown
}
