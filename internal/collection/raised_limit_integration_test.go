//go:build integration

package collection

import (
	"context"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A build that raises a limit reads again what hit it, and checks again what it
// kept from being fingerprinted. This raises two here and asks what a reader
// would take.
func TestARaisedLimitHasExactlyWhatItStoppedReadAgain(t *testing.T) {
	database := servertest.NewDatabase(t)
	address, err := url.Parse(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + database.Name
	ctx := context.Background()
	pool, err := dbtest.OpenDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// held is a checked copy and its concluded reading.
	held := func(identity, limitsHit, unfingerprinted string) (readingID string) {
		t.Helper()
		item, copyID, reading := uuid.NewString(), uuid.NewString(), uuid.NewString()
		fingerprint := ""
		if identity != "" {
			fingerprint = "f"
		}
		_, err := pool.Exec(ctx, `WITH film AS (INSERT INTO items (id, kind) VALUES ($1, 'film')),
			read AS (INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, state, reader,
				limits_hit, unfingerprinted_limit)
				VALUES ($3, 'video', $4, $5, $2, 't', 'read', $6, $7::text[], NULLIF($8, '')))
			INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, content_identity, read_key, state,
				reading_id, checked_token, seen_token)
			VALUES ($2, $1, 'films', $3, 't', 1, $4, '', 'present', $3, 't', 't')`,
			item, copyID, reading, identity, fingerprint, readerVersion, limitsHit, unfingerprinted)
		if err != nil {
			t.Fatal(err)
		}
		return reading
	}
	cut := held("cut", "{keyframes}", "")
	held("other", "{chapters}", "")
	undescribed := held("", "{}", "requests")
	reader := &Reader{Pool: pool, Worker: "w", Locations: []Location{{Name: "films"}},
		Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
	taken := func() (reread, recheck string) {
		t.Helper()
		job, err := reader.claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if job != nil {
			reread = job.readingID
		}
		check, err := reader.claimCheck(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		if check != nil {
			err := pool.QueryRow(ctx, "SELECT reading_id::text FROM media_sources WHERE id = $1::uuid", check.sourceID).Scan(&recheck)
			if err != nil {
				t.Fatal(err)
			}
		}
		return reread, recheck
	}

	before := raisedLimits
	t.Cleanup(func() { raisedLimits = before })
	raisedLimits = map[string]int64{}
	if reread, recheck := taken(); reread != "" || recheck != "" {
		t.Fatalf("with no limit raised, %q is read again and %q checked again", reread, recheck)
	}
	raisedLimits = map[string]int64{"keyframes": 1, "requests": 2}
	if reread, recheck := taken(); reread != cut || recheck != undescribed {
		t.Errorf("after the raise, %q is read again and %q checked again; want %q and %q", reread, recheck, cut, undescribed)
	}
	if reread, recheck := taken(); reread != "" || recheck != "" {
		t.Errorf("while those are being done, %q and %q are taken too", reread, recheck)
	}
}

// An earlier build stopped healthy films with many tracks at the limit on
// requests. Each is read again by itself, once; one that was read is left alone.
func TestAFilmStoppedOnRequestsByAnEarlierBuildIsReadAgainOnce(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, _ := listedFilm(t, pool, shortFilm(t), "film.mkv")
	if done := takeEverythingDue(t, reader); done != 1 {
		t.Fatalf("the film was read %d times; want once", done)
	}

	// As the earlier build stored it, before any raise.
	run(t, pool, "UPDATE readings SET limits_revision = 0")
	if done := takeEverythingDue(t, reader); done != 0 {
		t.Errorf("a film that was read is read %d more times", done)
	}

	run(t, pool, "UPDATE readings SET state = 'failed', reason = 'over-limit', failed_limit = 'requests', limits_revision = 0")
	if done := takeEverythingDue(t, reader); done != 1 {
		t.Errorf("the stopped film was read %d times; want once", done)
	}
	if !holds(t, pool, "(SELECT state = 'read' AND failed_limit IS NULL FROM readings)") {
		t.Error("the stopped film was not read")
	}

	// One that is stopped again waits for a later build.
	run(t, pool, "UPDATE readings SET state = 'failed', reason = 'over-limit', failed_limit = 'requests'")
	if done := takeEverythingDue(t, reader); done != 0 {
		t.Errorf("a film stopped by this build is read %d more times", done)
	}
}
