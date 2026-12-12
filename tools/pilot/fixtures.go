// Command pilot runs the measurements a release claim is checked against.
// This file makes the films and show those measurements play: one row per
// playback path, copies that have never been made before for cold starts,
// and one long film for a sustained run. It is a program of its own:
// nothing in it is part of the server.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"jellyscale/tools/fixturekit"
)

// FixtureOptions says what the generator makes. Empty fields take the
// matrix's own: 1080p films of ten minutes, and F5 and a long F3 of
// twenty-five.
type FixtureOptions struct {
	Out        string
	CacheDir   string
	ColdCopies int
	// Ladder is how many two-version F3 titles to make for the saturation
	// probe: each a 1080p version and a 480p one of the same film, so a
	// Play the larger one's conversion cannot fit may fall back to the
	// lighter one.
	Ladder   int
	Duration string // Seconds for each row, as ffmpeg takes it.
	Long     string // Seconds for the long film.
	Size     string
}

func (set FixtureOptions) withDefaults() FixtureOptions {
	if set.Duration == "" {
		set.Duration = "600"
	}
	if set.Long == "" {
		set.Long = "1500"
	}
	if set.Size == "" {
		set.Size = "1920x1080"
	}
	if set.Out == "" {
		set.Out = "pilot-fixtures"
	}
	if set.CacheDir == "" {
		cache, err := os.UserCacheDir()
		if err == nil {
			set.CacheDir = filepath.Join(cache, "jellyscale", "pilot-fixtures")
		}
	}
	return set
}

// row is one film of the matrix: where it goes, how it is made, and any
// subtitle file beside it.
type row struct {
	label   string
	path    string
	beside  string // A subtitle file beside the film, relative to Out.
	besideS []byte
	make    func(m *fixturekit.Maker, name, size string)
}

const show = "Fennorquill (2026)"
const season = show + "/Season 1/Fennorquill - "

func rows() []row {
	return []row{
		{"F1", "Aldervane (2026).mp4", "", nil, func(m *fixturekit.Maker, name, size string) { m.DirectPlay(name, size) }},
		{"F2", "Brellowick (2026).mkv", "", nil, func(m *fixturekit.Maker, name, size string) { m.Conversion(name, size) }},
		{"F3", "Caldrevane (2026).mkv", "", nil, func(m *fixturekit.Maker, name, size string) { m.HEVC(name, size) }},
		{"F4", "Duskaverra (2026).mp4", "", nil, func(m *fixturekit.Maker, name, size string) { m.DirectPlaySecondAudio(name, size) }},
		{"F5", "Estravell (2026).mkv", "Estravell (2026).fr.srt", []byte(fixturekit.SRT("beside")),
			func(m *fixturekit.Maker, name, size string) { m.ConversionSubtitles(name, size) }},
		{"E1", season + "S01E01 - First Pilot.mp4", "", nil, func(m *fixturekit.Maker, name, size string) { m.DirectPlay(name, size) }},
		{"E2", season + "S01E02 - Second Pilot.mkv", "", nil, func(m *fixturekit.Maker, name, size string) { m.Conversion(name, size) }},
		{"E3", season + "S01E03 - Third Pilot.mkv", season + "S01E03 - Third Pilot.fr.srt", []byte(fixturekit.SRT("beside episode")),
			func(m *fixturekit.Maker, name, size string) { m.ConversionSubtitles(name, size) }},
	}
}

