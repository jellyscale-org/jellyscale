//go:build integration

package playback_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
)

// raised is the server as a release with the named version number one higher would be built.
func raised(t *testing.T, name string, version int) servertest.Build {
	t.Helper()
	return servertest.Rebuilt(t, "jellyscale/internal/spec", "spec.go",
		fmt.Sprintf("\t%s = %d", name, version), fmt.Sprintf("\t%s = %d", name, version+1))
}

// upgrade puts api and stream replicas of the build behind the front; workers started after it are of the build too.
func (deploy *rig) upgrade(build servertest.Build) {
	deploy.t.Helper()
	deploy.build = build
	deploy.start()
}

// builtWorker starts a worker of the rig's build, which takes the turn to sweep and prepare as it starts.
func (deploy *rig) builtWorker() *servertest.Process {
	deploy.t.Helper()
	deploy.sql("DELETE FROM sweeps")
	process := deploy.build.Start(deploy.t, deploy.env, "worker", "--config", servertest.ConfigFile(deploy.t, deploy.lines))
	deploy.outputs = append(deploy.outputs, process.Out())
	process.Await(deploy.t, "the worker's ready line", servertest.Text("Ready: jellyscale worker."))
	return process
}

// terminateWorker stops the rig's in-process worker.
func (deploy *rig) terminateWorker() {
	deploy.t.Helper()
	deploy.worker.Terminate()
	deploy.waitForNoWorker()
	deploy.worker = nil
}

func (deploy *rig) texts(query string, args ...any) []string {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(deploy.t.Context())
	rows, err := conn.Query(deploy.t.Context(), query, args...)
	if err != nil {
		deploy.t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		deploy.t.Fatal(err)
	}
	return got
}

// pictureCopies are the hashes of the picture copies jobs were asked for; separate sound is numbered on its own.
const pictureCopies = `SELECT DISTINCT spec_hash FROM transcode_jobs WHERE (spec->>'Prepared')::boolean`

// keptCopies counts the finished copies among the hashes that nothing has marked for removal.
const keptCopies = `SELECT count(*) FROM prepared_renditions
	WHERE spec_hash = ANY($1) AND ready_at IS NOT NULL AND evicted_at IS NULL AND kept_at > now() - interval '1 day'`

func (deploy *rig) playedHash(playbackID string) string {
	deploy.t.Helper()
	return deploy.texts(`SELECT COALESCE(plan->'streams'->'v'->>'hash', plan->'streams'->'p'->>'hash')
		FROM playbacks WHERE id = $1::uuid`, playbackID)[0]
}

func (deploy *rig) storedFiles(hash string) int {
	deploy.t.Helper()
	files := 0
	err := filepath.WalkDir(filepath.Join(deploy.madePath(), "segments", hash), func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files++
		}
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		deploy.t.Fatal(err)
	}
	return files
}

// A release that raises only the engine's output version keeps the finished copies and plays them, continues one made
// in part under the old engine however its job was left, and the two builds run together without removing each other's.
// A playback planned before the release has a lost copy made by the new workers.
func TestPreparedCopiesOutliveAnEngineUpdate(t *testing.T) {
	updated := raised(t, "OutputVersion", spec.OutputVersion)
	for name, left := range map[string]string{
		"its job queued": `state = 'queued', reserved = false, created_at = now() - interval '1 minute'`,
		"its lease lost": `state = 'running', lease_expires_at = now() - interval '1 second'`,
	} {
		t.Run(name, func(t *testing.T) {
			short := filepath.Join(t.TempDir(), "short.mp4")
			if err := os.WriteFile(short, uhd(t, "teal", 9, false), 0o600); err != nil {
				t.Fatal(err)
			}
			long := made(t, ".mp4", "-stream_loop", "2", "-i", short, "-c", "copy", "-tag:v", "hvc1")
			// The encoder reads at real time, so the long film's copy is there in part long enough to be stopped.
			deploy := started(t, map[string][]byte{"Far Meadow (2004).mp4": uhd(t, "maroon", 9, false)},
				withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond, ffmpegRate: "1"}), preparing)
			deploy.waitForPrepared(2)
			finished := deploy.texts(`SELECT spec_hash FROM prepared_renditions`)
			picture := deploy.texts(pictureCopies)[0]
			earlier := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Far Meadow"), "device": mp4Browser()})
			if deploy.playedHash(earlier.ID) != picture {
				t.Fatal("the Play before the release did not select the prepared copy")
			}

			deploy.put("Tall Lantern (2004).mp4", long)
			deploy.scan()
			var partial []string
			servertest.WaitUntil(t, "the long film's picture copy made in part", func() bool {
				partial = deploy.texts(`SELECT spec_hash FROM prepared_renditions
					WHERE ready_at IS NULL AND made > 0 AND spec_hash IN (` + pictureCopies + `)`)
				return len(partial) == 1
			})
			deploy.terminateWorker()
			deploy.sql(`UPDATE transcode_jobs SET `+left+`, error = NULL, ended_at = NULL
				WHERE id = (SELECT max(id) FROM transcode_jobs WHERE spec_hash = $1)`, partial[0])

			deploy.upgrade(updated)
			worker := deploy.builtWorker()
			servertest.WaitUntil(t, "the copy made in part to be finished", func() bool {
				return deploy.count(keptCopies, partial) == 1
			})
			const byTheNew = `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND output_version = $2`
			if n := deploy.count(byTheNew+" AND start_segment = 0", partial[0], spec.OutputVersion+1); n != 0 {
				t.Errorf("the copy made in part was begun again by %d jobs", n)
			}
			if n := deploy.count(byTheNew+" AND start_segment > 0", partial[0], spec.OutputVersion+1); n == 0 {
				t.Error("no job of the new engine continued the copy made in part")
			}
			if n := deploy.count(keptCopies, finished); n != len(finished) {
				t.Fatalf("%d of %d finished copies are kept after the new engine's pass", n, len(finished))
			}

			// The old engine's workers, still running, pass over what the new one made and remove nothing of it.
			old := deploy.anotherWorker(workerOptions{cores: 2, sweepEvery: 300 * time.Millisecond})
			for range 2 {
				var since time.Time
				conn := servertest.Connect(t, deploy.db.Name)
				if err := conn.QueryRow(t.Context(), "SELECT now()").Scan(&since); err != nil {
					t.Fatal(err)
				}
				conn.Close(t.Context())
				servertest.WaitUntil(t, "a pass of a worker of the old engine", func() bool {
					return deploy.count("SELECT count(*) FROM sweeps WHERE name = 'prepare' AND at > $1", since) == 1
				})
			}
			if n := deploy.count(keptCopies, append(finished, partial[0])); n != len(finished)+1 {
				t.Fatalf("%d of %d copies are kept with both engines running", n, len(finished)+1)
			}
			old.Terminate()

			// The playback planned before the release: its copy's pieces are lost, and the new workers make them.
			if err := os.RemoveAll(filepath.Join(deploy.madePath(), "segments", picture)); err != nil {
				t.Fatal(err)
			}
			if got := probed(t, deploy.whole(earlier), "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
				t.Errorf("the playback planned before the release has %q, want h264,1920,1080", got)
			}
			worker.Terminate()
		})
	}
}

