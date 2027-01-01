//go:build integration

package contract_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/contract"
	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

// chapterEnv is the match env with a stream server beside it, which sends
// pictures from its made location.
type chapterEnv struct {
	*matchTestEnv
	made   store.Store
	stream *httptest.Server
	viewer matchTestDevice
}

// newChapterEnv is a server whose films locations named in makes are to have
// chapter pictures.
func newChapterEnv(t *testing.T, wrap func(store.Store) store.Store, makes ...string) chapterEnv {
	t.Helper()
	env := newMatchTestEnv(t, nil, func(deps *contract.Dependencies) { deps.ChapterLocations = makes })
	made := store.Store(store.NewPosix(t.TempDir()))
	sent := made
	if wrap != nil {
		sent = wrap(made)
	}
	// A long wait only bounds a hang: no request here is to be turned away.
	handler, err := contract.New(&contract.Dependencies{DB: env.pool, Role: "stream", Made: "made",
		Stores: map[string]store.Store{"made": sent}, Posters: contract.NewPosterLimits(0, time.Minute), SendProgress: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	handler.Ready()
	stream := httptest.NewServer(handler)
	t.Cleanup(stream.Close)
	return chapterEnv{matchTestEnv: env, made: made, stream: stream, viewer: env.newDevice("viewer", true, false)}
}

func (env chapterEnv) exec(sql string, args ...any) {
	env.t.Helper()
	if _, err := env.pool.Exec(context.Background(), sql, args...); err != nil {
		env.t.Fatal(err)
	}
}

func (env chapterEnv) text(sql string, args ...any) string {
	env.t.Helper()
	var value string
	if err := env.pool.QueryRow(context.Background(), sql, args...).Scan(&value); err != nil {
		env.t.Fatal(err)
	}
	return value
}

// film seeds a film whose file holds chapters starting at starts, in that order.
func (env chapterEnv) film(name string, starts ...int) (titleID, sourceID string) {
	env.t.Helper()
	titleID = seedFilm(env.t, env.pool, name, 2001, name+".mkv", 100_000, nil, nil)
	sourceID = env.text("SELECT id::text FROM media_sources WHERE item_id = $1", titleID)
	env.chapters(sourceID, starts...)
	return titleID, sourceID
}

func (env chapterEnv) chapters(sourceID string, starts ...int) {
	env.t.Helper()
	var list []string
	for _, start := range starts {
		list = append(list, fmt.Sprintf(`{"startMs": %d, "name": null}`, start))
	}
	env.exec("UPDATE readings SET chapters = $2 WHERE media_source_id = $1", sourceID, "["+strings.Join(list, ",")+"]")
}

// pictures stores a picture for each chapter with content and records them as
// the job does; "" is a chapter without one.
func (env chapterEnv) pictures(sourceID, state string, content ...string) {
	env.t.Helper()
	etag := env.text("SELECT object_etag FROM media_sources WHERE id = $1", sourceID)
	dir := library.ChapterDir(sourceID, etag)
	keys := make([]string, len(content))
	for n, picture := range content {
		if picture == "" {
			continue
		}
		keys[n] = library.ChapterKey(dir, n, []byte(picture))
		if err := env.made.Put(context.Background(), keys[n], strings.NewReader(picture)); err != nil {
			env.t.Fatal(err)
		}
	}
	env.exec("INSERT INTO chapter_images (source_id, etag, state, attempts, keys) VALUES ($1, $2, $3, 1, $4)", sourceID, etag, state, keys)
}

type chapterLink struct {
	StartMs      int64   `json:"startMs"`
	PictureState string  `json:"pictureState"`
	Picture      *string `json:"picture"`
}

// details are the chapters of the title's only version.
func (env chapterEnv) details(titleID string) []chapterLink {
	env.t.Helper()
	resp := env.get("/api/v1/titles/"+titleID, &env.viewer, "")
	defer resp.Body.Close()
	var answer struct {
		Versions []struct {
			Chapters []chapterLink `json:"chapters"`
		} `json:"versions"`
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(body, &answer) != nil || len(answer.Versions) != 1 {
		env.t.Fatalf("title details of %s: %d %s", titleID, resp.StatusCode, body)
	}
	return answer.Versions[0].Chapters
}

// link is the address of the picture of the title's nth chapter, as listed.
func (env chapterEnv) link(titleID string, n int) string {
	env.t.Helper()
	picture := env.details(titleID)[n].Picture
	if picture == nil {
		env.t.Fatalf("chapter %d of %s has no picture address", n, titleID)
	}
	return *picture
}

// says is each chapter as "start state", with the picture its link loads.
func (env chapterEnv) says(titleID string) string {
	env.t.Helper()
	var said []string
	for _, chapter := range env.details(titleID) {
		line := fmt.Sprintf("%d %s", chapter.StartMs, chapter.PictureState)
		if chapter.Picture != nil {
			status, body, _ := env.fetch(*chapter.Picture)
			if status != http.StatusOK {
				env.t.Errorf("the link of the chapter at %d answered %d %s", chapter.StartMs, status, body)
			}
			line += " " + body
		}
		said = append(said, line)
	}
	return strings.Join(said, ", ")
}

// fetch asks the stream server for a link, with no sign-in.
func (env chapterEnv) fetch(link string) (int, string, http.Header) {
	resp, err := env.client.Get(env.stream.URL + link)
	if err != nil {
		env.t.Error(err)
		return 0, "", nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header
}

func TestTitleDetailsSayWhichChaptersHaveAPicture(t *testing.T) {
	env := newChapterEnv(t, nil)

	// The file lists its chapters out of time order: each picture stays with its own.
	titleID, sourceID := env.film("Harbor", 60000, 2000, 30000)
	if got, want := env.says(titleID), "2000 none, 30000 none, 60000 none"; got != want {
		t.Errorf("before any picture: %q, want %q", got, want)
	}
	// The job is still at work: a picture is served as soon as it is recorded.
	env.pictures(sourceID, "making", "at sixty", "", "at thirty")
	if got, want := env.says(titleID), "2000 none, 30000 ready at thirty, 60000 ready at sixty"; got != want {
		t.Errorf("with two pictures made: %q, want %q", got, want)
	}

	link := env.link(titleID, 1)
	status, _, header := env.fetch(link)
	prefix := "/api/stream/v1/pictures/" + titleID + "/chapter/"
	if status != http.StatusOK || !strings.HasPrefix(link, prefix) || len(link) != len(prefix)+43 ||
		header.Get("Content-Type") != "image/jpeg" || header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("%s answered %d with %v, want a JPEG kept for good at a 43-character address under %s", link, status, header, prefix)
	}

	// Pictures made from another copy of the same content count.
	copied, first := env.film("Lantern", 1000)
	// Copies share a reading by what they hold.
	env.exec("UPDATE readings SET content_identity = 'same' WHERE media_source_id = $1", first)
	env.exec("UPDATE media_sources SET content_identity = 'same' WHERE id = $1", first)
	second := env.text(`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, size, content_identity, read_key, state, reading_id)
		SELECT gen_random_uuid(), item_id, location, 'copy.mkv', 'etag-copy', 'etag-copy', 'etag-copy', size, content_identity, 'rk-copy', state, reading_id
		FROM media_sources WHERE id = $1 RETURNING id::text`, first)
	env.pictures(second, "done", "from the copy")
	if got, want := env.says(copied), "1000 ready from the copy"; got != want {
		t.Errorf("pictures of a copy: %q, want %q", got, want)
	}
}

// An app is told which chapters may still get a picture, so it knows whether to
// ask again.
func TestTitleDetailsSayWhichChapterPicturesAreStillToCome(t *testing.T) {
	env := newChapterEnv(t, nil, "films")
	titleID, sourceID := env.film("Harbor", 1000, 2000, 3000)
	want := func(when, titleID, states string) {
		t.Helper()
		if got := env.says(titleID); got != states {
			t.Errorf("%s: %q, want %q", when, got, states)
		}
	}
	want("before the job", titleID, "1000 waiting, 2000 waiting, 3000 waiting")

	// The second chapter was handled and got none; the third is not reached yet.
	env.pictures(sourceID, "making", "one", "")
	want("while the job works", titleID, "1000 ready one, 2000 none, 3000 waiting")

	env.exec("UPDATE chapter_images SET state = 'done' WHERE source_id = $1", sourceID)
	want("once the job is done", titleID, "1000 ready one, 2000 none, 3000 none")

	// A replaced file's record says nothing of the new one.
	env.exec("UPDATE media_sources SET object_etag = 'etag-2', checked_token = 'etag-2', seen_token = 'etag-2' WHERE id = $1", sourceID)
	env.exec("UPDATE readings SET token = 'etag-2' WHERE media_source_id = $1", sourceID)
	want("a replaced file", titleID, "1000 waiting, 2000 waiting, 3000 waiting")

	elsewhere, other := env.film("Lantern", 1000)
	env.exec("UPDATE media_sources SET location = 'cloud' WHERE id = $1", other)
	want("a location that makes none", elsewhere, "1000 none")

	// Dolby Vision with no standard base picture never gets one.
	vision, its := env.film("Prism", 1000)
	env.exec(`UPDATE readings SET tracks = jsonb_set(tracks, '{picture}',
		'{"codec":"hevc","width":3840,"height":2160,"dolbyVision":{"profile":5,"compatibility":0}}') WHERE media_source_id = $1`, its)
	want("Dolby Vision with no standard base picture", vision, "1000 none")
}

func TestAChapterPictureIsRefusedOnceItIsNotTheTitles(t *testing.T) {
	env := newChapterEnv(t, nil)
	refused := func(what, link string) {
		t.Helper()
		status, body, _ := env.fetch(link)
		if status != http.StatusNotFound || !strings.Contains(body, "picture-not-found") {
			t.Errorf("%s: %s answered %d %s, want picture-not-found", what, link, status, body)
		}
	}
	served := func(what, link, content string) {
		t.Helper()
		if status, body, _ := env.fetch(link); status != http.StatusOK || body != content {
			t.Errorf("%s: %s answered %d %s, want %q", what, link, status, body, content)
		}
	}

	titleID, sourceID := env.film("Harbor", 1000)
	env.pictures(sourceID, "done", "harbor")
	otherID, otherSource := env.film("Lantern", 1000)
	env.pictures(otherSource, "done", "lantern")
	link := env.link(titleID, 0)
	digest := link[strings.LastIndex(link, "/")+1:]

	refused("another title's picture", "/api/stream/v1/pictures/"+otherID+"/chapter/"+digest)
	refused("a digest no picture has", "/api/stream/v1/pictures/"+titleID+"/chapter/"+strings.Repeat("A", 43))
	refused("a poster's address", "/api/stream/v1/pictures/"+titleID+"/poster/"+digest)

	// A title joined into another reads as that one.
	joined := env.text(`INSERT INTO items (id, kind, name, merged_into) VALUES (gen_random_uuid(), 'film', 'Old', $1) RETURNING id::text`, titleID)
	served("a joined title's id", "/api/stream/v1/pictures/"+joined+"/chapter/"+digest, "harbor")

	env.exec("UPDATE items SET hidden_since = now() WHERE id = $1", titleID)
	refused("a hidden title", link)
	env.exec("UPDATE items SET hidden_since = NULL WHERE id = $1", titleID)
	served("the title back", link, "harbor")

	// The file is replaced, and read again before new pictures are made.
	env.exec("UPDATE media_sources SET object_etag = 'etag-2', checked_token = 'etag-2', seen_token = 'etag-2' WHERE id = $1", sourceID)
	env.exec("UPDATE readings SET token = 'etag-2' WHERE media_source_id = $1", sourceID)
	refused("a replaced file", link)
	if got, want := env.says(titleID), "1000 none"; got != want {
		t.Errorf("a replaced file: %q, want %q", got, want)
	}

	// An episode's are read with its season and show.
	showID := seedShow(t, env.pool, "Tide", 2003, "tide.mkv", nil, nil)
	episodeID := env.text(`SELECT e.id::text FROM items e JOIN items s ON s.id = e.parent_id WHERE s.parent_id = $1`, showID)
	episodeSource := env.text("SELECT id::text FROM media_sources WHERE item_id = $1", episodeID)
	env.exec(`WITH reading AS (INSERT INTO readings (id, kind, state, token, length_ms, tracks, chapters, media_source_id)
			VALUES (gen_random_uuid(), 'video', 'read', 'etag-ep', 100000, '{"video":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[]}', '[{"startMs":5000,"name":null}]', $1) RETURNING id)
		UPDATE media_sources SET reading_id = reading.id, checked_token = 'etag-ep' FROM reading WHERE media_sources.id = $1`, episodeSource)
	env.pictures(episodeSource, "done", "tide")
	if got, want := env.says(episodeID), "5000 ready tide"; got != want {
		t.Errorf("an episode: %q, want %q", got, want)
	}
	episodeLink := env.link(episodeID, 0)
	env.exec("UPDATE items SET hidden_since = now() WHERE id = $1", showID)
	refused("an episode of a hidden show", episodeLink)
}

// gatedStore holds every Open until opened is closed, and says that it began.
type gatedStore struct {
	store.Store
	began  chan struct{}
	opened chan struct{}
}

func (gate gatedStore) Open(ctx context.Context, key string, offset int64, version string) (io.ReadCloser, store.Object, error) {
	gate.began <- struct{}{}
	select {
	case <-gate.opened:
	case <-ctx.Done():
		return nil, store.Object{}, ctx.Err()
	}
	return gate.Store.Open(ctx, key, offset, version)
}

// An app asks for all of a title's chapter pictures as the film loads: more at
// once than a replica reads at once, and each is answered.
func TestAllOfATitlesChapterPicturesCanBeAskedForAtOnce(t *testing.T) {
	const chapters, reads = 40, 32 // A replica opens 32 pictures at once.
	gate := gatedStore{began: make(chan struct{}, 2*chapters), opened: make(chan struct{})}
	env := newChapterEnv(t, func(made store.Store) store.Store {
		gate.Store = made
		return gate
	})
	starts, content := make([]int, chapters), make([]string, chapters)
	for n := range chapters {
		starts[n], content[n] = 1000*n, fmt.Sprintf("picture %d", n)
	}
	titleID, sourceID := env.film("Harbor", starts...)
	env.pictures(sourceID, "done", content...)
	links := make([]string, chapters)
	for n := range links {
		links[n] = env.link(titleID, n)
	}

	var wait sync.WaitGroup
	for n, link := range links {
		wait.Go(func() {
			if status, body, _ := env.fetch(link); status != http.StatusOK || body != content[n] {
				t.Errorf("chapter %d answered %d %s", n, status, body)
			}
		})
	}
	// Every read slot is taken, so the rest are waiting their turn.
	hang := time.After(30 * time.Second)
	for range reads {
		select {
		case <-gate.began:
		case <-hang:
			t.Fatal("the reads never filled")
		}
	}
	close(gate.opened)
	wait.Wait()
}
