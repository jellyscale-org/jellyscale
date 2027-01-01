//go:build integration

package transcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/library/librarytest/storetest"

	"github.com/google/uuid"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
)

// The asset store's sweep. A worker's Sweep removes from each library's
// asset store what no version of any file needs: the subtitle text (inside the
// film or a file beside it), the .sup copies, the primary image, the fonts
// manifest and the chapter pictures of a file that was removed (its item is
// gone) and of the previous version of a changed file (a
// new ETag, or a new fingerprint of a subtitle file beside the film), and
// the fonts no remaining manifest names. Every key below is made by the
// functions the code uses (subtitles.Key, SupKey, FontsKey, FontKey,
// library.ChapterDir and ChapterKey, and images/<item>/<tag>), so a
// change of a key's shape changes the fixture with it.

type assetEnv struct {
	t      *testing.T
	r      *rig
	tg     target
	st     store.Store
	cache  *storetest.Cache
	lib    string
	log    *slog.Logger
	logged *logs
}

func newAssetEnv(t *testing.T, tg target) *assetEnv {
	t.Helper()
	st := tg.open(t)
	r := newRig(t, store.NewPosix(t.TempDir())) // The transcode store: empty.
	r.setMade(t, tg.uri)
	e := &assetEnv{t: t, r: r, tg: tg, st: st, cache: &storetest.Cache{}}
	e.log, e.logged = newLogs()
	e.lib = uuid.NewString()
	return e
}

func (e *assetEnv) worker() *Worker {
	return &Worker{Pool: e.r.pool, Sources: e.r.sources, Segments: e.r.segments, Log: e.log, Media: e.cache.Open, Retention: 24 * time.Hour}
}

func (e *assetEnv) sweep() error { return e.worker().Sweep(context.Background()) }

