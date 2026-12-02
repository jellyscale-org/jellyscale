//go:build integration

package transcode

import (
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/subtitles"
)

// A subtitle converted from a file beside a film is not removed because that
// file waits to be checked or read, and is once its copy no longer has the file.
func TestTheAssetSweepKeepsWhatWasMadeFromAFileBesideAFilm(test *testing.T) {
	for _, candidate := range targets(test) {
		test.Run(candidate.name, func(test *testing.T) {
			env := newAssetEnv(test, candidate.fresh(test))
			film := env.addFilm(env.lib, "film", "e1", streams("fp"))
			beside := media.MediaStream{Index: 2_000, Type: "Subtitle", Codec: "subrip", IsExternal: true, IsBeside: true,
				IsTextSubtitleStream: true, Path: "film.fr.srt", Fingerprint: "beside"}
			made := subtitles.Key(media.Source{ID: film.id, ETag: "e1", Streams: []media.MediaStream{beside}}, beside.Index)
			putSized(test, env.st, made, 10)
			env.exec(`INSERT INTO readings (id, kind, media_source_id, token, state, tracks)
				VALUES (gen_random_uuid(), 'subtitle', $1::uuid, 'beside', 'read', $2)`, film.id,
				media.Reading{Tracks: []media.MediaStream{beside}})
			env.exec(`INSERT INTO side_files (media_source_id, key, reading_id, checked_token, seen_token, numbers)
				SELECT $1::uuid, 'film.fr.srt', id, 'side', 'side', '{2000}' FROM readings
				WHERE token = 'beside' AND media_source_id = $1::uuid`, film.id)

			for _, state := range []struct{ why, sql string }{
				{"of a checked file beside a film", ""},
				{"of a file beside a film that waits to be checked", "UPDATE side_files SET checked_token = NULL"},
				{"of a file beside a film that waits to be read", `UPDATE side_files SET checked_token = 'side';
					UPDATE readings SET state = 'waiting', tracks = NULL WHERE token = 'beside'`},
			} {
				if state.sql != "" {
					env.exec(state.sql)
				}
				if err := env.sweep(); err != nil {
					test.Fatal(err)
				}
				env.expect([]string{made}, true, "the subtitle "+state.why)
			}

			env.exec("DELETE FROM side_files")
			if err := env.sweep(); err != nil {
				test.Fatal(err)
			}
			env.expect([]string{made}, false, "the subtitle once the file is no longer beside the film")
		})
	}
}
