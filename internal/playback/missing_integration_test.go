//go:build integration

package playback_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/place"
	"jellyscale/internal/testenv"
)

// savedPosition reads the viewer's place in the title the way the Place domain
// does, so the check sees the saved position and not a playback's last report.
func savedPosition(t *testing.T, database, titleID string) int64 {
	t.Helper()
	settings, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	settings.ConnConfig.Database = database
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var profileID string
	if err := pool.QueryRow(context.Background(), `SELECT profile_id FROM devices LIMIT 1`).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	position, err := place.Read(context.Background(), pool, profileID, titleID)
	if err != nil {
		t.Fatal(err)
	}
	return position
}

// Criterion 2. A version whose file is missing but still listed (held: its place
// lost more than half its films) is never chosen: another version of the title
// plays, and the answer says the asked one's file is gone; a title with no file
// there is refused with that reason.
func TestPlayNeverChoosesAVersionWhoseFileIsMissing(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Held Tide (2004)/Held Tide (2004) - 720p.mkv": clip(t, ".mkv", "red", 720),
		"Held Tide (2004)/Held Tide (2004) - 480p.mp4": clip(t, ".mp4", "blue", 480),
		"Lost Tide (2004).mkv":                         clip(t, ".mkv", "green", 180),
	})
	held := deploy.filmID("Held Tide")
	missing := deploy.versionOfHeight(held, 720)
	there := deploy.versionOfHeight(held, 480)
	lost := deploy.filmID("Lost Tide")

	// The viewer stops part-way in the title that is about to lose its only file.
	watching := deploy.played(deploy.credential, map[string]any{"titleId": lost, "device": phone()})
	deploy.reached(deploy.credential, watching.ID, watching.StartMs+1500)
	before := savedPosition(t, deploy.db.Name, lost)

	// Two of the three files go, so the scan holds them rather than believe them gone.
	for _, key := range []string{"Held Tide (2004)/Held Tide (2004) - 720p.mkv", "Lost Tide (2004).mkv"} {
		if err := os.Remove(filepath.Join(deploy.films, key)); err != nil {
			t.Fatal(err)
		}
	}
	deploy.scan()
	if got := deploy.count("SELECT count(*) FROM media_sources WHERE state = 'held'"); got != 2 {
		t.Fatalf("the scan holds %d files, want the 2 that went", got)
	}

	for _, asked := range []map[string]any{{"titleId": held}, {"titleId": held, "versionId": missing}} {
		asked["device"] = phone()
		var got struct {
			VersionID string `json:"versionId"`
			Chosen    any    `json:"chosen"`
			Link      string `json:"link"`
		}
		deploy.decode(deploy.play(deploy.credential, asked), http.StatusCreated, &got)
		if got.VersionID != there {
			t.Errorf("asked %v: played %s, want the version whose file is there, %s", asked["versionId"], got.VersionID, there)
		}
		if asked["versionId"] != nil {
			same(t, "chosen", got.Chosen, `{"asked":"`+missing+`","because":"film-gone"}`)
		}
		if answer := fetch(t, deploy.base, got.Link, map[string]string{"Range": "bytes=0-99"}); answer.status != http.StatusPartialContent {
			t.Errorf("asked %v: the link answered %d, want 206", asked["versionId"], answer.status)
		}
	}
	wantRefused(t, "a title whose only file is missing", deploy.play(deploy.credential, map[string]any{"titleId": lost, "device": phone()}),
		http.StatusGone, "film-gone", "reload")

	// Neither the held scan in between nor the film-gone Play removes or moves
	// the place: before was read before the scan, after once both have happened.
	if after := savedPosition(t, deploy.db.Name, lost); before == 0 || after != before {
		t.Fatalf("a held scan or a film-gone Play removed or changed the saved position: before %d, after %d", before, after)
	}
}