func (e *assetEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.r.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

type assetFilm struct{ id, library string }

// streams of a film: a text track inside it (0), a PGS track (1), and a
// subtitle file beside it (2) at the given fingerprint.
func streams(fingerprint string) []media.Track {
	return []media.Track{
		{Index: 0, Kind: "subtitle", Codec: "subrip", Text: true},
		{Index: 1, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true},
		{Index: 2, Kind: "subtitle", Codec: "subrip", Beside: true, Text: true, Key: "film.en.srt", Fingerprint: fingerprint},
	}
}

// addFilm makes the item and its source, at the etag and streams.
func (e *assetEnv) addFilm(library, name, etag string, st []media.Track) assetFilm {
	e.t.Helper()
	id := uuid.NewString()
	raw, err := json.Marshal(media.Reading{Tracks: st})
	if err != nil {
		e.t.Fatal(err)
	}
	e.exec("INSERT INTO items (id) VALUES ($1)", id)
	e.exec(`INSERT INTO media_sources (id, item_id, store_key, size, object_etag) VALUES ($1, $1, $2, 1, $3)`, id, name+".mkv", etag)
	readingID := uuid.NewString()
	e.exec(`INSERT INTO readings (id, kind, media_source_id, token, state, container, length_ms, tracks)
		VALUES ($1, 'video', $2, $3, 'read', 'mkv', 90000, $4)`, readingID, id, etag, raw)
	e.exec(`UPDATE media_sources SET reading_id = $2, checked_token = object_etag WHERE id = $1`, id, readingID)
	return assetFilm{id, library}
}

// version is every asset of one version of a film, by what it is.
type version struct {
	text, sup, chapters, fonts []string
	manifest                   string
	webVTT                     string // The text track's, which a pass puts beside its bundle.
	derived                    string // The text read from the PGS track.
}

func (v version) all() []string {
	all := append(append(append(append([]string{}, v.text...), v.sup...), v.chapters...), v.fonts...)
	all = append(all, v.manifest, v.webVTT, v.derived)
	return all
}

func fontSum(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// putVersion stores the assets of the film's version (its etag and streams)
// and the fonts it names (by sum; stored if not already).
func (e *assetEnv) putVersion(f assetFilm, etag string, st []media.Track, fonts ...string) version {
	e.t.Helper()
	src := media.Source{ID: f.id, ETag: etag, Streams: (media.Reading{Tracks: st}).Streams()}
	v := version{
		text:     []string{subtitles.Key(src, 0), subtitles.Key(src, 2)},
		sup:      []string{subtitles.SupKey(src, 1)},
		manifest: subtitles.FontsKey(f.id, etag),
		webVTT:   subtitles.WebVTTKey(src, 0),
		derived:  subtitles.DerivedKey(src, 1),
	}
	dir := library.ChapterDir(f.id, etag)
	v.chapters = []string{library.ChapterKey(dir, 0, []byte("first")), library.ChapterKey(dir, 1, []byte("second"))}
	named := map[int]string{}
	for i, sum := range fonts {
		named[3+i] = sum
		v.fonts = append(v.fonts, subtitles.FontKey(sum))
	}
	body, err := json.Marshal(named)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, key := range append(append(append(append([]string{v.webVTT, v.derived}, v.text...), v.sup...), v.chapters...), v.fonts...) {
		putSized(e.t, e.st, key, 10)
	}
	if err := e.st.Put(context.Background(), v.manifest, strings.NewReader(string(body))); err != nil {
		e.t.Fatal(err)
	}
	return v
}

// remove deletes the item of a film that is gone, with its source and reading.
func (e *assetEnv) remove(f assetFilm) {
	e.exec("UPDATE media_sources SET reading_id = NULL WHERE item_id = $1", f.id)
	e.exec("DELETE FROM readings WHERE media_source_id IN (SELECT id FROM media_sources WHERE item_id = $1)", f.id)
	e.exec("DELETE FROM items WHERE id = $1", f.id)
}

func (e *assetEnv) expect(keys []string, present bool, why string) {
	e.t.Helper()
	for _, key := range keys {
		_, err := e.st.Stat(context.Background(), key)
		switch {
		case present && err != nil:
			e.t.Errorf("%s: %s is gone (%v)", why, key, err)
		case !present && err == nil:
			e.t.Errorf("%s: %s is still there", why, key)
		case !present && !errors.Is(err, store.ErrNotFound):
			e.t.Errorf("%s: asking for %s: %v", why, key, err)
		}
	}
}

func TestTheAssetSweepRemovesWhatNoVersionNeedsAndKeepsTheRest(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			tg := tg.fresh(t) // Its own prefix: no subtest sees another's leftovers.
			e := newAssetEnv(t, tg)
			shared, onlyK, onlyR, old, current, orphan := fontSum("shared"), fontSum("k"), fontSum("r"), fontSum("old"), fontSum("new"), fontSum("none")

			// A film that stays: its current version, and a font a removed film names too.
			kept := e.addFilm(e.lib, "kept", "k1", streams("fp"))
			keptV := e.putVersion(kept, "k1", streams("fp"), shared, onlyK)

			// A film whose item was removed.
			removed := e.addFilm(e.lib, "removed", "r1", streams("fp"))
			removedV := e.putVersion(removed, "r1", streams("fp"), shared, onlyR)
			e.remove(removed)

			// A film replaced by a new file (new ETag): the old version goes, the new stays.
			changed := e.addFilm(e.lib, "changed", "c2", streams("fp"))
			oldV := e.putVersion(changed, "c1", streams("fp"), old)
			newV := e.putVersion(changed, "c2", streams("fp"), current)

			// A subtitle file beside the film edited (same file, new fingerprint): the old text goes.
			edited := e.addFilm(e.lib, "edited", "e1", streams("fp2"))
			editedOld := e.putVersion(edited, "e1", streams("fp1"))
			editedNew := e.putVersion(edited, "e1", streams("fp2"))
			oldText := subtitles.Key(media.Source{ID: edited.id, ETag: "e1", Streams: (media.Reading{Tracks: streams("fp1")}).Streams()}, 2)
			newText := subtitles.Key(media.Source{ID: edited.id, ETag: "e1", Streams: (media.Reading{Tracks: streams("fp2")}).Streams()}, 2)
			if oldText == newText {
				t.Fatal("the fingerprint is not in the key of a subtitle file beside the film")
			}

			// A font no manifest names.
			putSized(t, e.st, subtitles.FontKey(orphan), 10)

			spy := &spyStore{Store: e.st}
			e.cache.Put(tg.uri, spy)
			if err := e.sweep(); err != nil {
				t.Fatal(err)
			}

			e.expect(keptV.all(), true, "the current version of a film that stays")
			e.expect(newV.all(), true, "the current version of a changed film")
			e.expect(append(editedNew.all(), newText), true, "the current version of a film whose subtitle file was edited")

			e.expect(removedV.text, false, "subtitle text of a removed file")
			e.expect(removedV.sup, false, ".sup of a removed file")
			e.expect(removedV.chapters, false, "chapter pictures of a removed file")
			e.expect([]string{removedV.manifest, subtitles.FontKey(onlyR)}, false, "the fonts manifest and a font of a removed file")
			e.expect([]string{subtitles.FontKey(shared)}, true, "a font a removed film and a kept film share")

			e.expect(oldV.text, false, "subtitle text of the previous version")
			e.expect(oldV.sup, false, ".sup of the previous version")
			e.expect(oldV.chapters, false, "chapter pictures of the previous version")
			e.expect([]string{oldV.manifest, subtitles.FontKey(old)}, false, "the manifest and a font of the previous version")

			e.expect([]string{oldText}, false, "the old text of a subtitle file that was edited")
			e.expect(editedOld.chapters, true, "the chapter pictures of the same version of the edited film")

			e.expect([]string{subtitles.FontKey(orphan)}, false, "a font that no manifest names")

			// The log says how many objects of each kind went, and they add up to what was deleted.
			total := 0
			for _, kind := range []string{"subtitle", "sup", "font", "chapter", "manifest"} {
				match := regexp.MustCompile(`\b`+kind+`\w*=(\d+)`).FindAllStringSubmatch(e.logged.String(), -1)
				for _, m := range match {
					n, _ := strconv.Atoi(m[1])
					total += n
				}
				if kind != "manifest" && len(match) == 0 {
					t.Errorf("the log does not say how many %s objects were removed:\n%s", kind, e.logged)
				}
			}
			if deleted := spy.deleteCount(); total != deleted {
				t.Errorf("the log counts %d objects removed, and %d were deleted:\n%s", total, deleted, e.logged)
			}

			// A second sweep has nothing to do, and nothing that stays goes.
			deleted := spy.deleteCount()
			if err := e.sweep(); err != nil {
				t.Fatal(err)
			}
			if n := spy.deleteCount() - deleted; n != 0 {
				t.Errorf("a second sweep deleted %d more objects", n)
			}
		})
	}
}

