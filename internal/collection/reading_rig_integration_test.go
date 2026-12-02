//go:build integration

package collection_test

// Nothing serves what was read of a film yet, so these checks read the stored
// readings, after the real worker has read synthetic films. The stored form of a
// track is media.MediaStream, with IsAudioDescription, IsCommentary and a
// beside mark added to it.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/media"
	"jellyscale/internal/testenv/servertest"
)

// readBound only ends a wait that never comes. A right build reads these films in
// a few seconds.
const readBound = 90 * time.Second

// madeFilm is what ffmpeg writes with args, into a file with the extension.
func madeFilm(t *testing.T, extension string, args ...string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "made"+extension)
	full := append([]string{"-nostdin", "-v", "error", "-y"}, args...)
	if output, err := exec.Command("ffmpeg", append(full, out)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v: %s", args, err, output)
	}
	return fileBytes(t, out)
}

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// madeText writes text to a file for ffmpeg to take as an input.
func madeText(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func picture(size string, seconds string) []string {
	return []string{"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=24:duration=" + seconds}
}

func tone(seconds string) []string {
	return []string{"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=" + seconds}
}

// smallFilm is a film with one picture and one sound track. Two colors are two films.
func smallFilm(t *testing.T, extension, color string, more ...string) []byte {
	t.Helper()
	args := append([]string{"-f", "lavfi", "-i", "color=c=" + color + ":size=320x180:rate=24:duration=2"}, tone("2")...)
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	return madeFilm(t, extension, append(args, more...)...)
}

// trackFact is one stored track.
type trackFact struct {
	media.MediaStream
	IsAudioDescription bool
	IsCommentary       bool
	IsBeside           bool
}

// readingTracks is a reading's stored tracks column.
type readingTracks struct {
	Picture     media.MediaStream
	Tracks      []trackFact
	Attachments []media.MediaStream
}

func (stored readingTracks) ofType(kind string) []trackFact {
	var found []trackFact
	for _, track := range stored.Tracks {
		if track.Type == kind {
			found = append(found, track)
		}
	}
	return found
}

type chapterFact struct {
	StartMs int64
	Name    *string
}

// stored is what is stored of the present copy at one key.
type stored struct {
	ID, State, Reason, TrackList, Container string
	Checked                                 bool
	LengthMs                                *int64
	TracksJSON, ChaptersJSON                string
	Keyframes                               []int64
	VideoEnd                                int64
	KeyframeState, CueState                 string
}

func (found stored) tracks(t *testing.T) readingTracks {
	t.Helper()
	var parsed readingTracks
	if err := json.Unmarshal([]byte(found.TracksJSON), &parsed); err != nil {
		t.Fatalf("the stored tracks %q: %v", found.TracksJSON, err)
	}
	return parsed
}

// chapters are nil for a version not read, and empty for a film without any.
func (found stored) chapters(t *testing.T) []chapterFact {
	t.Helper()
	var parsed []chapterFact
	if found.ChaptersJSON == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(found.ChaptersJSON), &parsed); err != nil {
		t.Fatalf("the stored chapters %q: %v", found.ChaptersJSON, err)
	}
	return parsed
}

const storedSQL = `SELECT r.id::text, r.state, COALESCE(r.reason, ''), COALESCE(r.track_list_id::text, ''), COALESCE(r.container, ''),
	COALESCE(m.checked_token = m.object_etag, false), r.length_ms, COALESCE(r.tracks::text, ''), COALESCE(r.chapters::text, ''),
	r.keyframes, COALESCE(r.video_end, 0), COALESCE(r.keyframe_state, ''), COALESCE(r.cue_state, '')
	FROM media_sources m JOIN readings r ON r.id = m.reading_id
	WHERE m.location = $1 AND m.store_key = $2 AND m.state = 'present'`

// storedNow is what is stored now of a file; found says whether it has a reading.
func (deploy *rig) storedNow(location, key string) (result stored, found bool) {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	err := conn.QueryRow(context.Background(), storedSQL, location, key).Scan(&result.ID, &result.State, &result.Reason, &result.TrackList,
		&result.Container, &result.Checked, &result.LengthMs, &result.TracksJSON, &result.ChaptersJSON,
		&result.Keyframes, &result.VideoEnd, &result.KeyframeState, &result.CueState)
	if errors.Is(err, pgx.ErrNoRows) {
		return stored{}, false
	}
	if err != nil {
		deploy.t.Fatalf("nothing reads what a film holds yet, or its readings are not stored as designed: %v", err)
	}
	return result, true
}

