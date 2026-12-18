//go:build integration

package finding_test

// A title no picture is kept beside is given the provider's, which the enricher
// caches in the made location. A viewer is served from there alone.

import (
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv/servertest"
)

// cachedPicture is what a file under the made location's metadata folder is
// called: a still, a poster or a backdrop, by the title and its content.
var cachedPicture = regexp.MustCompile(`^(stills|posters|backdrops)/[0-9a-f-]{36}/[0-9a-f]{64}\.(png|jpg)$`)

// treeOf is each file under root, by its path from root, with the digest of its
// content.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(relative)] = digest(body)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// pictureRig is a deployment with a film that has a poster and a wide picture
// beside it and a show that has none, and a provider that names a poster and a
// backdrop for each. Its enricher has cached them when the rig is built.
type pictureRig struct {
	deploy         *deployment
	stream         string
	fake           *fakeTMDB
	pool           *pgxpool.Pool
	clock          *fakeClock
	stopEnricher   func()
	filmID, showID string

	// The pictures beside the film, and the links they were given.
	localPoster, localWide []byte
	posterLink, wideLink   string
	// The pictures the provider names.
	filmPoster, filmWide, showPoster, showWide []byte
	// The films folder before the enricher ran.
	filmsBefore map[string]string
}

const pictureKey = "tmdb-test-key-picture-9d3e"

func newPictureRig(t *testing.T) *pictureRig {
	t.Helper()
	deploy := started(t)
	rig := &pictureRig{
		deploy: deploy, fake: newFakeTMDB(t),
		localPoster: jpegOf(t, 20, 30, 60), localWide: jpegOf(t, 80, 45, 10),
		filmPoster: pngOf(t, 20, 30, 140), filmWide: jpegOf(t, 64, 36, 90),
		showPoster: pngOf(t, 20, 30, 200), showWide: jpegOf(t, 48, 27, 30),
	}
	rig.fake.nameArtwork(11, 1, rig.filmPoster, rig.filmWide)
	rig.fake.nameArtwork(22, 1, rig.showPoster, rig.showWide)
	deploy.putContent("Quiet Coast (1961)/Quiet Coast (1961).mkv", clip(t, "red"))
	deploy.putContent("Quiet Coast (1961)/poster.jpg", rig.localPoster)
	deploy.putContent("Quiet Coast (1961)/fanart.jpg", rig.localWide)
	deploy.putContent("Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv", clip(t, "blue"))
	deploy.scan()
	rig.stream = deploy.startStream()
	rig.filmID = deploy.titleID("films", "Quiet Coast", "")
	rig.showID = deploy.titleID("shows", "Harbour", "")
	rig.posterLink = deploy.posterOf("films", rig.filmID)
	rig.wideLink = deploy.wantWide("films", rig.filmID, 80, 45, false)
	rig.filmsBefore = treeOf(t, deploy.films)

	rig.pool = testPool(t, deploy)
	rig.clock = newFakeClock(time.Now())
	_, rig.stopEnricher = startEnricher(t, rig.pool, deploy, rig.fake, rig.clock, pictureKey, io.Discard)
	servertest.WaitUntil(t, "the provider's pictures and the episode's still to be cached", func() bool {
		return deploy.count(`SELECT count(*) FROM title_provider_pictures`) == 4 &&
			deploy.count(`SELECT count(*) FROM title_enrichment WHERE still_key IS NOT NULL`) == 1
	})
	return rig
}