// Two films at their current versions keep their assets, a removed film's go,
// and the made location is listed once.
func TestASweepListsTheMadeLocationOnceAndKeepsEveryFilmsAssets(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			tg := tg.fresh(t) // Its own prefix: no subtest sees another's leftovers.
			e := newAssetEnv(t, tg)

			a := e.addFilm(e.lib, "a", "a1", streams("fp"))
			av := e.putVersion(a, "a1", streams("fp"))
			b := e.addFilm(e.lib, "b", "b1", streams("fp"))
			bv := e.putVersion(b, "b1", streams("fp"))
			gone := e.addFilm(e.lib, "gone", "g1", streams("fp"))
			goneV := e.putVersion(gone, "g1", streams("fp"))
			e.remove(gone)

			spy := &spyStore{Store: e.st}
			e.cache.Put(tg.uri, spy)
			if err := e.sweep(); err != nil {
				t.Fatal(err)
			}
			e.expect(av.all(), true, "the first film's current assets")
			e.expect(bv.all(), true, "the second film's current assets")
			e.expect(goneV.all(), false, "the assets of the removed film")
			if n := spy.listCount(); n != 1 {
				t.Errorf("a sweep listed the made location %d times, want once", n)
			}
		})
	}
}

// A job that is queued or running is writing: what it writes is not removed
// though it belongs to a version no item shows any more, and goes after the
// job has ended. The fonts job puts the fonts first and the manifest last, so a
// font no manifest names yet stays while a fonts job runs, anywhere.
func TestTheAssetSweepLeavesWhatARunningJobIsWritingAndRemovesItWhenTheJobHasEnded(t *testing.T) {
	type jobCase struct {
		name, kind string
		key        func(f assetFilm, old version) string
		writing    func(old version, fontless string) []string
	}
	cases := []jobCase{
		{"a pass over the film's text tracks", "track", func(f assetFilm, _ version) string {
			return subtitles.PassKey(media.Source{ID: f.id, ETag: "o1"})
		}, func(old version, _ string) []string { return old.text[:1] }},
		{"a subtitle file beside the film", "track", func(_ assetFilm, old version) string { return old.text[1] },
			func(old version, _ string) []string { return old.text[1:] }},
		{"a .sup copy", "sup", func(_ assetFilm, old version) string { return old.sup[0] },
			func(old version, _ string) []string { return old.sup }},
		{"the fonts of a film", "fonts", func(f assetFilm, old version) string { return old.manifest },
			func(old version, fontless string) []string {
				return []string{old.manifest, subtitles.FontKey(fontless)}
			}},
		{"chapter pictures", "chapters", func(f assetFilm, _ version) string { return "chapters/" + f.id },
			func(old version, _ string) []string { return old.chapters }},
	}
	for _, tg := range targets(t) {
		for _, tc := range cases {
			t.Run(tg.name+"/"+tc.name, func(t *testing.T) {
				tg := tg.fresh(t) // Its own prefix: no subtest sees another's leftovers.
				e := newAssetEnv(t, tg)
				f := e.addFilm(e.lib, "f", "n2", streams("fp"))
				old := e.putVersion(f, "o1", streams("fp"))
				now := e.putVersion(f, "n2", streams("fp"))
				fontless := fontSum("written before its manifest")
				putSized(t, e.st, subtitles.FontKey(fontless), 10)
				if tc.kind == "chapters" {
					e.exec("INSERT INTO chapter_images (source_id, etag, state, attempts) VALUES ($1, 'o1', 'making', 1)", f.id)
				}
				e.exec(`INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at, attempts)
					VALUES ($1, $2, $3, $3, 0, 'running', 'w', now() + interval '1 hour', 1)`, tc.key(f, old), tc.kind, f.id)

				if err := e.sweep(); err != nil {
					t.Fatal(err)
				}
				e.expect(tc.writing(old, fontless), true, "what a running "+tc.kind+" job is writing")
				e.expect(now.all(), true, "the current version")

				e.exec("UPDATE subtitle_jobs SET state = 'done', ended_at = now()")
				if tc.kind == "chapters" {
					e.exec("DELETE FROM chapter_images")
				}
				if err := e.sweep(); err != nil {
					t.Fatal(err)
				}
				e.expect(tc.writing(old, fontless), false, "what the "+tc.kind+" job wrote, once it has ended")
				e.expect(now.all(), true, "the current version, after the job ended")
			})
		}
	}
}

