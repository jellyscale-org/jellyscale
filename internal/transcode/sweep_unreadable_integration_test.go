//go:build integration

package transcode

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// A folder of segments the sweep can't read is not a folder with nothing in it:
// the sweep keeps what Postgres knows of its specs, so that it can remove them
// once it can read them.
func TestTheSegmentSweepForgetsNoSpecItCannotRead(test *testing.T) {
	for name, unreadable := range map[string]func(spec string) string{
		"each spec's own folder":     func(spec string) string { return "segments/" + spec },
		"the folder of every spec's": func(string) string { return "segments" },
	} {
		test.Run(name, func(test *testing.T) {
			root := test.TempDir()
			segments := store.NewPosix(root)
			testRig := newRig(test, segments)
			// One spec nobody has asked for in a day, and one an earlier sweep began to remove.
			expired, begun := hex32("a"), hex32("b")
			testRig.seedSpec(test, segments, expired, []int64{10, 10}, 48*time.Hour)
			testRig.seedSpec(test, segments, begun, []int64{10, 10}, -1)
			forget := func() { testRig.exec(test, "DELETE FROM sweep_evictions") }
			forget()
			test.Cleanup(forget)
			testRig.exec(test, "INSERT INTO sweep_evictions VALUES ($1)", begun)
			var restores []func()
			for _, spec := range []string{expired, begun} {
				folder := filepath.Join(root, unreadable(spec))
				if err := os.Chmod(folder, 0); err != nil {
					test.Fatal(err)
				}
				restore := func() {
					// Run again at the end, by when the sweep has removed a spec's emptied folder.
					if err := os.Chmod(folder, 0o755); err != nil && !errors.Is(err, fs.ErrNotExist) {
						test.Error(err)
					}
				}
				test.Cleanup(restore)
				restores = append(restores, restore)
			}
			log, logged := newLogs()
			sweeper := testRig.sweeper(segments, 0, log)

			if err := sweeper.Sweep(context.Background()); err != nil {
				test.Fatal(err)
			}

			if rows := testRig.count(test, "SELECT count(*) FROM transcode_viewers WHERE spec_hash = $1", expired); rows != 1 {
				test.Errorf("%d viewer rows of the expired spec after a sweep that could not read it, want its 1:\n%s", rows, logged)
			}
			if rows := testRig.count(test, "SELECT count(*) FROM sweep_evictions WHERE spec_hash = $1", begun); rows != 1 {
				test.Errorf("%d records of the removal that had begun, after a sweep that could not read the spec, want 1:\n%s", rows, logged)
			}

			for _, restore := range restores {
				restore()
			}
			if err := sweeper.Sweep(context.Background()); err != nil {
				test.Fatal(err)
			}
			if left := keysUnder(test, segments, "segments"); len(left) != 0 {
				test.Errorf("once the folders could be read, the sweep left %v", left)
			}
		})
	}
}
