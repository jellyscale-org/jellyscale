//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
)

// The asset sweep's judgement of the pictures a provider gave a title. A
// picture is kept while its row is younger than the sweep's window and its
// title is not hidden past the removal window; every other object under the
// picture folders that names a title is removed, so nothing cached from the
// provider outlives the provider's limit or its title.

func providerPictureKey(folder, itemID, sum string) string {
	return "metadata/" + folder + "/" + itemID + "/" + sum + ".png"
}

// item makes a title hidden for hiddenDays days (not hidden for none).
func (e *assetEnv) item(hiddenDays int) string {
	e.t.Helper()
	id := uuid.NewString()
	if hiddenDays == 0 {
		e.exec(`INSERT INTO items (id) VALUES ($1)`, id)
	} else {
		e.exec(`INSERT INTO items (id, hidden_since) VALUES ($1, now() - make_interval(days => $2))`, id, hiddenDays)
	}
	return id
}

// cachePicture records the provider picture of a title as fetched ageDays ago.
func (e *assetEnv) cachePicture(itemID, kind, key string, ageDays int) {
	e.t.Helper()
	e.exec(`INSERT INTO title_provider_pictures (item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		VALUES ($1, $2, '/named.png', 'made', $3, 'sha', 20, 30, now() - make_interval(days => $4))`, itemID, kind, key, ageDays)
}

func TestTheAssetSweepCollectsRetiredProviderPicturesAndKeepsLiveOnes(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			tg := tg.fresh(t)
			e := newAssetEnv(t, tg)
			sum := func(character string) string { return strings.Repeat(character, 64) }

			live := e.item(0)
			livePoster, liveWide := providerPictureKey("posters", live, sum("a")), providerPictureKey("backdrops", live, sum("b"))
			e.cachePicture(live, "poster", livePoster, 0)
			e.cachePicture(live, "wide", liveWide, 0)
			replacedWide := providerPictureKey("backdrops", live, sum("e")) // What the title's wide picture was.

			aging := e.item(0) // Served until the 150th day, and kept a day past that.
			agingKey := providerPictureKey("posters", aging, sum("c"))
			e.cachePicture(aging, "poster", agingKey, 149)
			expired := e.item(0)
			expiredKey := providerPictureKey("posters", expired, sum("c"))
			e.cachePicture(expired, "poster", expiredKey, 152)

			hiddenLong, hiddenShort := e.item(31), e.item(10)
			hiddenLongKey, hiddenShortKey := providerPictureKey("posters", hiddenLong, sum("d")), providerPictureKey("backdrops", hiddenShort, sum("d"))
			e.cachePicture(hiddenLong, "poster", hiddenLongKey, 0)
			e.cachePicture(hiddenShort, "wide", hiddenShortKey, 0)

			orphan := providerPictureKey("posters", uuid.NewString(), sum("d"))
			// Not what the sweep judges: a file of the operator's, and one that names no title.
			notes := "metadata/posters/notes.txt"
			nameless := "metadata/backdrops/not-a-title/" + sum("f") + ".png"
			kept := []string{livePoster, liveWide, agingKey, hiddenShortKey, notes, nameless}
			removed := []string{expiredKey, hiddenLongKey, orphan, replacedWide}
			for _, key := range append(append([]string{}, kept...), removed...) {
				putSized(t, e.st, key, 16)
			}

			if err := e.sweep(); err != nil {
				t.Fatal(err)
			}
			e.expect(kept, true, "a picture its title's row names inside the window, and files the sweep does not judge")
			e.expect(removed, false, "a picture past the window, of a title hidden past its removal, no row names, or replaced")
			if !strings.Contains(e.logged.String(), "pictures") {
				t.Errorf("the sweep log does not report pictures:\n%s", e.logged)
			}
		})
	}
}