// A release that raises the prepared copies' number stops playing the old picture copies and removes them. The 1080p
// copy of a 4K film is made again in the background, and its 4K HDR copy is asked for when next played.
func TestARaisedCopiesNumberRemakesThePreparedCopies(t *testing.T) {
	updated := raised(t, "PreparedOutputVersion", spec.PreparedOutputVersion)
	roomFor4K := workerOptions{cores: 24, memory: 8 << 30, maxProcs: 48, sweepEvery: time.Hour}
	deploy := started(t, map[string][]byte{"Far Meadow (2004).mp4": hdr4k(t, "pq", 2)},
		withOptions(rigOptions{workerCores: 24, workerMemory: 8 << 30, maxProcs: 48, sweepEvery: 300 * time.Millisecond}),
		func(deploy *rig) {
			deploy.lines = append(deploy.lines, "location.films.prepare = 1080p,4k-hdr", "made.budget = 20480")
		})
	deploy.waitForPrepared(2)
	// With no keyframes the file's own HEVC picture can't be copied, so a Play at 4K re-encodes it.
	deploy.sql("UPDATE readings SET keyframes = NULL")
	// This player takes no H.264, or the finished 1080p copy would do and no 4K HDR one would be asked for.
	at4K := map[string]any{"titleId": deploy.filmID("Far Meadow"), "device": hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 156, 3840, 2160, "hdr10", "hlg"))}
	at1080p := map[string]any{"titleId": at4K["titleId"], "device": cappedAt(1920, 1080, 40)}
	first := deploy.playedConverted(at4K)
	deploy.whole(first)
	deploy.end(deploy.credential, first.ID)
	deploy.waitForPrepared(3)
	old := deploy.texts(pictureCopies)
	if len(old) != 2 {
		t.Fatalf("%d picture copies were made, want the 1080p and the 4K HDR one", len(old))
	}
	deploy.terminateWorker()
	// Cleanup keeps what a viewer watched for a day, and the 4K HDR copy was watched just now.
	deploy.sql("UPDATE transcode_viewers SET last_seen_at = now() - interval '2 days'")

	deploy.upgrade(updated)
	worker := deploy.builtWorker()
	const remade = `SELECT count(*) FROM prepared_renditions
		WHERE ready_at IS NOT NULL AND spec_hash IN (` + pictureCopies + `) AND NOT spec_hash = ANY($1)`
	servertest.WaitUntil(t, "the 1080p copy made again", func() bool { return deploy.count(remade, old) == 1 })
	// The pass that marked the old copies has run; the next one removes them.
	worker.Terminate()
	worker = deploy.builtWorker()
	servertest.WaitUntil(t, "the old copies removed", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE spec_hash = ANY($1) AND evicted_at IS NULL`, old) == 0 &&
			deploy.storedFiles(old[0])+deploy.storedFiles(old[1]) == 0
	})
	if n := deploy.count(remade, old); n != 1 {
		t.Fatalf("%d copies were made again before any Play, want only the 1080p one", n)
	}
	worker.Terminate()

	small := deploy.playedConverted(at1080p)
	if hash := deploy.playedHash(small.ID); deploy.count(keptCopies, []string{hash}) != 1 || slices.Contains(old, hash) {
		t.Errorf("the 1080p Play selects %s, want the copy made again", hash)
	}
	if got := probed(t, deploy.whole(small), "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Errorf("the 1080p copy made again is %q, want h264,1920,1080", got)
	}

	// A worker process counts at most half a runner's processors, too few for a 4K HDR encode. The old release's
	// worker, which can't make a copy of the new number, lends the room for the Play to ask for one.
	deploy.sql("UPDATE sweeps SET at = now()")
	lender := deploy.anotherWorker(roomFor4K)
	large := deploy.playedConverted(at4K)
	hash := deploy.playedHash(large.ID)
	if slices.Contains(old, hash) || deploy.count(`SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NULL`, hash) != 1 {
		t.Errorf("the 4K HDR Play selects %s, want a copy of the new number asked for", hash)
	}
	lender.Terminate()
}
