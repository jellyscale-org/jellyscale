package main_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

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

// The start check lists its location as a folder, asking for one key at most:
// the folder is the location's prefix followed by /, or the bucket's root when
// the location has no prefix.
func TestTheStartCheckListsItsPrefixAsAFolderWithOneKey(t *testing.T) {
	rows := []struct {
		name   string
		prefix string // Empty when the location has none.
		want   string
	}{
		{name: "a location with a prefix", prefix: "tenant", want: "tenant/"},
		{name: "a location with no prefix", prefix: "", want: ""},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			films, carried := fakeObjectStore(t, false)
			lines := append(baseLines(), s3Lines("films", films)...)
			if row.prefix != "" {
				lines = append(lines, "location.films.prefix = "+row.prefix)
			}
			lines = append(lines, diskLines("made", t.TempDir())...)
			lines = append(lines, "made.location = made")
			env := locationEnv(
				"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID=FILMSKEYID",
				"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY=filmssecret",
			)
			code, out := runJellyscale(t, env, "location", "check", "--config", servertest.ConfigFile(t, lines))
			if code != 0 {
				t.Errorf("the check of an answering store failed:\n%s", out)
			}
			lists := carried.listQueries()
			if len(lists) != 1 {
				t.Fatalf("the films store received %d list requests; want one", len(lists))
			}
			if prefix := lists[0].Get("prefix"); prefix != row.want {
				t.Errorf("the list asks for prefix %q; want %q", prefix, row.want)
			}
			if limit := lists[0].Get("max-keys"); limit != "1" {
				t.Errorf("the list asks for max-keys %q; want 1", limit)
			}
		})
	}
}