// Live pictures are loaded into the sweep's keep set in one bulk query, so
// none is asked about or deleted per object and Postgres work does not grow
// with the number of cached pictures.
func TestTheAssetSweepKeepsLiveProviderPicturesWithoutPerPictureQueries(t *testing.T) {
	keep := func(titles int) int64 {
		e := newAssetEnv(t, targets(t)[0])
		var keys []string
		for index := range titles {
			id := e.item(0)
			for _, kind := range []struct{ name, folder string }{{"poster", "posters"}, {"wide", "backdrops"}} {
				key := providerPictureKey(kind.folder, id, strings.Repeat(fmt.Sprintf("%x", index%16), 64))
				e.cachePicture(id, kind.name, key, 0)
				putSized(t, e.st, key, 10)
				keys = append(keys, key)
			}
		}
		spy := &spyStore{Store: e.st}
		e.cache.Put(e.tg.uri, spy)
		proxy := testenv.NewDBProxy(t, ownDatabase(t))
		var queries atomic.Int64
		proxy.OnStatement(func(sent []byte) bool {
			if len(sent) > 0 && sent[0] == 'Q' {
				queries.Add(1)
			}
			return false
		}, nil, nil)
		pool, err := dbtest.OpenDSN(context.Background(), withParam(t, proxy.DSN(), "default_query_exec_mode", "simple_protocol"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		w := e.worker()
		w.Pool = pool
		w.Segments = nil
		queries.Store(0)
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if deletes := spy.deleteCount(); deletes != 0 {
			t.Errorf("the sweep attempted to delete %d of the %d live pictures", deletes, len(keys))
		}
		e.expect(keys, true, "a live provider picture")
		return queries.Load()
	}
	small, large := keep(2), keep(20)
	t.Logf("asset sweep queries: %d for 2 titles with pictures, %d for 20", small, large)
	if small == 0 {
		t.Fatal("the sweep asked Postgres nothing: the counter sees no statements")
	}
	if large != small {
		t.Errorf("asset sweep asked Postgres %d times for 20 titles with pictures and %d for 2", large, small)
	}
}

// A picture whose row lands after the sweep read its state is in no keep set,
// so the question the delete asks under the title's lock is what keeps it.
func TestTheAssetSweepKeepsAProviderPictureNamedAfterItReadItsState(t *testing.T) {
	e := newAssetEnv(t, targets(t)[0])
	id := e.item(0)
	key := providerPictureKey("posters", id, strings.Repeat("a", 64))
	putSized(t, e.st, key, 16)

	proxy := testenv.NewDBProxy(t, ownDatabase(t))
	pool, err := dbtest.OpenDSN(context.Background(), withParam(t, proxy.DSN(), "default_query_exec_mode", "simple_protocol"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	w := e.worker()
	w.Pool = pool
	w.Segments = nil
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	// The last question of the state read is held once answered, before the sweep sees the answer.
	proxy.OnStatement(func(sent []byte) bool {
		return len(sent) > 0 && sent[0] == 'Q' && strings.Contains(string(sent), "SELECT p.key FROM title_provider_pictures")
	}, nil, func() { close(reached); <-release })
	swept := make(chan error, 1)
	go func() { swept <- w.Sweep(context.Background()) }()
	select {
	case <-reached:
	case err := <-swept:
		t.Fatalf("the sweep ended (%v) without asking which pictures to keep", err)
	case <-time.After(time.Minute):
		t.Fatal("timed out waiting for the sweep to read its state")
	}
	e.cachePicture(id, "poster", key, 0) // The enricher names the picture now.
	letGo()
	select {
	case err := <-swept:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the released sweep did not return in a minute")
	}
	e.expect([]string{key}, true, "a picture a row named after the sweep read its state")
}

// A picture of a title whose enricher is writing it (the shared asset lock of
// the title is held) is left for the next sweep though no row names it yet.
func TestTheAssetSweepLeavesAProviderPictureWhileItsTitleHoldsItsAssetLock(t *testing.T) {
	e := newAssetEnv(t, targets(t)[0])
	id := e.item(0)
	key := providerPictureKey("posters", id, strings.Repeat("a", 64))
	putSized(t, e.st, key, 16)

	conn, err := e.r.pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		if _, err := conn.Exec(context.Background(), "SELECT pg_advisory_unlock_all()"); err != nil {
			conn.Conn().Close(context.Background()) //nolint:errcheck
		}
		conn.Release()
	}
	t.Cleanup(release)
	if _, err := conn.Exec(context.Background(), "SELECT pg_advisory_lock_shared(hashtextextended($1, 0))", "asset:"+id); err != nil {
		t.Fatal(err)
	}
	if err := e.sweep(); err != nil {
		t.Fatal(err)
	}
	e.expect([]string{key}, true, "a picture whose title's asset lock is held")

	release()
	if err := e.sweep(); err != nil {
		t.Fatal(err)
	}
	e.expect([]string{key}, false, "a picture no row names, once its title's asset lock is free")
}

// The sweep's re-check of a picture before it deletes it uses the table's
// primary key, never a sequential scan of every picture.
func TestTheAssetWantedPictureQueryUsesThePrimaryKey(t *testing.T) {
	e := newAssetEnv(t, targets(t)[0])
	e.exec(`INSERT INTO items (id) SELECT gen_random_uuid() FROM generate_series(1, 1000)`)
	e.exec(`INSERT INTO title_provider_pictures (item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		SELECT id, 'poster', '/named.png', 'made', 'metadata/posters/' || id || '/' || repeat('a', 64) || '.png', 'sha', 20, 30, now()
		FROM items`)
	e.exec(`ANALYZE title_provider_pictures`)
	var itemID, key string
	if err := e.r.pool.QueryRow(context.Background(), `SELECT item_id::text, key FROM title_provider_pictures LIMIT 1`).Scan(&itemID, &key); err != nil {
		t.Fatal(err)
	}
	var text string
	if err := e.r.pool.QueryRow(context.Background(), "EXPLAIN (FORMAT JSON) "+pictureWantedSQL, key, itemID).Scan(&text); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan explainPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(text), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("EXPLAIN output = %q, %v", text, err)
	}
	if planHasNode(plans[0].Plan, "title_provider_pictures", "Seq Scan") {
		t.Fatalf("the picture re-check sequentially scans title_provider_pictures: %s", text)
	}
	if !planHasIndex(plans[0].Plan, "title_provider_pictures", "title_provider_pictures_pkey") {
		t.Fatalf("the picture re-check does not use title_provider_pictures_pkey: %s", text)
	}
}
