//go:build integration

package transcode

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/subtitles"
)

// A folder the sweep can't read may hold a manifest that names a font, so while
// one can't be read no font is removed. A film that stays keeps its fonts.
func TestTheAssetSweepRemovesNoFontWhileAFolderCannotBeRead(test *testing.T) {
	tg := targets(test)[0] // Disk: object storage has no folder to lose access to.
	env := newAssetEnv(test, tg)
	named := fontSum("named in the folder that can't be read")
	hidden := env.addFilm(env.lib, "hidden", "h1", streams("fp"))
	version := env.putVersion(hidden, "h1", streams("fp"), named)
	env.current(hidden, version)
	// An unrelated orphan outside the unreadable folder proves the sweep ran.
	orphan := "subtitles/" + hidden.id + "/stale/0.json"
	putSized(test, env.st, orphan, 10)

	folder := filepath.Join(strings.TrimPrefix(tg.uri, "file://"), path.Dir(version.manifest))
	if err := os.Chmod(folder, 0); err != nil {
		test.Fatal(err)
	}
	restore := func() {
		if err := os.Chmod(folder, 0o755); err != nil {
			test.Error(err)
		}
	}
	test.Cleanup(restore)
	if _, err := os.ReadDir(folder); err == nil {
		test.Fatal("the folder can still be read: this check needs a user that permissions apply to")
	}

	if err := env.sweep(); err != nil {
		test.Fatal(err)
	}
	restore()
	env.expect([]string{orphan}, false, "an orphan subtitle outside the unreadable folder")
	env.expect([]string{subtitles.FontKey(named)}, true, "a font named by a manifest the sweep could not list")
	env.expect([]string{version.manifest}, true, "the manifest in the folder that could not be read")
}