// A title with no picture of its own is given the provider's poster and wide
// picture, delivered as a picture kept beside the films is. A picture beside
// the films wins, one field at a time, and one added, changed or removed there
// applies at the next scan, with the provider out of reach.
func TestProviderPicturesFillWhatNoLocalPictureGives(t *testing.T) {
	rig := newPictureRig(t)
	deploy, stream, fake := rig.deploy, rig.stream, rig.fake

	// The pictures are in the made location, each under the title it is of, and
	// nothing was written beside the films.
	if got := treeOf(t, deploy.films); !maps.Equal(got, rig.filmsBefore) {
		t.Errorf("the films folder holds %v after the enricher ran, was %v", got, rig.filmsBefore)
	}
	kinds := map[string]int{}
	for path := range treeOf(t, filepath.Join(deploy.made, "metadata")) {
		if !cachedPicture.MatchString(path) {
			t.Errorf("the made location's metadata folder holds %s, which no cached picture is called", path)
			continue
		}
		parts := strings.SplitN(path, "/", 3)
		kinds[parts[0]]++
		if parts[0] != "stills" && parts[1] != rig.filmID && parts[1] != rig.showID {
			t.Errorf("the cached picture %s is of neither the film nor the show", path)
		}
	}
	if kinds["posters"] != 2 || kinds["backdrops"] != 2 {
		t.Errorf("the made location holds %d posters and %d backdrops, want 2 of each", kinds["posters"], kinds["backdrops"])
	}

	// The film's own pictures win, though the provider names others.
	if got := deploy.posterOf("films", rig.filmID); got != rig.posterLink {
		t.Errorf("the film's poster link is %q, want its own %q", got, rig.posterLink)
	}
	if got := deploy.wantWide("films", rig.filmID, 80, 45, false); got != rig.wideLink {
		t.Errorf("the film's wide picture link is %q, want its own %q", got, rig.wideLink)
	}
	wantPoster(t, "the film's own poster", getAt(t, stream, "", rig.posterLink), rig.localPoster, "image/jpeg")
	wantPoster(t, "the film's own wide picture", getAt(t, stream, "", rig.wideLink), rig.localWide, "image/jpeg")

	// The show has none: it is given the provider's, in the same fields.
	showPoster := deploy.posterOf("shows", rig.showID)
	if showPoster == "" {
		t.Fatal("the show has no poster, though the provider names one")
	}
	if got := deploy.details(rig.showID)["poster"]; got != showPoster {
		t.Errorf("the show's details give the poster %v, its list %q", got, showPoster)
	}
	wantPoster(t, "the show's provider poster", getAt(t, stream, "", showPoster), rig.showPoster, "image/png")
	showWide := deploy.wantWide("shows", rig.showID, 48, 27, false)
	wantPoster(t, "the show's provider wide picture", getAt(t, stream, "", showWide), rig.showWide, "image/jpeg")
	wantPoster(t, "the show's provider poster with a credential that signs nobody in", getAt(t, stream, "not-a-credential", showPoster), rig.showPoster, "image/png")

	// A restored volume changes a file's modification time only; the picture is
	// named by its content, so its link keeps serving.
	var cachedKey string
	if err := rig.pool.QueryRow(t.Context(), `SELECT key FROM title_provider_pictures
		WHERE item_id = $1::uuid AND kind = 'poster'`, rig.showID).Scan(&cachedKey); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(deploy.made, cachedKey), later, later); err != nil {
		t.Fatal(err)
	}
	wantPoster(t, "the show's provider poster after its file's modification time changed", getAt(t, stream, "", showPoster), rig.showPoster, "image/png")

	// From here nothing can reach the provider, and no scan or viewer needs it.
	rig.stopEnricher()
	calls := fake.count()

	// A wide picture taken from beside the film leaves the provider's in its place.
	deploy.remove("Quiet Coast (1961)/fanart.jpg")
	deploy.scan()
	filmWide := deploy.wantWide("films", rig.filmID, 64, 36, false)
	if filmWide == rig.wideLink {
		t.Error("the film's wide picture link did not change when its own picture was removed")
	}
	wantPoster(t, "the film's provider wide picture", getAt(t, stream, "", filmWide), rig.filmWide, "image/jpeg")
	if got := deploy.posterOf("films", rig.filmID); got != rig.posterLink {
		t.Errorf("removing the wide picture changed the film's own poster link from %q to %q", rig.posterLink, got)
	}

	// So does a poster, and the picture served is the provider's.
	deploy.remove("Quiet Coast (1961)/poster.jpg")
	deploy.scan()
	filmPoster := deploy.posterOf("films", rig.filmID)
	if filmPoster == "" || filmPoster == rig.posterLink {
		t.Fatalf("the film's poster link is %q after its own was removed", filmPoster)
	}
	if got := deploy.details(rig.filmID)["poster"]; got != filmPoster {
		t.Errorf("the film's details give the poster %v, its list %q", got, filmPoster)
	}
	wantPoster(t, "the film's provider poster", getAt(t, stream, "", filmPoster), rig.filmPoster, "image/png")

	// A poster added beside the film wins again, and so does one that changes.
	added := jpegOf(t, 24, 36, 120)
	deploy.putContent("Quiet Coast (1961)/poster.jpg", added)
	deploy.scan()
	addedLink := deploy.posterOf("films", rig.filmID)
	if addedLink == "" || addedLink == filmPoster {
		t.Fatalf("the film's poster link is %q after one was added beside it", addedLink)
	}
	wantPoster(t, "the poster added beside the film", getAt(t, stream, "", addedLink), added, "image/jpeg")
	changed := jpegOf(t, 24, 36, 220)
	deploy.replace("Quiet Coast (1961)/poster.jpg", changed)
	deploy.scan()
	changedLink := deploy.posterOf("films", rig.filmID)
	if changedLink == "" || changedLink == addedLink {
		t.Fatalf("the film's poster link is %q after its own changed", changedLink)
	}
	wantPoster(t, "the poster changed beside the film", getAt(t, stream, "", changedLink), changed, "image/jpeg")
	wantPoster(t, "the film's provider wide picture, still the one its own is missing", getAt(t, stream, "", filmWide), rig.filmWide, "image/jpeg")

	// A wide picture put back beside the film wins as well.
	back := jpegOf(t, 96, 54, 250)
	deploy.putContent("Quiet Coast (1961)/fanart.jpg", back)
	deploy.scan()
	backLink := deploy.wantWide("films", rig.filmID, 96, 54, false)
	wantPoster(t, "the wide picture put back beside the film", getAt(t, stream, "", backLink), back, "image/jpeg")

	if got := fake.count(); got != calls {
		t.Errorf("scans and viewers made %d provider calls, want none", got-calls)
	}
}