// A listing of the asset store that fails removes nothing from it and says why.
func TestAFailedAssetListingRemovesNothingAndSaysWhy(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			tg := tg.fresh(t) // Its own prefix: no subtest sees another's leftovers.
			e := newAssetEnv(t, tg)
			f := e.addFilm(e.lib, "f", "r1", streams("fp"))
			v := e.putVersion(f, "r1", streams("fp"), fontSum("r"))
			e.remove(f)
			spy := &spyStore{Store: e.st}
			spy.failLists(errors.New("the asset store has gone to lunch"))
			e.cache.Put(tg.uri, spy)
			_ = e.sweep()
			if n := spy.deleteCount(); n != 0 {
				t.Errorf("a sweep whose listing failed deleted %d objects", n)
			}
			e.expect(v.all(), true, "an asset of a removed film, with the listing failing")
			if !strings.Contains(e.logged.String(), "the asset store has gone to lunch") {
				t.Errorf("the log does not say why nothing was removed:\n%s", e.logged)
			}
		})
	}
}

// A sweep that loses Postgres after it has listed the store removes nothing
// from it: it cannot tell what is current. (The listing comes before the read
// of what is current: an object put and committed between the two would
// otherwise be listed and not found current, and removed.) The sweep is
// held, and answered, in Postgres's absence: it returns, or waits for
// Postgres, which it is given back after the count of what it deleted.
func TestAnAssetSweepThatLosesPostgresAfterListingRemovesNothing(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			tg := tg.fresh(t) // Its own prefix: no subtest sees another's leftovers.
			e := newAssetEnv(t, tg)
			f := e.addFilm(e.lib, "f", "r1", streams("fp"))
			e.putVersion(f, "r1", streams("fp"))
			e.remove(f)
			proxy := testenv.NewDBProxy(t, ownDatabase(t))
			pool, err := dbtest.OpenDSN(context.Background(), proxy.DSN())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			spy := &spyStore{Store: e.st}
			spy.afterList = func() { proxy.Away() }
			e.cache.Put(tg.uri, spy)
			w := e.worker()
			w.Pool = pool
			result := make(chan error, 1)
			go func() { result <- w.Sweep(context.Background()) }()
			var sweepErr error
			returned := false
			select {
			case sweepErr = <-result:
				returned = true
			case <-time.After(5 * time.Second): // A sweep that waits for Postgres is let off here; a returned one needs no wait.
			}
			if n := spy.deleteCount(); n != 0 {
				t.Errorf("a sweep without Postgres deleted %d objects", n)
			}
			proxy.Back()
			if !returned {
				<-result
			}
			if returned && sweepErr == nil && !regexp.MustCompile(`level=(WARN|ERROR)`).MatchString(e.logged.String()) {
				t.Errorf("a sweep that could not reach Postgres neither failed nor logged why:\n%s", e.logged)
			}
		})
	}
}

