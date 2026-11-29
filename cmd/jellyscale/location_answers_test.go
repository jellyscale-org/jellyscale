package main_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A store that accepts each request and never answers is named with its
// reason, and the check ends, within the stated time.
func TestALocationThatNeverAnswersIsNamedWithItsReasonAndEndsTheCheck(t *testing.T) {
	silent, _ := fakeObjectStore(t, true)
	lines := append(baseLines(), s3Lines("films", silent)...)
	lines = append(lines, diskLines("made", t.TempDir())...)
	lines = append(lines, "made.location = made")
	env := locationEnv(
		"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID=FILMSKEYID",
		"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY=filmssecret",
	)
	code, out := runJellyscale(t, env, "location", "check", "--config", servertest.ConfigFile(t, lines))
	if code == 0 {
		t.Errorf("the check passed with a store that never answers:\n%s", out)
	}
	want := "Location films does not answer: the store did not answer within 10 seconds. Check location.films.endpoint, .bucket, .prefix and .region, and the JELLYSCALE_LOCATION_FILMS_ variables."
	if !strings.Contains(out, want) {
		t.Errorf("the check does not name the reason:\nwant: %s\ngot:\n%s", want, out)
	}
}

// A films path that is a file, not a folder, is named as such and never read as
// an empty or present film library.
func TestAFilmsPathThatIsAFileIsNamedAsNotAFolder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "films")
	if err := os.WriteFile(file, []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := append(baseLines(), diskLines("films", file)...)
	lines = append(lines, diskLines("made", t.TempDir())...)
	lines = append(lines, "made.location = made")
	code, out := runJellyscale(t, locationEnv(), "location", "check", "--config", servertest.ConfigFile(t, lines))
	if code == 0 {
		t.Errorf("the check passed with a file where the films folder should be:\n%s", out)
	}
	want := "Location films does not answer: it is not a folder. Check location.films.path."
	if !strings.Contains(out, want) {
		t.Errorf("the check does not name the reason:\nwant: %s\ngot:\n%s", want, out)
	}
}

// Each location's credentials are sent only to its own store: the films store
// sees the films key and never the made key, and the made store the reverse.
func TestEachLocationsCredentialReachesOnlyItsOwnStore(t *testing.T) {
	films, filmsLog := fakeObjectStore(t, false)
	made, madeLog := fakeObjectStore(t, false)
	lines := append(baseLines(), s3Lines("films", films)...)
	lines = append(lines, s3Lines("made", made)...)
	lines = append(lines, "made.location = made")
	env := locationEnv(
		"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID=FILMSKEYID",
		"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY=filmssecret",
		"JELLYSCALE_LOCATION_MADE_ACCESS_KEY_ID=MADEKEYID",
		"JELLYSCALE_LOCATION_MADE_SECRET_ACCESS_KEY=madesecret",
	)
	code, out := runJellyscale(t, env, "location", "check", "--config", servertest.ConfigFile(t, lines))
	if code != 0 {
		t.Fatalf("the check of two answering stores failed:\n%s", out)
	}
	for _, store := range []struct {
		name    string
		log     *requestLog
		own     string
		foreign string
	}{
		{"films", filmsLog, "FILMSKEYID", "MADEKEYID"},
		{"made", madeLog, "MADEKEYID", "FILMSKEYID"},
	} {
		carried := store.log.text()
		if !strings.Contains(carried, store.own) {
			t.Errorf("the %s store was sent no request signed with its own key:\n%s", store.name, carried)
		}
		if strings.Contains(carried, store.foreign) {
			t.Errorf("the %s store was sent the other location's key:\n%s", store.name, carried)
		}
		if strings.Contains(carried, "filmssecret") || strings.Contains(carried, "madesecret") {
			t.Errorf("the %s store was sent a secret:\n%s", store.name, carried)
		}
	}
}
