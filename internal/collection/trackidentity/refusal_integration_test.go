//go:build integration

// Package trackidentity_test checks that a track identity names one track of one
// version or is refused with a reason. It is a package of its own because it
// names calls the design implies and nothing has yet:
//
//	collection.Versions(ctx, pool, titleID) ([]collection.Version, error): the
//	  versions of the title's checked copies; Version.Tracks[i] has ID and Language
//	collection.LookUpTrack(ctx, pool, titleID, trackID) (collection.Track, error)
//	collection.ErrTrackGone and collection.ErrBeingChecked
//	collection.Uncheck(ctx, pool, mediaSourceID, pinnedToken) error: what a read
//	  pinned to a token calls when it fails because the file changed
//	library.ErrUnchecked: what every call of library.Sources answers for an
//	  unchecked copy
//
// The names may change with the build; what each check asserts may not.
package trackidentity_test

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

const waitBound = 90 * time.Second // Only ends a wait that never comes.

type deployment struct {
	t               *testing.T
	pool            *pgxpool.Pool
	env             []string
	config, film    string
	titleID, copyID string
}

// start runs a worker over one film in one disk location, with settings added
// to its environment.
func start(t *testing.T, settings ...string) *deployment {
	t.Helper()
	database := servertest.NewDatabase(t)
	folder := t.TempDir()
	lines := append(servertest.Settings(t, database, "127.0.0.1:0"),
		"location.films.kind = disk", "location.films.path = "+folder,
		"location.made.kind = disk", "location.made.path = "+t.TempDir(), "made.location = made")
	deploy := &deployment{t: t, env: servertest.Env(database.Password), config: servertest.ConfigFile(t, lines),
		film: filepath.Join(folder, "Identified (2001).mkv")}
	deploy.write("red", "eng")
	api, _ := servertest.Serve(t, deploy.env, deploy.config)
	api.Kill()
	environment := deploy.env
	for _, setting := range settings {
		name, value, _ := strings.Cut(setting, "=")
		environment = servertest.WithEnv(t, environment, name, value)
	}
	worker := servertest.Start(t, environment, "worker", "--config", deploy.config)
	worker.Await(t, "the ready line", servertest.Text("Ready: jellyscale worker."))

	host, port := servertest.PostgresAddress(t)
	address := url.URL{Scheme: "postgres", User: url.UserPassword(database.User, database.Password),
		Host: net.JoinHostPort(host, strconv.Itoa(int(port))), Path: database.Name, RawQuery: "sslmode=disable"}
	pool, err := pgxpool.New(context.Background(), address.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	deploy.pool = pool
	deploy.await("the film listed", func() bool {
		return pool.QueryRow(context.Background(), "SELECT item_id::text, id::text FROM media_sources").Scan(&deploy.titleID, &deploy.copyID) == nil
	})
	return deploy
}

func (deploy *deployment) write(color, language string) {
	deploy.t.Helper()
	output, err := testenv.Command(deploy.t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "color=c="+color+":size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:0", "language="+language, "-f", "matroska", deploy.film).CombinedOutput()
	if err != nil {
		deploy.t.Fatalf("ffmpeg: %v: %s", err, output)
	}
}

func (deploy *deployment) scan() {
	deploy.t.Helper()
	process := servertest.Start(deploy.t, deploy.env, "scan", "request", "--config", deploy.config)
	if code := process.ExitCode(deploy.t); code != 0 {
		deploy.t.Fatalf("scan request exited %d:\n%s", code, process.Out().String())
	}
}

func (deploy *deployment) await(what string, done func() bool) {
	deploy.t.Helper()
	deadline := time.Now().Add(waitBound)
	for !done() {
		if time.Now().After(deadline) {
			deploy.t.Fatalf("no %s within %v", what, waitBound)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// soundTrack waits for a version with the language and returns its identity.
func (deploy *deployment) soundTrack(language string) (id string) {
	deploy.t.Helper()
	deploy.await("a version with a "+language+" track", func() bool {
		versions, err := collection.Versions(context.Background(), deploy.pool, deploy.titleID)
		if err != nil {
			deploy.t.Fatal(err)
		}
		for _, version := range versions {
			for _, track := range version.Tracks {
				if track.Language == language {
					id = track.ID
				}
			}
		}
		return id != ""
	})
	return id
}

func (deploy *deployment) lookUp(trackID string) (collection.Track, error) {
	return collection.LookUpTrack(context.Background(), deploy.pool, deploy.titleID, trackID)
}

func (deploy *deployment) token() (token string) {
	deploy.t.Helper()
	if err := deploy.pool.QueryRow(context.Background(), "SELECT object_etag FROM media_sources WHERE id = $1::uuid", deploy.copyID).Scan(&token); err != nil {
		deploy.t.Fatal(err)
	}
	return token
}

func TestAnIdentityFromAReplacedFileIsGoneAndNeverNamesAnotherTrack(t *testing.T) {
	deploy := start(t)
	old := deploy.soundTrack("eng")
	if track, err := deploy.lookUp(old); err != nil || track.Language != "eng" {
		t.Fatalf("the current identity: %+v, %v", track, err)
	}
	deploy.write("blue", "fre")
	deploy.scan()
	replaced := deploy.soundTrack("fra")
	if replaced == old {
		t.Fatal("the new file's track has the old file's identity")
	}
	if track, err := deploy.lookUp(old); !errors.Is(err, collection.ErrTrackGone) {
		t.Errorf("the old identity: %+v, %v; want ErrTrackGone", track, err)
	}
}

func TestNothingReadEarlierIsUsedForAnUncheckedCopy(t *testing.T) {
	deploy := start(t)
	old := deploy.soundTrack("eng")
	deploy.write("blue", "fre")
	if err := os.Chmod(deploy.film, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(deploy.film, 0o644) })
	deploy.scan()
	deploy.await("being checked", func() bool {
		_, err := deploy.lookUp(old)
		return errors.Is(err, collection.ErrBeingChecked)
	})
	versions, err := collection.Versions(context.Background(), deploy.pool, deploy.titleID)
	if err != nil || len(versions) != 0 {
		t.Errorf("an unchecked copy adds versions %+v, %v; want none", versions, err)
	}
	sources := &library.Sources{Pool: deploy.pool, Made: "made"}
	if _, _, err := sources.Source(context.Background(), deploy.titleID, deploy.copyID); !errors.Is(err, library.ErrUnchecked) {
		t.Errorf("Source: %v; want ErrUnchecked", err)
	}
	if _, _, err := sources.Keyframes(context.Background(), deploy.copyID); !errors.Is(err, library.ErrUnchecked) {
		t.Errorf("Keyframes: %v; want ErrUnchecked", err)
	}
	if _, _, err := sources.DroppedKeyframes(context.Background(), deploy.copyID); !errors.Is(err, library.ErrUnchecked) {
		t.Errorf("DroppedKeyframes: %v; want ErrUnchecked", err)
	}
	if dropped, err := sources.DropKeyframes(context.Background(), deploy.copyID, deploy.token()); dropped || !errors.Is(err, library.ErrUnchecked) {
		t.Errorf("DropKeyframes: %v, %v; want nothing dropped and ErrUnchecked", dropped, err)
	}
}

// The token a read was pinned to decides: a late failure changes nothing.
func TestOnlyAFailureThatIsNotLateUnchecksACopy(t *testing.T) {
	deploy := start(t)
	deploy.soundTrack("eng")
	before := deploy.token()
	deploy.write("blue", "fre")
	deploy.scan()
	current := deploy.soundTrack("fra")

	if err := collection.Uncheck(context.Background(), deploy.pool, deploy.copyID, before); err != nil {
		t.Fatal(err)
	}
	if track, err := deploy.lookUp(current); err != nil || track.Language != "fra" {
		t.Fatalf("a late failure unchecked the copy: %+v, %v", track, err)
	}

	// A file the check can't open keeps the copy unchecked long enough to be seen.
	if err := os.Chmod(deploy.film, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(deploy.film, 0o644) })
	if err := collection.Uncheck(context.Background(), deploy.pool, deploy.copyID, deploy.token()); err != nil {
		t.Fatal(err)
	}
	if _, err := deploy.lookUp(current); !errors.Is(err, collection.ErrBeingChecked) {
		t.Errorf("after a failure at the checked token: %v; want ErrBeingChecked", err)
	}
	if err := os.Chmod(deploy.film, 0o644); err != nil {
		t.Fatal(err)
	}
	deploy.await("the same identity valid again", func() bool {
		if _, err := deploy.pool.Exec(context.Background(), "UPDATE media_sources SET retry_at = now() WHERE checked_token IS NULL"); err != nil {
			t.Fatal(err)
		}
		track, err := deploy.lookUp(current)
		return err == nil && track.Language == "fra"
	})
}

// heldProbe is a worker's ffprobe that says it has started, then waits to be
// let go.
func heldProbe(t *testing.T) (pathSetting string, started func() bool, letGo func()) {
	t.Helper()
	real, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatalf("ffprobe is needed: %v", err)
	}
	folder := t.TempDir()
	running, released := filepath.Join(folder, "running"), filepath.Join(folder, "released")
	script := "#!/bin/sh\n: >'" + running + "'\nwhile [ ! -e '" + released + "' ]; do sleep 0.05; done\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(folder, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	letGo = func() {
		if err := os.WriteFile(released, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(letGo)
	started = func() bool {
		_, err := os.Stat(running)
		return err == nil
	}
	return "PATH=" + folder + string(os.PathListSeparator) + os.Getenv("PATH"), started, letGo
}

func (deploy *deployment) count(sql string) (found int) {
	deploy.t.Helper()
	if err := deploy.pool.QueryRow(context.Background(), sql).Scan(&found); err != nil {
		deploy.t.Fatalf("%s: %v", sql, err)
	}
	return found
}

// A failed read can find a copy unchecked already. It must still count as
// another token seen, or the read in flight commits what is no longer there.
func TestUncheckingAnUncheckedCopyStopsTheReadInFlight(t *testing.T) {
	setting, started, letGo := heldProbe(t)
	deploy := start(t, setting)
	deploy.await("reading probe", started)
	if deploy.count("SELECT count(*) FROM media_sources WHERE checked_token IS NOT NULL") != 0 {
		t.Fatal("the copy is checked before its first read ended")
	}
	if err := collection.Uncheck(context.Background(), deploy.pool, deploy.copyID, deploy.token()); err != nil {
		t.Fatal(err)
	}
	// Put the next attempt off, so that only the held one can commit.
	for _, table := range []string{"media_sources", "readings"} {
		if _, err := deploy.pool.Exec(context.Background(), "UPDATE "+table+" SET retry_at = now() + interval '1 hour'"); err != nil {
			t.Fatal(err)
		}
	}
	letGo()
	deploy.await("the held attempt to end", func() bool {
		return deploy.count(`SELECT (SELECT count(*) FROM media_sources WHERE lease_expires_at > now()) +
			(SELECT count(*) FROM readings WHERE lease_expires_at > now())`) == 0
	})
	if deploy.count("SELECT count(*) FROM media_sources WHERE checked_token IS NOT NULL")+
		deploy.count("SELECT count(*) FROM readings WHERE state = 'read'") != 0 {
		t.Error("the read in flight committed after the copy was unchecked again")
	}
}
