//go:build integration

package main_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/testenv/servertest"
)

// The stream role sends a chapter's picture from the location the configuration
// names for what the server makes, to anyone with its address.
func TestStreamSendsAChapterPictureFromTheMadeLocation(t *testing.T) {
	db := servertest.NewDatabase(t)
	// The api role brings the database to the current migrations.
	servertest.StartServing(t, db)
	made := t.TempDir()

	const title, source, content = "10000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000001", "a chapter's picture"
	key := library.ChapterKey(library.ChapterDir(source, "etag"), 0, []byte(content))
	file := filepath.Join(made, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	servertest.RunSQL(t, db.Name, `INSERT INTO items (id, kind, name) VALUES ($1, 'film', 'Harbor')`, title)
	servertest.RunSQL(t, db.Name, `INSERT INTO readings (id, kind, state, token, tracks, chapters, media_source_id)
		VALUES ($1, 'video', 'read', 'etag', '{"tracks":[]}', '[{"startMs":0,"name":null}]', $1)`, source)
	servertest.RunSQL(t, db.Name, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, size, content_identity, read_key, state, reading_id)
		VALUES ($1, $2, 'films', 'harbor.mkv', 'etag', 'etag', 'etag', 1, '', 'rk', 'present', $1)`, source, title)
	servertest.RunSQL(t, db.Name, `INSERT INTO chapter_images (source_id, etag, state, attempts, keys) VALUES ($1, 'etag', 'done', 1, $2)`, source, []string{key})

	config := servertest.ConfigFile(t, append(servertest.Settings(t, db, "127.0.0.1:0"),
		"location.films.kind = disk", "location.films.path = "+t.TempDir(),
		"location.made.kind = disk", "location.made.path = "+made, "made.location = made"))
	stream := servertest.Start(t, servertest.Env(db.Password), "stream", "--config", config)
	address := stream.Await(t, "the listening line", servertest.ListenedLine)[1]
	stream.Await(t, "the stream ready line", servertest.Text("Ready: jellyscale stream."))

	digest := collection.PictureFile{Key: key, Version: library.ChapterDigest(key)}.Digest()
	answer := servertest.Get(t, "http://"+address, "/api/stream/v1/pictures/"+title+"/chapter/"+digest)
	if answer.Status != http.StatusOK || string(answer.Body) != content {
		t.Errorf("the link answered %d %q, want %q", answer.Status, answer.Body, content)
	}
}
