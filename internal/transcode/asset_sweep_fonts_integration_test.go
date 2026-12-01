//go:build integration

package transcode

import (
	"testing"

	"jellyscale/internal/subtitles"
)

// A font is reached only through a manifest, so one copy that is hidden, waits
// to be checked or could not be read keeps the fonts its own manifests name and
// no others.
func TestACopyThatCannotBeJudgedKeepsOnlyTheFontsItsManifestsName(test *testing.T) {
	states := map[string]string{
		"hidden and waiting to be checked": "UPDATE media_sources SET state = 'hidden', checked_token = NULL WHERE id = $1",
		"waiting to be checked":            "UPDATE media_sources SET checked_token = NULL WHERE id = $1",
		"read as no video":                 "UPDATE readings SET state = 'failed', reason = 'not-a-video', tracks = NULL WHERE media_source_id = $1",
	}
	for _, candidate := range targets(test) {
		for name, leave := range states {
			test.Run(candidate.name+"/"+name, func(test *testing.T) {
				env, film, previous, current := newVersionedAssetFilm(test, candidate.fresh(test))
				named, unnamed := fontSum("the other copy names it "+film.id), fontSum("no manifest names it "+film.id)
				other := env.addFilm(env.lib, "other", "o1", streams("fp"))
				kept := env.putVersion(other, "o1", streams("fp"), named)
				env.exec(leave, other.id)
				// A copy with no manifest at all names no font either.
				bare := env.addFilm(env.lib, "bare", "b1", streams("fp"))
				env.exec(leave, bare.id)
				putSized(test, env.st, subtitles.FontKey(unnamed), 10)

				if err := env.sweep(); err != nil {
					test.Fatal(err)
				}
				env.expect(append(previous.fonts, subtitles.FontKey(unnamed)), false, "a font no manifest that stays names")
				env.expect(append(kept.fonts, kept.manifest), true, "the other copy's manifest and the font it names")
				env.expect(current.fonts, true, "the fonts of a current version")
			})
		}
	}
}