// Generate writes the matrix under Out. Each film is built once, under a
// name taken from what was asked for, and then linked or copied into
// place, so a second run with the same options builds nothing.
func Generate(ctx context.Context, set FixtureOptions) error {
	set = set.withDefaults()
	if set.ColdCopies < 0 {
		return fmt.Errorf("cold copies cannot be negative: %d", set.ColdCopies)
	}
	if set.Ladder < 0 {
		return fmt.Errorf("ladder titles cannot be negative: %d", set.Ladder)
	}
	if set.CacheDir == "" {
		return fmt.Errorf("no cache directory: set the cache home, or give -cache")
	}
	if err := os.MkdirAll(set.Out, 0o755); err != nil {
		return err
	}
	for _, entry := range rows() {
		dst := filepath.Join(set.Out, filepath.FromSlash(entry.path))
		duration := set.Duration
		if entry.label == "F5" {
			// The recovery gate's film: each trial needs film no other made.
			duration = set.Long
		}
		key, err := keyFor(ctx, entry.label, filepath.Base(entry.path), duration, set.Size, 0, entry.make)
		if err != nil {
			return fmt.Errorf("%s: %w", entry.label, err)
		}
		build := func(out string) error {
			return buildOne(ctx, out, duration, set.Size, 0, entry.make)
		}
		if err := cachedFile(ctx, set.CacheDir, key, filepath.Ext(dst), dst, build); err != nil {
			return fmt.Errorf("%s: %w", entry.label, err)
		}
		if err := writeBeside(set.Out, entry); err != nil {
			return fmt.Errorf("%s: %w", entry.label, err)
		}
		fmt.Printf("%s: %s\n", entry.label, entry.path)
	}

	// A long F3, for a run that holds streams for a while.
	long := row{label: "F3 long", path: "Caldrevane Long (2026).mkv", make: func(m *fixturekit.Maker, name, size string) { m.HEVC(name, size) }}
	longKey, err := keyFor(ctx, "F3-long", filepath.Base(long.path), set.Long, set.Size, 0, long.make)
	if err != nil {
		return fmt.Errorf("%s: %w", long.label, err)
	}
	if err := cachedFile(ctx, set.CacheDir, longKey, ".mkv",
		filepath.Join(set.Out, long.path), func(out string) error {
			return buildOne(ctx, out, set.Long, set.Size, 0, long.make)
		}); err != nil {
		return fmt.Errorf("%s: %w", long.label, err)
	}
	fmt.Printf("%s: %s\n", long.label, long.path)

	// Cold starts: made output depends only on what was asked for, so
	// every start needs a source nothing else has been made from. Each
	// copy varies the picture and tone its maker was given.
	cold := []row{
		{"F2 cold", "Brellowick Cold %02d (2026).mkv", "", nil, func(m *fixturekit.Maker, name, size string) { m.Conversion(name, size) }},
		{"F3 cold", "Caldrevane Cold %02d (2026).mkv", "", nil, func(m *fixturekit.Maker, name, size string) { m.HEVC(name, size) }},
	}
	for copy := 1; copy <= set.ColdCopies; copy++ {
		for _, entry := range cold {
			name := fmt.Sprintf(entry.path, copy)
			key, err := keyFor(ctx, entry.label, name, set.Duration, set.Size, copy, entry.make)
			if err != nil {
				return fmt.Errorf("%s %d: %w", entry.label, copy, err)
			}
			err = cachedFile(ctx, set.CacheDir, key, filepath.Ext(name), filepath.Join(set.Out, "cold", name), func(out string) error {
				return buildOne(ctx, out, set.Duration, set.Size, copy, entry.make)
			})
			if err != nil {
				return fmt.Errorf("%s %d: %w", entry.label, copy, err)
			}
			fmt.Printf("%s %d: cold/%s\n", entry.label, copy, name)
		}
	}
	if err := makeLadder(ctx, set); err != nil {
		return err
	}
	return removeExtraCold(set.Out, set.ColdCopies)
}

// ladderVersions are a ladder title's two versions, as a title folder
// holds them: the film at the matrix's size and a lighter 480p one.
var ladderVersions = []struct{ name, size string }{
	{"Caldrevane Ladder %02d (2026)/Caldrevane Ladder %02d (2026).mkv", ""},
	{"Caldrevane Ladder %02d (2026)/Caldrevane Ladder %02d.2026.480p.mkv", "854x480"},
}

// makeLadder writes the saturation probe's two-version titles under
// ladder/, each copy's picture varied like a cold copy's so no two titles
// share a conversion.
func makeLadder(ctx context.Context, set FixtureOptions) error {
	hevc := func(m *fixturekit.Maker, name, size string) { m.HEVC(name, size) }
	for copy := 1; copy <= set.Ladder; copy++ {
		for _, version := range ladderVersions {
			name := fmt.Sprintf(version.name, copy, copy)
			size := version.size
			if size == "" {
				size = set.Size
			}
			key, err := keyFor(ctx, "F3 ladder", filepath.Base(name), set.Duration, size, copy, hevc)
			if err != nil {
				return fmt.Errorf("ladder %d: %w", copy, err)
			}
			err = cachedFile(ctx, set.CacheDir, key, ".mkv", filepath.Join(set.Out, "ladder", filepath.FromSlash(name)), func(out string) error {
				return buildOne(ctx, out, set.Duration, size, copy, hevc)
			})
			if err != nil {
				return fmt.Errorf("ladder %d: %w", copy, err)
			}
			fmt.Printf("ladder %d: ladder/%s\n", copy, name)
		}
	}
	return nil
}

// coldName names the cold copies one maker writes, and the number in each.
var coldName = regexp.MustCompile(`^(Brellowick|Caldrevane) Cold ([0-9]+) \(2026\)\.mkv$`)

