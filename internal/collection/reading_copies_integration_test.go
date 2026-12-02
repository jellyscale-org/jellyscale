//go:build integration

package collection_test

// What becomes of each copy of one film: after an upgrade, while one of them is
// being read, and when the store gives up on one.

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// pool connects to the deployment's database as user, or as the tier's
// superuser when user is empty.
func (deploy *rig) pool(user, password string) *pgxpool.Pool {
	deploy.t.Helper()
	settings, err := pgxpool.ParseConfig(testenv.DatabaseURL(deploy.t))
	if err != nil {
		deploy.t.Fatal(err)
	}
	settings.ConnConfig.Database = deploy.db.Name
	if user != "" {
		settings.ConnConfig.User, settings.ConnConfig.Password = user, password
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		deploy.t.Fatal(err)
	}
	deploy.t.Cleanup(pool.Close)
	return pool
}

// asBeforeReadings leaves the database as the release before films were read
// had it.
func (deploy *rig) asBeforeReadings() *pgxpool.Pool {
	deploy.t.Helper()
	pool := deploy.pool(deploy.db.User, deploy.db.Password)
	for _, name := range []string{"0001_mark.sql", "0002_engine.sql", "0003_people_accounts.sql",
		"0004_collection_titles.sql", "0005_people_device_name_and_use.sql"} {
		body, err := os.ReadFile(filepath.Join("..", "db", "migrations", name))
		if err != nil {
			deploy.t.Fatal(err)
		}
		if _, err := pool.Exec(context.Background(), string(body)); err != nil {
			deploy.t.Fatalf("migration %s: %v", name, err)
		}
	}
	if _, err := pool.Exec(context.Background(), "UPDATE jellyscale_schema SET revision = 5"); err != nil {
		deploy.t.Fatal(err)
	}
	return pool
}

// holdFilm records a film as an earlier release's scan did.
func (deploy *rig) holdFilm(pool *pgxpool.Pool, name, key, identity string, held store.Object) {
	deploy.t.Helper()
	_, err := pool.Exec(context.Background(), `WITH film AS (
			INSERT INTO items (id, kind, name, year, name_key, created)
			VALUES (gen_random_uuid(), 'film', $1, 2001, 'film|' || lower($1) || '|2001|', 1) RETURNING id)
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, content_identity, read_key,
			state, finished_state, finished_location)
		SELECT gen_random_uuid(), id, 'films', $2, $3, $4, $5, 'film|' || lower($1) || '|2001|', 'present', 'present', 'films'
		FROM film`, name, key, held.ETag, held.Size, identity)
	if err != nil {
		deploy.t.Fatal(err)
	}
}

// The files a server already holds are unchanged, so no scan writes them again.
func TestAfterAnUpgradeEveryFilmAlreadyHeldIsRead(t *testing.T) {
	deploy := newRig(t)
	films := deploy.disk("films")
	deploy.put("films", "Held (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Unsampled (2001).mkv", smallFilm(t, ".mkv", "blue"))
	deploy.put("films", "Imaged (2001).iso", content("image", 200_000))
	pool := deploy.asBeforeReadings()
	for name, identity := range map[string]string{"Held": "v1:held", "Unsampled": "", "Imaged": ""} {
		key := name + " (2001).mkv"
		if name == "Imaged" {
			key = name + " (2001).iso"
		}
		held, err := films.remote.Stat(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		deploy.holdFilm(pool, name, key, identity, held)
	}

	deploy.startOn()
	deploy.awaitRead("films", "Held (2001).mkv")
	deploy.awaitRead("films", "Unsampled (2001).mkv")
	if disc := deploy.awaitReading("films", "Imaged (2001).iso"); disc.State != "unsupported" {
		t.Errorf("the disc image is %q after the upgrade; want unsupported", disc.State)
	}
}

// heldWithTwoCopies starts reading a film's first copy, holds that reading, and
// has a scan find a second copy of it meanwhile.
func heldWithTwoCopies(t *testing.T) (deploy *rig, letGo func()) {
	t.Helper()
	setting, started, letGo := heldProbe(t)
	deploy = newRig(t)
	deploy.disk("films")
	deploy.disk("shelf")
	film := smallFilm(t, ".mkv", "red")
	deploy.put("films", "Twin (2001).mkv", film)
	worker := deploy.startOn(setting)
	eventually(t, "reading probe", func() (bool, string) { return started() != "", "none" })
	deploy.put("shelf", "Twin (2001).mkv", film)
	deploy.scan(worker)
	return deploy, letGo
}

func TestACopySeenWithAnotherVersionDuringAReadStaysUnchecked(t *testing.T) {
	deploy, letGo := heldWithTwoCopies(t)
	deploy.exec("UPDATE media_sources SET object_etag = 'another version', checked_token = NULL, retry_at = now() + interval '1 hour' WHERE location = 'shelf'")
	letGo()
	deploy.awaitRead("films", "Twin (2001).mkv")
	if checked := deploy.number("SELECT count(*) FROM media_sources WHERE location = 'shelf' AND checked_token IS NOT NULL"); checked != 0 {
		t.Error("the copy whose new version nothing has looked at was marked checked")
	}
}

func TestAnUnchangedSecondCopyIsReadyWithTheFirstWhicheverTheDatabaseGivesFirst(t *testing.T) {
	deploy, letGo := heldWithTwoCopies(t)
	// Taken off the reading and put back, the copy being read now comes after
	// the other in the order the database finds them.
	reading := rowsOf[struct {
		ID string `db:"id"`
	}](t, deploy.db.Name, "SELECT id::text AS id FROM readings")[0].ID
	deploy.exec("UPDATE media_sources SET reading_id = NULL WHERE location = 'films'")
	deploy.exec("UPDATE media_sources SET reading_id = $1::uuid WHERE location = 'films'", reading)
	letGo()
	deploy.awaitRead("films", "Twin (2001).mkv")
	deploy.awaitRead("shelf", "Twin (2001).mkv")
	if attempts := deploy.number("SELECT max(attempts) FROM readings"); attempts != 1 {
		t.Errorf("the film took %d attempts; want the first to be kept", attempts)
	}
}

// Both copies are refused, so each must be asked for: a fault is the copy's own,
// and holds back neither the other copy nor the film.
func TestACopyTheStoreRefusesDoesNotHoldBackAnotherCopy(t *testing.T) {
	deploy := newRig(t)
	proxy := deploy.throughProxy("films", "seaweedfs")
	film := smallFilm(t, ".mkv", "red")
	keys := []string{"Twice (2001).mkv", "Twice (2001) - copy.mkv"}
	for _, key := range keys {
		deploy.put("films", key, film)
	}
	// The scan samples each small file with one request; every later one is the
	// reading's.
	proxy.setRefuse(func(method, path string, earlier int) bool {
		return method == http.MethodGet && strings.HasSuffix(path, ".mkv") && earlier > 0
	})
	deploy.startOn()
	deploy.awaitNumber("both copies refused", 2, "SELECT count(*) FROM media_sources WHERE reason = 'store-refused'")
	if counted := deploy.number("SELECT max(attempts) FROM readings"); counted != 0 {
		t.Errorf("the store's refusals counted %d attempts against the film; want none", counted)
	}

	proxy.setRefuse(func(method, path string, _ int) bool {
		return method == http.MethodGet && strings.HasSuffix(path, "copy.mkv")
	})
	deploy.exec("UPDATE media_sources SET retry_at = now()")
	deploy.awaitRead("films", keys[0])
}