// A viewer is served the provider's pictures while no provider is there to ask:
// with no key, while it fails and when it is out of reach. A picture not
// refreshed within six months is not served, and a refresh brings it back.
func TestProviderPicturesStayServedWhileTheProviderIsGoneAndExpireAfterSixMonths(t *testing.T) {
	rig := newPictureRig(t)
	deploy, stream, fake, clock := rig.deploy, rig.stream, rig.fake, rig.clock

	showPoster := deploy.posterOf("shows", rig.showID)
	showWide := deploy.wantWide("shows", rig.showID, 48, 27, false)
	// serves fails unless the pictures are served as they were when the provider
	// answered, and the film keeps its own.
	serves := func(when string) {
		t.Helper()
		if got := deploy.posterOf("shows", rig.showID); got != showPoster {
			t.Errorf("%s: the show's poster link is %q, want %q", when, got, showPoster)
		}
		wantPoster(t, when+": the show's poster", getAt(t, stream, "", showPoster), rig.showPoster, "image/png")
		if got := deploy.wantWide("shows", rig.showID, 48, 27, false); got != showWide {
			t.Errorf("%s: the show's wide picture link is %q, want %q", when, got, showWide)
		}
		wantPoster(t, when+": the show's wide picture", getAt(t, stream, "", showWide), rig.showWide, "image/jpeg")
		wantPoster(t, when+": the film's own poster", getAt(t, stream, "", rig.posterLink), rig.localPoster, "image/jpeg")
	}
	serves("with the provider answering")

	// With no key nothing is asked of the provider, and the cache is served.
	rig.stopEnricher()
	calls := fake.count()
	keyless, stopKeyless := startEnricher(t, rig.pool, deploy, fake, clock, "", io.Discard)
	servertest.WaitUntil(t, "the disabled enricher state", func() bool { return metricState(t, keyless, "disabled") == 1 })
	serves("with no provider key")
	stopKeyless()
	if got := fake.count(); got != calls {
		t.Errorf("with no key %d provider calls were made, want none", got-calls)
	}

	// While the provider fails, the failure is kept and the cache is served.
	fake.setMode("fail")
	clock.Add(8 * 24 * time.Hour)
	startEnricher(t, rig.pool, deploy, fake, clock, pictureKey, io.Discard)
	servertest.WaitUntil(t, "a recorded provider failure", func() bool {
		return deploy.count(`SELECT count(*) FROM title_enrichment WHERE failure_count > 0 AND last_failure = 'provider-failed'`) > 0
	})
	serves("while the provider fails")

	// A picture not refreshed within six months is not served. The film's own
	// pictures are no concern of the provider's.
	runSQL(deploy, `UPDATE title_provider_pictures SET fetched_at = now() - interval '151 days'`)
	if got := deploy.posterOf("shows", rig.showID); got != "" {
		t.Errorf("after six months the show's poster link is %q, want none", got)
	}
	if got := deploy.wideOf("shows", rig.showID); got != nil {
		t.Errorf("after six months the show's wide picture is %v, want none", got)
	}
	if got := deploy.details(rig.showID); got["poster"] != nil || got["widePicture"] != nil {
		t.Errorf("after six months the show's details give %v and %v, want no pictures", got["poster"], got["widePicture"])
	}
	wantRefused(t, "the show's poster link after six months", getAt(t, stream, "", showPoster), http.StatusNotFound, "picture-not-found", "reload")
	wantRefused(t, "the show's wide picture link after six months", getAt(t, stream, "", showWide), http.StatusNotFound, "picture-not-found", "reload")
	wantPoster(t, "the film's own poster after six months", getAt(t, stream, "", rig.posterLink), rig.localPoster, "image/jpeg")

	// Once the provider answers, a refresh fetches them again.
	fake.setMode("ok")
	clock.Add(8 * 24 * time.Hour)
	servertest.WaitUntil(t, "the pictures to be fetched again", func() bool {
		return deploy.count(`SELECT count(*) FROM title_provider_pictures WHERE fetched_at > now()`) == 4
	})
	serves("after the provider answered again")

	// And when it is out of reach, the cache is served as it was.
	fake.server.Close()
	clock.Add(8 * 24 * time.Hour)
	servertest.WaitUntil(t, "a recorded unreachable provider", func() bool {
		return deploy.count(`SELECT count(*) FROM title_enrichment WHERE last_failure = 'provider-unreachable'`) > 0
	})
	serves("while the provider is out of reach")
}