// The number of Postgres queries of an asset sweep that read or lock the
// library does not grow with the number of objects in the store: ten films and
// sixty, with as many removed and changed, cost the same. What does grow is the
// one keyed question about each object before it is deleted (a scan's lock, an
// item's image, a source's row or jobs, a fonts job), which is not counted here
// (TestTheAssetSweepRereadsNoLibraryBeforeEachDelete bounds the reads that
// would grow too much). Counted at a proxy that sees every statement (the
// simple protocol sends each one's text).
func TestAnAssetSweepsPostgresQueriesDoNotGrowWithTheObjects(t *testing.T) {
	queries := func(films int) int64 {
		e := newAssetEnv(t, targets(t)[0])
		for i := range films {
			name := fmt.Sprintf("f%d", i)
			kept := e.addFilm(e.lib, name, "k1", streams("fp"))
			e.putVersion(kept, "k1", streams("fp"), fontSum(name))
			changed := e.addFilm(e.lib, name+"c", "c2", streams("fp"))
			e.putVersion(changed, "c1", streams("fp"), fontSum(name+"old"))
			e.putVersion(changed, "c2", streams("fp"))
			gone := e.addFilm(e.lib, name+"g", "g1", streams("fp"))
			e.putVersion(gone, "g1", streams("fp"), fontSum(name+"gone"))
			e.remove(gone)
		}
		proxy := testenv.NewDBProxy(t, ownDatabase(t))
		var count atomic.Int64
		proxy.OnStatement(func(sent []byte) bool {
			if len(sent) > 0 && sent[0] == 'Q' && !perObject(string(sent)) {
				count.Add(1)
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
		count.Store(0)
		before := len(keysUnder(t, e.st, ""))
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		queried := count.Load()
		// What the sweep must remove: per film, a removed one's 7 objects (+ its 2 fonts
		// less none shared) and a changed one's previous version's.
		if removed := before - len(keysUnder(t, e.st, "")); removed < 2*films*7 {
			t.Fatalf("the sweep removed %d of the %d objects that no version needs", removed, 2*films*7)
		}
		return queried
	}
	small, large := queries(5), queries(40)
	t.Logf("queries: %d for 5 films of each kind, %d for 40", small, large)
	if small == 0 {
		t.Fatal("the sweep asked Postgres nothing: the counter sees no statements")
	}
	if large > small+2 {
		t.Errorf("an asset sweep asked Postgres %d times for 40 films of each kind and %d for 5", large, small)
	}
}

// perObject is a statement of the asset sweep's question about one object
// before it deletes it.
func perObject(sql string) bool {
	for _, part := range []string{"pg_try_advisory_lock", "pg_advisory_unlock", "FROM items WHERE id = ", "FROM media_sources WHERE id = ",
		"FROM subtitle_jobs WHERE source_id = ", "FROM subtitle_jobs WHERE kind = 'fonts'"} {
		if strings.Contains(sql, part) {
			return true
		}
	}
	return false
}

// The asset sweep collects unreferenced cached stills and stills whose title
// has been hidden past the 30-day removal window; it keeps stills of live or
// recently hidden titles, stills still referenced by their enrichment row,
// and unknown files under metadata/.
func TestTheAssetSweepCollectsRetiredStillsAndKeepsLiveOnes(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			tg := tg.fresh(t)
			e := newAssetEnv(t, tg)
			insertStillItem := func(parent *string, hiddenDays int) string {
				e.t.Helper()
				id := uuid.NewString()
				var hidden any
				if hiddenDays > 0 {
					hidden = time.Now().Add(-time.Duration(hiddenDays) * 24 * time.Hour)
				}
				if parent == nil {
					e.exec(`INSERT INTO items (id, hidden_since) VALUES ($1, $2)`, id, hidden)
				} else {
					e.exec(`INSERT INTO items (id, parent_id, hidden_since) VALUES ($1, $2, $3)`, id, *parent, hidden)
				}
				return id
			}
			referenceStill := func(itemID, key string) {
				e.t.Helper()
				e.exec(`INSERT INTO title_enrichment
					(item_id, provider, still_location, still_key, still_version, still_sha256, still_at)
					VALUES ($1, 'tmdb', 'made', $2, 'sha', 'sha', now())`, itemID, key)
			}
			stillKey := func(itemID, sum string) string {
				return "metadata/stills/" + itemID + "/" + sum + ".png"
			}
			liveID := insertStillItem(nil, 0)
			liveKey := stillKey(liveID, strings.Repeat("a", 64))
			referenceStill(liveID, liveKey)
			hiddenOldID := insertStillItem(nil, 31)
			hiddenOldKey := stillKey(hiddenOldID, strings.Repeat("b", 64))
			referenceStill(hiddenOldID, hiddenOldKey)
			hiddenRecentID := insertStillItem(nil, 10)
			hiddenRecentKey := stillKey(hiddenRecentID, strings.Repeat("c", 64))
			referenceStill(hiddenRecentID, hiddenRecentKey)
			showID := insertStillItem(nil, 31)
			childID := insertStillItem(&showID, 0)
			parentHiddenKey := stillKey(childID, strings.Repeat("d", 64))
			referenceStill(childID, parentHiddenKey)
			orphanKey := stillKey(uuid.NewString(), strings.Repeat("e", 64))
			replacedOldKey := stillKey(uuid.NewString(), strings.Repeat("f", 64))
			replacedNewID := insertStillItem(nil, 0)
			replacedNewKey := stillKey(replacedNewID, strings.Repeat("0", 64))
			referenceStill(replacedNewID, replacedNewKey)
			otherKey := "metadata/notes/keep.txt"
			for _, key := range []string{liveKey, hiddenOldKey, hiddenRecentKey, parentHiddenKey, orphanKey, replacedOldKey, replacedNewKey, otherKey} {
				putSized(t, e.st, key, 16)
			}
			if err := e.sweep(); err != nil {
				t.Fatal(err)
			}
			e.expect([]string{liveKey, hiddenRecentKey, replacedNewKey, otherKey}, true, "a still a live or recent enrichment references, and an operator metadata file")
			e.expect([]string{hiddenOldKey, parentHiddenKey, orphanKey, replacedOldKey}, false, "a still of a removed title, an unreferenced still, or a replaced still")
			if !strings.Contains(e.logged.String(), "stills") {
				t.Errorf("the sweep log does not report stills:\n%s", e.logged)
			}
		})
	}
}

