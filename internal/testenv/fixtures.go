package testenv

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fixtureEntry struct {
	once sync.Once
	data []byte
	err  error
}

type fileCacheEntry struct {
	once sync.Once
	path string
	err  error
}

var (
	fixtureCache     sync.Map // key -> *fixtureEntry
	fileFixtureCache sync.Map // key -> *fileCacheEntry
)

// FFmpegFixture runs ffmpeg with args to produce a synthetic media file with
// extension and returns its bytes. Pure deterministic invocations (using the
// real ffmpeg binary with no temp-file inputs or random filters) are cached
// once per test binary and, when JELLYSCALE_TEST_FIXTURE_CACHE is set, across
// test processes in the same run. Callers always receive a fresh byte slice.
func FFmpegFixture(t *testing.T, extension string, args ...string) []byte {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("this test needs ffmpeg on PATH: %v", err)
	}
	if !cacheableFFmpeg(ffmpegPath, args) {
		return runFFmpegUncached(t, extension, args...)
	}
	parts := make([]string, 0, len(args)+3)
	parts = append(parts, "ffmpeg-v1", ffmpegPath, extension)
	parts = append(parts, args...)
	data, err := cachedFixtureBytes(parts, extension, func(out string) error {
		full := append([]string{"-nostdin", "-v", "error", "-y"}, args...)
		return runFixture("ffmpeg", append(full, out)...)
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// CachedFile ensures a deterministic fixture file exists at target by building
// it once for keyParts and copying it into place. When
// JELLYSCALE_TEST_FIXTURE_CACHE is set, the built file is stored there and
// reused across test processes in the same run; otherwise it is stored inside
// fallbackDir (which the caller cleans up).
func CachedFile(t *testing.T, fallbackDir string, keyParts []string, extension, target string, build func(out string) error) {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil || inTempDir(ffmpegPath) {
		if err := build(target); err != nil {
			t.Fatal(err)
		}
		return
	}
	parts := make([]string, 0, len(keyParts)+3)
	parts = append(parts, "file-v1", ffmpegPath, extension)
	parts = append(parts, keyParts...)
	path, err := cachedFixturePath(fallbackDir, parts, extension, build)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(path) == filepath.Clean(target) {
		return
	}
	if err := copyFile(path, target); err != nil {
		t.Fatal(err)
	}
}

func runFFmpegUncached(t *testing.T, extension string, args ...string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "made"+extension)
	full := append([]string{"-nostdin", "-v", "error", "-y"}, args...)
	if output, err := Command(t, "ffmpeg", append(full, out)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v: %s", args, err, output)
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func cacheableFFmpeg(ffmpegPath string, args []string) bool {
	if inTempDir(ffmpegPath) {
		return false
	}
	tmpDir := filepath.Clean(os.TempDir())
	for i, arg := range args {
		if strings.Contains(arg, tmpDir) || strings.Contains(arg, "random(") {
			return false
		}
		// Any -i argument that points to an existing local file (rather than a
		// lavfi expression) may vary between tests even with the same path.
		if i > 0 && args[i-1] == "-i" {
			if info, err := os.Stat(arg); err == nil && !info.IsDir() {
				return false
			}
		}
	}
	return true
}

func inTempDir(path string) bool {
	tmp := filepath.Clean(os.TempDir())
	clean := filepath.Clean(path)
	return clean == tmp || strings.HasPrefix(clean, tmp+string(os.PathSeparator))
}

func fixtureKey(parts []string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s\n", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cachedFixtureBytes(parts []string, extension string, build func(out string) error) ([]byte, error) {
	key := fixtureKey(parts)
	raw, _ := fixtureCache.LoadOrStore(key, &fixtureEntry{})
	entry := raw.(*fixtureEntry)
	entry.once.Do(func() {
		cacheDir := os.Getenv("JELLYSCALE_TEST_FIXTURE_CACHE")
		cacheFile := ""
		if cacheDir != "" {
			cacheFile = filepath.Join(cacheDir, key+extension)
			if data, err := os.ReadFile(cacheFile); err == nil {
				entry.data = data
				return
			}
		}
		dir, err := os.MkdirTemp("", "jellyscale-fixture-")
		if err != nil {
			entry.err = err
			return
		}
		defer os.RemoveAll(dir)
		out := filepath.Join(dir, "out"+extension)
		if err := build(out); err != nil {
			entry.err = err
			return
		}
		data, err := os.ReadFile(out)
		if err != nil {
			entry.err = err
			return
		}
		if cacheFile != "" {
			writeCacheFile(cacheDir, cacheFile, data)
		}
		entry.data = data
	})
	if entry.err != nil {
		return nil, entry.err
	}
	return bytes.Clone(entry.data), nil
}

func cachedFixturePath(fallbackDir string, parts []string, extension string, build func(out string) error) (string, error) {
	key := fixtureKey(parts)
	raw, _ := fileFixtureCache.LoadOrStore(key, &fileCacheEntry{})
	entry := raw.(*fileCacheEntry)
	entry.once.Do(func() {
		dir := os.Getenv("JELLYSCALE_TEST_FIXTURE_CACHE")
		if dir == "" {
			dir = fallbackDir
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			entry.err = err
			return
		}
		final := filepath.Join(dir, key+extension)
		if _, err := os.Stat(final); err == nil {
			entry.path = final
			return
		}
		tmpDir, err := os.MkdirTemp(dir, ".tmp-"+key[:8]+"-")
		if err != nil {
			entry.err = err
			return
		}
		defer os.RemoveAll(tmpDir)
		out := filepath.Join(tmpDir, "out"+extension)
		if err := build(out); err != nil {
			entry.err = err
			return
		}
		if err := os.Rename(out, final); err != nil {
			if _, statErr := os.Stat(final); statErr != nil {
				entry.err = err
				return
			}
		}
		entry.path = final
	})
	return entry.path, entry.err
}

func writeCacheFile(cacheDir, cacheFile string, data []byte) {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(cacheDir, ".tmp-fixture-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, cacheFile); err != nil {
		os.Remove(tmpName)
	}
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}
