//go:build integration

package transcode

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The asset sweep judges an object only when its owner folder is spelled as the
// server writes an id: lower case, hyphenated. A folder named any other way is
// not the sweep's. It is left where it is and counted, and it never stops the
// sweep from removing the orphans listed after it. (Go reads some spellings as an
// id that Postgres refuses, such as urn:uuid:<id>: the question about the folder
// failed, and the sweep stopped there, every sweep, with every later orphan left.)
func TestTheAssetSweepLeavesAFolderOfNoKnownOwnerAndRemovesTheOrphansAroundIt(t *testing.T) {
	sum := strings.Repeat("a", 64)
	id := uuid.NewString()
	cases := []struct {
		name   string
		strays []string
	}{
		{"an id spelled another way", []string{
			providerPictureKey("posters", "urn:uuid:"+id, sum),                 // Go reads it, Postgres refuses it.
			providerPictureKey("backdrops", "["+id+"]", sum),                   // Likewise.
			providerPictureKey("stills", "urn:uuid:"+id, sum),                  // Likewise, for a still.
			providerPictureKey("posters", strings.ToUpper(id), sum),            // Postgres reads it, and no row names it.
			providerPictureKey("backdrops", "{"+id+"}", sum),                   // Likewise.
			providerPictureKey("stills", strings.ReplaceAll(id, "-", ""), sum), // Likewise.
			"subtitles/" + strings.ToUpper(id) + "/hash/0.json",
		}},
		{"an owner that is no id", []string{
			"subtitles/backup/old/0.json",
			"subtitles/backup/old/0.vtt",
			"subtitles/backup/old/0.sup",
			"subtitles/backup/old/0.mkv",
			"attachments/backup/old.fonts",
			"chapters/backup/old/0.jpg",
		}},
	}
	for _, tg := range targets(t) {
		for _, tc := range cases {
			t.Run(tg.name+"/"+tc.name, func(t *testing.T) {
				tg := tg.fresh(t) // Its own prefix: no subtest sees another's leftovers.
				e := newAssetEnv(t, tg)

				kept := e.addFilm(e.lib, "kept", "k1", streams("fp"))
				keptV := e.putVersion(kept, "k1", streams("fp"), fontSum("k"))
				// What the sweep lists after the folders under metadata/posters and
				// metadata/backdrops: a still no title names, a removed film's subtitles, and
				// its font, which the sweep judges last.
				gone := e.addFilm(e.lib, "gone", "g1", streams("fp"))
				goneV := e.putVersion(gone, "g1", streams("fp"), fontSum("g"))
				e.remove(gone)
				orphanStill := "metadata/stills/" + uuid.NewString() + "/" + sum + ".png"
				putSized(t, e.st, orphanStill, 16)
				for _, stray := range tc.strays {
					putSized(t, e.st, stray, 16)
				}

				if err := e.sweep(); err != nil {
					t.Fatal(err)
				}
				e.expect(tc.strays, true, "a folder of no known owner")
				e.expect(keptV.all(), true, "the current version of a film that stays")
				e.expect(append(goneV.all(), orphanStill), false, "what nothing needs, listed after a folder of no known owner")
				logged := e.logged.String()
				if strings.Contains(logged, "level=ERROR") {
					t.Errorf("the sweep failed on a folder of no known owner:\n%s", logged)
				}
				if counted := regexp.MustCompile(fmt.Sprintf(`swept an asset store.* unknown=%d\b`, len(tc.strays))); !counted.MatchString(logged) {
					t.Errorf("the sweep does not say it left %d objects it does not know:\n%s", len(tc.strays), logged)
				}
			})
		}
	}
}