// Live stills are loaded into the sweep's keep set in one bulk query, so no
// live still is asked about or deleted per object and Postgres work does not
// grow with the number of live stills.
func TestTheAssetSweepKeepsLiveStillsWithoutPerStillQueries(t *testing.T) {
	keep := func(stills int) int64 {
		e := newAssetEnv(t, targets(t)[0])
		keys := make([]string, 0, stills)
		for index := range stills {
			id := uuid.NewString()
			e.exec(`INSERT INTO items (id) VALUES ($1)`, id)
			key := "metadata/stills/" + id + "/" + strings.Repeat(fmt.Sprintf("%x", index%16), 64) + ".png"
			e.exec(`INSERT INTO title_enrichment
				(item_id, provider, still_location, still_key, still_version, still_sha256, still_at)
				VALUES ($1, 'tmdb', 'made', $2, 'sha', 'sha', now())`, id, key)
			putSized(t, e.st, key, 10)
			keys = append(keys, key)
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
			t.Errorf("the sweep attempted to delete %d of the %d live stills", deletes, stills)
		}
		e.expect(keys, true, "a live still referenced by title_enrichment")
		return queries.Load()
	}
	small, large := keep(2), keep(20)
	t.Logf("asset sweep queries: %d for 2 live stills, %d for 20", small, large)
	if small == 0 {
		t.Fatal("the sweep asked Postgres nothing: the counter sees no statements")
	}
	if large != small {
		t.Errorf("asset sweep asked Postgres %d times for 20 live stills and %d for 2", large, small)
	}
}

