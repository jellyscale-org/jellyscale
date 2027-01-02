//go:build integration

package main_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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

// The configuration names the films locations whose films are to have chapter
// pictures: the api role tells an app that theirs are still to come, and a
// worker makes them.
func TestAWorkerMakesTheChapterPicturesTheAPISaysAreToCome(t *testing.T) {
	db := servertest.NewDatabase(t)
	env := servertest.Env(db.Password)
	// The api role brings the database to the current migrations.
	servertest.StartServing(t, db)

	films := t.TempDir()
	chapters := filepath.Join(t.TempDir(), "chapters.txt")
	if err := os.WriteFile(chapters, []byte(";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1\nSTART=0\nEND=2\n[CHAPTER]\nTIMEBASE=1/1\nSTART=2\nEND=4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(films, "Lantern Harbor (2024)")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=4",
		"-i", chapters, "-map_metadata", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		filepath.Join(folder, "Lantern Harbor (2024).mkv")).CombinedOutput(); err != nil {
		t.Fatalf("make the film: %v: %s", err, out)
	}
	config := servertest.ConfigFile(t, append(servertest.Settings(t, db, "127.0.0.1:0"),
		"location.films.kind = disk", "location.films.path = "+films, "location.films.watch = off",
		"location.made.kind = disk", "location.made.path = "+t.TempDir(), "made.location = made",
		"scan.interval = off"))
	rows := func(sql string) func() bool {
		return func() bool { return servertest.CountRows(t, db.Name, sql) == 1 }
	}

	worker := servertest.Start(t, env, "worker", "--config", config)
	worker.Await(t, "the scan at start", regexp.MustCompile(`(?m)^Scan \S+ finished: `))
	servertest.WaitUntil(t, "a reading of the film", rows("SELECT count(*) FROM checked_sources WHERE reading_state = 'read'"))
	worker.Terminate()
	worker.ExitCode(t)
	// Forget what the first worker queued and that it looked, so that the next
	// one queues as it starts.
	for _, table := range []string{"subtitle_jobs WHERE kind = 'chapters'", "chapter_images", "sweeps WHERE name = 'chapters'"} {
		servertest.RunSQL(t, db.Name, "DELETE FROM "+table)
	}

	api := servertest.Start(t, append(env, "JELLYSCALE_IDENTITY_CLIENT_SECRET=test-client-secret",
		"JELLYSCALE_IDENTITY_SEAL_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), "api", "--config", config)
	base := "http://" + api.Await(t, "the listening line", servertest.ListenedLine)[1]
	api.Await(t, "api ready", regexp.MustCompile(`(?m)^Ready: jellyscale api`))
	_, _, token := seedSignedInDevice(t, db)
	conn := servertest.Connect(t, db.Name)
	defer conn.Close(context.Background())
	var title string
	if err := conn.QueryRow(context.Background(), "SELECT item_id::text FROM media_sources").Scan(&title); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodGet, base+"/api/v1/titles/"+title, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	answer, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	body, err := io.ReadAll(answer.Body)
	if err != nil || strings.Count(string(body), `"pictureState":"waiting"`) != 2 {
		t.Errorf("title details before a worker made pictures: %v %s, want two chapters waiting", err, body)
	}

	servertest.Start(t, env, "worker", "--config", config)
	servertest.WaitUntil(t, "a picture of each chapter", rows(
		"SELECT count(*) FROM chapter_images WHERE state = 'done' AND cardinality(keys) = 2 AND '' <> ALL(keys)"))
}
