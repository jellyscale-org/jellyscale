//go:build integration

package collection_test

// A file renamed to a disc image's name while a check or a first read of it is
// under way. The attempt is held at its first request of the store, the rename
// is scanned, and only then is the attempt let go: what it would commit late
// must change nothing.

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// frozenFile is a file as it was when it was frozen, and the attempt holding it.
type frozenFile struct {
	object  store.Object
	body    []byte
	missing bool
	entered chan struct{}
	letGo   chan struct{}
	enter   sync.Once
	leave   sync.Once
}

// heldFiles holds the first request of the store about the frozen file until it
// is let go, and then answers about it as it was, whatever has become of it
// since: the attempt it holds goes on as if nothing had happened.
type heldFiles struct {
	collection.Files
	mutex  sync.Mutex
	frozen *frozenFile
}

func (files *heldFiles) freeze(t *testing.T, key string) *frozenFile {
	t.Helper()
	ctx := context.Background()
	object, err := files.Files.Stat(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	body, err := files.Files.ReadRange(ctx, key, 0, object.Size, object.ETag)
	if err != nil {
		t.Fatal(err)
	}
	frozen := &frozenFile{object: object, body: body, entered: make(chan struct{}), letGo: make(chan struct{})}
	files.mutex.Lock()
	files.frozen = frozen
	files.mutex.Unlock()
	t.Cleanup(frozen.release)
	return frozen
}

func (frozen *frozenFile) release() { frozen.leave.Do(func() { close(frozen.letGo) }) }

// holds waits while the frozen file's attempt is held, and returns it when key
// is the frozen file.
func (files *heldFiles) holds(key string) *frozenFile {
	files.mutex.Lock()
	frozen := files.frozen
	files.mutex.Unlock()
	if frozen == nil || frozen.object.Key != key {
		return nil
	}
	frozen.enter.Do(func() { close(frozen.entered) })
	<-frozen.letGo
	return frozen
}

func (files *heldFiles) Stat(ctx context.Context, key string) (store.Object, error) {
	if frozen := files.holds(key); frozen != nil {
		if frozen.missing {
			return store.Object{}, store.ErrNotFound
		}
		return frozen.object, nil
	}
	return files.Files.Stat(ctx, key)
}

func (files *heldFiles) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	frozen := files.holds(key)
	if frozen == nil {
		return files.Files.ReadRange(ctx, key, from, length, version)
	}
	if version != "" && version != frozen.object.ETag {
		return nil, store.ErrChanged
	}
	if from < 0 || length < 0 || from+length > int64(len(frozen.body)) {
		return nil, store.ErrInterrupted
	}
	return bytes.Clone(frozen.body[from : from+length]), nil
}

func (files *heldFiles) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	frozen := files.holds(key)
	if frozen == nil {
		return files.Files.Open(ctx, key, from, version)
	}
	if version != "" && version != frozen.object.ETag {
		return nil, store.Object{}, store.ErrChanged
	}
	return io.NopCloser(bytes.NewReader(frozen.body[min(from, int64(len(frozen.body))):])), frozen.object, nil
}

// racingServer is a scanner, and a reader whose requests of the store can be
// held, working on one disk location in this process.
type racingServer struct {
	deploy *rig
	files  *heldFiles
	folder string
	// request asks for a scan and returns what waits until it has finished.
	request func() (finished func())
}

// scans has a scan listing the files, and waits for it.
func (server *racingServer) scans() { server.request()() }

// racingPool is a pool on the deployment's database whose sessions carry a name
// in pg_stat_activity, so that a check can ask about the one it means.
func racingPool(t *testing.T, deploy *rig, application string) *pgxpool.Pool {
	t.Helper()
	settings, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	settings.ConnConfig.Database = deploy.db.Name
	settings.ConnConfig.RuntimeParams["application_name"] = application
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// startRacing starts them on a deployment's disk locations: the reader's
// requests of the one called held can be held, those of the others can't.
func startRacing(t *testing.T, deploy *rig, held string, others ...string) *racingServer {
	t.Helper()
	deploy.migrate()
	scanning, reading := racingPool(t, deploy, "racing-scanner"), racingPool(t, deploy, "racing-reader")
	pool := scanning
	agree := func(context.Context, pgx.Tx) (bool, error) { return false, nil }
	folder := deploy.places[held].folder
	files := &heldFiles{Files: store.NewPosix(folder)}
	scanned := []collection.Location{{Name: held, Files: store.NewPosix(folder)}}
	read := []collection.Location{{Name: held, Files: files}}
	for _, name := range others {
		scanned = append(scanned, collection.Location{Name: name, Files: store.NewPosix(deploy.places[name].folder)})
		read = append(read, collection.Location{Name: name, Files: store.NewPosix(deploy.places[name].folder)})
	}
	scanner := &collection.Scanner{Pool: scanning, Locations: scanned, Worker: "racing-scanner", Out: io.Discard, Disagree: agree}
	reader := &collection.Reader{Pool: reading, Locations: read, Worker: "racing-reader", Disagree: agree}
	ctx, stop := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { scanner.Run(ctx) })
	running.Go(func() { reader.Run(ctx) })
	t.Cleanup(func() { stop(); running.Wait() })
	server := &racingServer{deploy: deploy, files: files, folder: folder}
	server.request = func() func() {
		finished := "SELECT count(*) FROM scans WHERE state = 'finished'"
		before := deploy.number(finished)
		if _, err := collection.Request(ctx, pool, nil); err != nil {
			t.Fatal(err)
		}
		return func() {
			eventually(t, "a finished scan", func() (bool, string) { return deploy.number(finished) > before, "none" })
		}
	}
	return server
}