type explainPlanNode struct {
	NodeType     string            `json:"Node Type"`
	RelationName string            `json:"Relation Name"`
	IndexName    string            `json:"Index Name"`
	Plans        []explainPlanNode `json:"Plans"`
}

func planHasNode(node explainPlanNode, relation, nodeType string) bool {
	if node.RelationName == relation && node.NodeType == nodeType {
		return true
	}
	for _, child := range node.Plans {
		if planHasNode(child, relation, nodeType) {
			return true
		}
	}
	return false
}

func planHasIndex(node explainPlanNode, relation, index string) bool {
	if node.RelationName == relation && node.IndexName == index {
		return true
	}
	for _, child := range node.Plans {
		if planHasIndex(child, relation, index) {
			return true
		}
	}
	return false
}

// The sweep's orphan re-check of a still uses title_enrichment's primary key,
// never a sequential scan of the enrichment table.
func TestTheAssetWantedStillQueryUsesThePrimaryKey(t *testing.T) {
	e := newAssetEnv(t, targets(t)[0])
	e.exec(`INSERT INTO items (id) SELECT gen_random_uuid() FROM generate_series(1, 1000)`)
	e.exec(`INSERT INTO title_enrichment
		(item_id, provider, still_location, still_key, still_version, still_sha256, still_at)
		SELECT id, 'tmdb', 'made', 'metadata/stills/' || id || '/' || repeat('a', 64) || '.png', 'sha', 'sha', now()
		FROM items`)
	e.exec(`ANALYZE title_enrichment`)
	var itemID, stillKey string
	if err := e.r.pool.QueryRow(context.Background(), `SELECT item_id::text, still_key FROM title_enrichment LIMIT 1`).Scan(&itemID, &stillKey); err != nil {
		t.Fatal(err)
	}
	var text string
	if err := e.r.pool.QueryRow(context.Background(), "EXPLAIN (FORMAT JSON) "+stillWantedSQL, stillKey, itemID).Scan(&text); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan explainPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(text), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("EXPLAIN output = %q, %v", text, err)
	}
	if planHasNode(plans[0].Plan, "title_enrichment", "Seq Scan") {
		t.Fatalf("the still orphan check sequentially scans title_enrichment: %s", text)
	}
	if !planHasIndex(plans[0].Plan, "title_enrichment", "title_enrichment_pkey") {
		t.Fatalf("the still orphan check does not use title_enrichment_pkey: %s", text)
	}
}