// removeExtraCold takes out cold copies beyond keep, left by an earlier
// run that asked for more, so the folder holds what this run asked for.
func removeExtraCold(out string, keep int) error {
	dir := filepath.Join(out, "cold")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		match := coldName.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		number, _ := strconv.Atoi(match[2])
		if number > keep {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// keyFor is what a cached film is named by: its row and the options asked
// for, with the maker's full ffmpeg arguments and the contents of the
// input files those arguments read, so an edited maker or a changed
// ffmpeg cannot reuse last version's media under this name.
func keyFor(ctx context.Context, label, name, duration, size string, variant int, makeFilm func(*fixturekit.Maker, string, string)) ([]string, error) {
	parts, err := makerArguments(ctx, name, duration, size, variant, makeFilm)
	if err != nil {
		return nil, err
	}
	key := []string{"pilot-fixtures-v2", label, duration, size, strconv.Itoa(variant)}
	return append(key, parts...), nil
}

// makerArguments runs a maker that only records, and returns each ffmpeg
// call's arguments with the working folders named as $film and $inputs,
// then a hash of each input file the calls read.
func makerArguments(ctx context.Context, name, duration, size string, variant int, makeFilm func(*fixturekit.Maker, string, string)) ([]string, error) {
	root, err := os.MkdirTemp("", "jellyscale-pilot-dry-film-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	scratch, err := os.MkdirTemp("", "jellyscale-pilot-dry-inputs-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	maker := fixturekit.NewMaker(ctx, root, scratch, variant)
	maker.Duration = duration
	maker.RecordOnly = true
	makeFilm(maker, name, size)
	if err := maker.Err(); err != nil {
		return nil, err
	}
	var parts []string
	for _, call := range maker.Calls {
		for _, arg := range call {
			arg = strings.ReplaceAll(arg, scratch, "$inputs")
			arg = strings.ReplaceAll(arg, root, "$film")
			parts = append(parts, arg)
		}
	}
	inputs, err := os.ReadDir(scratch)
	if err != nil {
		return nil, err
	}
	for _, entry := range inputs {
		if entry.IsDir() {
			continue
		}
		body, err := os.ReadFile(filepath.Join(scratch, entry.Name()))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(body)
		parts = append(parts, "input:"+entry.Name()+":"+hex.EncodeToString(sum[:]))
	}
	return parts, nil
}

func writeBeside(out string, entry row) error {
	if entry.beside == "" {
		return nil
	}
	path := filepath.Join(out, filepath.FromSlash(entry.beside))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, entry.besideS, 0o644)
}

// buildOne makes one film at out with a maker of its own, so its picture
// and tone are the variant's wherever it is placed.
func buildOne(ctx context.Context, out, duration, size string, variant int, make func(*fixturekit.Maker, string, string)) error {
	scratch, err := os.MkdirTemp("", "jellyscale-pilot-inputs-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	maker := fixturekit.NewMaker(ctx, filepath.Dir(out), scratch, variant)
	maker.Duration = duration
	make(maker, filepath.Base(out), size)
	return maker.Err()
}

// cachedFile puts the file build makes for keyParts at target, building it
// once under cacheDir the way the test fixtures cache theirs, named also
// by ffmpeg's own version line so an in-place upgrade misses:
// JELLYSCALE_TEST_FIXTURE_CACHE, when set, is that directory instead.
func cachedFile(ctx context.Context, cacheDir string, keyParts []string, extension, target string, build func(string) error) error {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return fmt.Errorf("this needs ffmpeg on PATH: %w", err)
	}
	version, err := ffmpegVersion(ctx)
	if err != nil {
		return err
	}
	if dir := os.Getenv("JELLYSCALE_TEST_FIXTURE_CACHE"); dir != "" {
		cacheDir = dir
	}
	parts := append([]string{"file-v2", ffmpegPath, version, extension}, keyParts...)
	final := filepath.Join(cacheDir, cacheKey(parts)+extension)
	if _, err := os.Stat(final); err != nil {
		if err := buildCached(cacheDir, final, build); err != nil {
			return err
		}
	}
	if filepath.Clean(final) == filepath.Clean(target) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := os.Link(final, target); err == nil {
		return nil
	}
	return copyFile(final, target)
}

func buildCached(cacheDir, final string, build func(string) error) error {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(cacheDir, ".tmp-pilot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	out := filepath.Join(tmpDir, "out"+filepath.Ext(final))
	if err := build(out); err != nil {
		return err
	}
	if err := os.Rename(out, final); err != nil {
		if _, statErr := os.Stat(final); statErr != nil {
			return err
		}
	}
	return nil
}

// ffmpegVersion is the first line of ffmpeg's own version answer.
func ffmpegVersion(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "ffmpeg", "-version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("ffmpeg -version: %w\n%s", err, out)
	}
	line, _, _ := strings.Cut(string(out), "\n")
	return strings.TrimSpace(line), nil
}

func cacheKey(parts []string) string {
	hash := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(hash, "%d:%s\n", len(part), part)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func copyFile(src, dst string) error {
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