// eventually waits until done says yes, and fails with what it last saw.
func eventually(t *testing.T, what string, done func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(readBound)
	for {
		ok, saw := done()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %v; last seen: %s", what, readBound, saw)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// awaitReading waits until the copy is checked and its reading is no longer waiting.
func (deploy *rig) awaitReading(location, key string) stored {
	deploy.t.Helper()
	var result stored
	eventually(deploy.t, "reading of "+key, func() (bool, string) {
		current, found := deploy.storedNow(location, key)
		result = current
		return found && current.Checked && current.State != "waiting", current.State + " " + current.Reason
	})
	return result
}

// awaitRead waits for a reading and fails unless the film was read.
func (deploy *rig) awaitRead(location, key string) stored {
	deploy.t.Helper()
	result := deploy.awaitReading(location, key)
	if result.State != "read" {
		deploy.t.Fatalf("%s is %q (%q); want read", key, result.State, result.Reason)
	}
	return result
}

// number reads the one number a query returns.
func (deploy *rig) number(sql string, args ...any) int {
	deploy.t.Helper()
	return servertest.CountRows(deploy.t, deploy.db.Name, sql, args...)
}

func (deploy *rig) exec(sql string, args ...any) {
	deploy.t.Helper()
	servertest.RunSQL(deploy.t, deploy.db.Name, sql, args...)
}

// awaitNumber waits until the query returns want.
func (deploy *rig) awaitNumber(what string, want int, sql string, args ...any) {
	deploy.t.Helper()
	eventually(deploy.t, what, func() (bool, string) {
		got := deploy.number(sql, args...)
		return got == want, strings.TrimSpace(regexp.MustCompile(`\s+`).ReplaceAllString(sql, " "))
	})
}

// reportSays waits until the report, its lines joined, matches pattern. Reading
// goes on after a scan, so the report is asked again until it says so.
func (deploy *rig) reportSays(pattern string) {
	deploy.t.Helper()
	wanted := regexp.MustCompile(pattern)
	eventually(deploy.t, "report matching "+pattern, func() (bool, string) {
		report := strings.Join(deploy.report(), "\n")
		return wanted.MatchString(report), report
	})
}

// startOn migrates, starts a worker with settings added to its environment, and
// waits for the scan at start.
func (deploy *rig) startOn(settings ...string) *servertest.Process {
	deploy.t.Helper()
	deploy.migrate()
	process := deploy.workerWith(settings...)
	deploy.awaitFinished(process, 1)
	return process
}

func (deploy *rig) workerWith(settings ...string) *servertest.Process {
	deploy.t.Helper()
	env := deploy.env()
	for _, setting := range settings {
		name, value, _ := strings.Cut(setting, "=")
		env = servertest.WithEnv(deploy.t, env, name, value)
	}
	process := servertest.Start(deploy.t, env, "worker", "--config", deploy.config())
	process.Await(deploy.t, "the ready line", servertest.Text("Ready: jellyscale worker."))
	return process
}

// ffprobeStandIn is the PATH setting for a worker whose ffprobe runs script
// first. In the script $real is the real ffprobe and $log a file of its own,
// whose path is also returned.
func ffprobeStandIn(t *testing.T, script string) (pathSetting, log string) {
	t.Helper()
	real, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatalf("ffprobe is needed: %v", err)
	}
	folder := t.TempDir()
	log = filepath.Join(folder, "log")
	text := "#!/bin/sh\nreal='" + real + "'\nlog='" + log + "'\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(folder, "ffprobe"), []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + folder + string(os.PathListSeparator) + os.Getenv("PATH"), log
}

// countingFFprobe is a worker's ffprobe that notes each run.
func countingFFprobe(t *testing.T) (pathSetting string, runs func() int) {
	t.Helper()
	setting, log := ffprobeStandIn(t, `echo run >>"$log"; exec "$real" "$@"`)
	return setting, func() int {
		body, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.Count(string(body), "run")
	}
}

// languages are the languages of tracks, sorted.
func languages(tracks []trackFact) []string {
	var found []string
	for _, track := range tracks {
		found = append(found, track.Language)
	}
	slices.Sort(found)
	return found
}