// Bitmap manifests (<idx>.bitmap.json) and window packs (<idx>.win.<w>.pack)
// are retained for current versions and active jobs, and swept when a film is
// removed or replaced by a new version.
func TestTheAssetSweepRetainsLiveBitmapAssetsAndRemovesStaleOnes(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			tg := tg.fresh(t)
			e := newAssetEnv(t, tg)

			putBitmap := func(id, etag string, st []media.Track) []string {
				src := media.Source{ID: id, ETag: etag, Streams: (media.Reading{Tracks: st}).Streams()}
				keys := []string{
					subtitles.BitmapManifestKey(src, 1),
					subtitles.BitmapWindowKey(src, 1, 0),
					subtitles.BitmapWindowKey(src, 1, 1),
					subtitles.BitmapWindowKey(src, 1, 12),
				}
				for _, k := range keys {
					putSized(t, e.st, k, 32)
				}
				return keys
			}

			kept := e.addFilm(e.lib, "kept-bm", "k1", streams("fp"))
			keptKeys := putBitmap(kept.id, "k1", streams("fp"))

			changed := e.addFilm(e.lib, "changed-bm", "c2", streams("fp"))
			oldKeys := putBitmap(changed.id, "c1", streams("fp"))
			newKeys := putBitmap(changed.id, "c2", streams("fp"))

			gone := e.addFilm(e.lib, "gone-bm", "g1", streams("fp"))
			goneKeys := putBitmap(gone.id, "g1", streams("fp"))
			e.remove(gone)

			// Active images job protects stale-version bitmap files until it completes.
			busy := e.addFilm(e.lib, "busy-bm", "b2", streams("fp"))
			busyOldKeys := putBitmap(busy.id, "b1", streams("fp"))
			e.exec(`INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at, attempts)
				VALUES ($1, 'images', $2, $2, 0, 'running', 'w', now() + interval '1 hour', 1)`,
				subtitles.ImagesKey(media.Source{ID: busy.id, ETag: "b1"}), busy.id)

			if err := e.sweep(); err != nil {
				t.Fatal(err)
			}
			e.expect(keptKeys, true, "bitmap assets of a live film")
			e.expect(newKeys, true, "bitmap assets of a replaced film's current version")
			e.expect(busyOldKeys, true, "bitmap assets protected by a running job")
			e.expect(oldKeys, false, "bitmap assets of a replaced film's old version")
			e.expect(goneKeys, false, "bitmap assets of a removed film")

			e.exec("UPDATE subtitle_jobs SET state = 'done', ended_at = now()")
			if err := e.sweep(); err != nil {
				t.Fatal(err)
			}
			e.expect(busyOldKeys, false, "stale bitmap assets after the job ended")
			e.expect(keptKeys, true, "live bitmap assets after second sweep")
		})
	}
}