// awaitHeld waits until the frozen file's attempt has asked the store and is held.
func awaitHeld(t *testing.T, frozen *frozenFile) {
	t.Helper()
	select {
	case <-frozen.entered:
	case <-time.After(readBound):
		t.Fatalf("no attempt at the file within %v", readBound)
	}
}

// renamedWhileHeld has an attempt at film held, renames the file to a disc
// image's name, has it scanned, and lets the attempt go. It returns what is
// stored of the file then.
func (server *racingServer) renamedWhileHeld(t *testing.T, frozen *frozenFile, from, to string) stored {
	t.Helper()
	awaitHeld(t, frozen)
	if err := os.Rename(filepath.Join(server.folder, from), filepath.Join(server.folder, to)); err != nil {
		t.Fatal(err)
	}
	server.scans()
	if disc := server.deploy.awaitReading("films", to); disc.State != "unsupported" {
		t.Fatalf("the scan left the renamed file %q; want unsupported", disc.State)
	}
	frozen.release()
	server.deploy.awaitNumber("end of the held attempt", 0, liveClaims)
	found, _ := server.deploy.storedNow("films", to)
	return found
}

func TestACheckHeldWhileItsFileBecomesADiscImageCommitsNothingLate(t *testing.T) {
	for _, extension := range []string{".mkv", ".mp4"} {
		t.Run(extension, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			server := startRacing(t, deploy, "films")
			plain, disc := "Held check (2001)"+extension, "Held check (2001).iso"
			deploy.put("films", plain, smallFilm(t, extension, "red"))
			server.scans()
			deploy.awaitRead("films", plain)

			frozen := server.files.freeze(t, plain)
			deploy.uncheck("media_sources")
			found := server.renamedWhileHeld(t, frozen, plain, disc)
			if !found.Checked || found.State != "unsupported" || !holdsNoFacts(found) {
				t.Errorf("after the late check: checked %v, %q, container %q; want checked, unsupported, no facts",
					found.Checked, found.State, found.Container)
			}
		})
	}
}

func TestAFirstReadHeldWhileItsFileBecomesADiscImageCommitsNothingLate(t *testing.T) {
	for _, extension := range []string{".ts", ".mkv"} {
		t.Run(extension, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			server := startRacing(t, deploy, "films")
			plain, disc := "Held read (2001)"+extension, "Held read (2001).iso"
			deploy.put("films", plain, smallFilm(t, extension, "blue"))
			frozen := server.files.freeze(t, plain)
			server.scans()

			found := server.renamedWhileHeld(t, frozen, plain, disc)
			if !found.Checked || found.State != "unsupported" || !holdsNoFacts(found) {
				t.Errorf("after the late first read: checked %v, %q, container %q; want checked, unsupported, no facts",
					found.Checked, found.State, found.Container)
			}
			if read := deploy.number("SELECT count(*) FROM readings WHERE state = 'read'"); read != 0 {
				t.Errorf("%d readings hold what the late first read found; want none", read)
			}
		})
	}
}

func TestACheckHeldWhileAScanMovesOrHidesItsFileQueuesNoScan(t *testing.T) {
	rows := []struct {
		name string
		act  func(t *testing.T, server *racingServer, plain, moved string)
		want string
	}{
		{"moved with identical version", func(t *testing.T, server *racingServer, plain, moved string) {
			if err := os.Rename(filepath.Join(server.folder, plain), filepath.Join(server.folder, moved)); err != nil {
				t.Fatal(err)
			}
		}, "present"},
		{"hidden by the scan", func(t *testing.T, server *racingServer, plain, _ string) {
			if err := os.Remove(filepath.Join(server.folder, plain)); err != nil {
				t.Fatal(err)
			}
		}, "hidden"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			server := startRacing(t, deploy, "films")
			const (
				plain = "Held move (2001).mkv"
				other = "Held keep (2001).mkv"
				moved = "Moved (2001).mkv"
			)
			deploy.put("films", plain, smallFilm(t, ".mkv", "red"))
			deploy.put("films", other, smallFilm(t, ".mkv", "blue"))
			server.scans()
			deploy.awaitRead("films", plain)
			deploy.awaitRead("films", other)

			frozen := server.files.freeze(t, plain)
			frozen.missing = true
			deploy.uncheck("media_sources")
			awaitHeld(t, frozen)
			row.act(t, server, plain, moved)
			server.scans()
			frozen.release()
			deploy.awaitNumber("end of the held check", 0, liveClaims)

			if got := deploy.number("SELECT count(*) FROM media_sources WHERE missing"); got != 0 {
				t.Errorf("%d rows marked missing after late check; want 0", got)
			}
			if got := deploy.number("SELECT count(*) FROM scans WHERE state = 'waiting'"); got != 0 {
				t.Errorf("%d waiting scans queued after late check; want 0", got)
			}
			if got := deploy.number("SELECT count(*) FROM media_sources WHERE state = $1 AND store_key <> $2", row.want, other); got != 1 {
				t.Errorf("want 1 %s row for the changed film, got %d", row.want, got)
			}
		})
	}
}
