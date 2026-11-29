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
func TestTheAssetSweepRemovesNoFontWhileAFolderCannotBeRead(t *testing.T) {
	tg := targets(t)[0] // Disk: object storage has no folder to lose access to.
	e := newAssetEnv(t, tg)
	named := fontSum("named in the folder that can't be read")
	hidden := e.addFilm(e.lib, "hidden", "h1", streams("fp"))
	version := e.putVersion(hidden, "h1", streams("fp"), named)
	e.current(hidden, version)

	folder := filepath.Join(strings.TrimPrefix(tg.uri, "file://"), path.Dir(version.manifest))
	if err := os.Chmod(folder, 0); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		if err := os.Chmod(folder, 0o755); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(restore)
	if _, err := os.ReadDir(folder); err == nil {
		t.Fatal("the folder can still be read: this check needs a user that permissions apply to")
	}

	if err := e.sweep(); err != nil {
		t.Fatal(err)
	}
	restore()
	e.expect([]string{subtitles.FontKey(named)}, true, "a font named by a manifest the sweep could not list")
	e.expect([]string{version.manifest}, true, "the manifest in the folder that could not be read")
}
