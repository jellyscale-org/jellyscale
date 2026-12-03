package library

import "jellyscale/internal/media"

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
			'numbers', s.numbers, 'reading', r.tracks) ORDER BY s.key)
		FROM side_files s LEFT JOIN readings r ON r.id = s.reading_id WHERE s.media_source_id = ` + copies + `.id)`
}

// Besides are the files beside one copy, as BesideColumn gives them.
type Besides []struct {
	Usable  bool           `json:"usable"`
	Numbers []int          `json:"numbers"`
	Reading *media.Reading `json:"reading"`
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
