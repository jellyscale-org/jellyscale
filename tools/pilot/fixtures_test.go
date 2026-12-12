//go:build integration

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/tools/fixturekit"
)

type probedStream struct {
	CodecType string `json:"codec_type"`
	CodecName string `json:"codec_name"`
	Profile   string `json:"profile"`
	PixFmt    string `json:"pix_fmt"`
	Channels  int    `json:"channels"`
	Tags      struct {
		Language string `json:"language"`
	} `json:"tags"`
}

type probed struct {
	Streams []probedStream `json:"streams"`
	Format  struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
	} `json:"format"`
}

func probe(t *testing.T, path string) probed {
	t.Helper()
	binary, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatalf("this test needs ffprobe on PATH: %v", err)
	}
	out, err := exec.Command(binary, "-v", "error", "-show_streams", "-show_format", "-of", "json", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s: %v\n%s", path, err, out)
	}
	var media probed
	if err := json.Unmarshal(out, &media); err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	return media
}

func streamsOf(media probed, kind string) []probedStream {
	var found []probedStream
	for _, stream := range media.Streams {
		if stream.CodecType == kind {
			found = append(found, stream)
		}
	}
	return found
}

func oneVideo(t *testing.T, path string) probedStream {
	t.Helper()
	videos := streamsOf(probe(t, path), "video")
	if len(videos) != 1 {
		t.Fatalf("%s: %d video streams, want 1", path, len(videos))
	}
	return videos[0]
}

func hashFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func languages(streams []probedStream) []string {
	langs := make([]string, len(streams))
	for i, stream := range streams {
		langs[i] = stream.Tags.Language
	}
	return langs
}

func TestPilotFixturesHaveTheExpectedStreams(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Fatalf("this test needs ffmpeg on PATH: %v", err)
	}
	t.Setenv("JELLYSCALE_TEST_FIXTURE_CACHE", "")
	ctx := context.Background()
	set := FixtureOptions{
		Out: filepath.Join(t.TempDir(), "out"), CacheDir: filepath.Join(t.TempDir(), "cache"),
		ColdCopies: 2, Duration: "3", Long: "4", Size: "640x360",
	}
	if err := Generate(ctx, set); err != nil {
		t.Fatal(err)
	}
	out := set.Out

	// F1: direct play.
	f1 := filepath.Join(out, "Aldervane (2026).mp4")
	video := oneVideo(t, f1)
	if video.CodecName != "h264" || video.Profile != "High" || video.PixFmt != "yuv420p" {
		t.Errorf("F1 video is %s/%s/%s, want h264 High yuv420p", video.CodecName, video.Profile, video.PixFmt)
	}
	audio := streamsOf(probe(t, f1), "audio")
	if len(audio) != 1 || audio[0].CodecName != "aac" || audio[0].Channels != 2 {
		t.Errorf("F1 audio is %+v, want one stereo AAC", audio)
	}
	if format := probe(t, f1).Format.FormatName; !strings.Contains(format, "mp4") {
		t.Errorf("F1 container is %s, want MP4", format)
	}

	// F2: conversion, sound only.
	f2 := filepath.Join(out, "Brellowick (2026).mkv")
	if video := oneVideo(t, f2); video.CodecName != "h264" {
		t.Errorf("F2 video is %s, want h264", video.CodecName)
	}
	audio = streamsOf(probe(t, f2), "audio")
	if len(audio) != 1 || audio[0].CodecName != "ac3" || audio[0].Channels != 6 {
		t.Errorf("F2 audio is %+v, want one 5.1 AC-3", audio)
	}

	// F3: full re-encode.
	f3 := filepath.Join(out, "Caldrevane (2026).mkv")
	video = oneVideo(t, f3)
	if video.CodecName != "hevc" || video.PixFmt != "yuv420p" {
		t.Errorf("F3 video is %s/%s, want 8-bit HEVC (yuv420p)", video.CodecName, video.PixFmt)
	}
	if format := probe(t, f3).Format.FormatName; !strings.Contains(format, "matroska") {
		t.Errorf("F3 container is %s, want Matroska", format)
	}

	// F4: F1 with a second language of sound.
	f4 := filepath.Join(out, "Duskaverra (2026).mp4")
	audio = streamsOf(probe(t, f4), "audio")
	if len(audio) != 2 || audio[0].CodecName != "aac" || audio[1].CodecName != "aac" ||
		strings.Join(languages(audio), ",") != "eng,fre" {
		t.Errorf("F4 audio is %+v, want AAC in eng then fre", audio)
	}

	// F5: F2 with a second, French sound track, a subtitle inside and one
	// beside it.
	f5 := filepath.Join(out, "Estravell (2026).mkv")
	audio = streamsOf(probe(t, f5), "audio")
	if len(audio) != 2 || audio[0].CodecName != "ac3" || audio[0].Channels != 6 || audio[1].Channels != 2 ||
		strings.Join(languages(audio), ",") != "eng,fre" {
		t.Errorf("F5 audio is %+v, want 5.1 AC-3 in eng then stereo in fre", audio)
	}
	subs := streamsOf(probe(t, f5), "subtitle")
	if len(subs) != 1 || subs[0].CodecName != "subrip" {
		t.Errorf("F5 subtitles are %+v, want one in-file SRT", subs)
	}
	assertBeside(t, filepath.Join(out, "Estravell (2026).fr.srt"))

	// E1 to E3: the show's three episodes copy F1, F2 and F5.
	episode := func(name string) string { return filepath.Join(out, "Fennorquill (2026)", "Season 1", name) }
	if video := oneVideo(t, episode("Fennorquill - S01E01 - First Pilot.mp4")); video.CodecName != "h264" || video.Profile != "High" {
		t.Errorf("E1 video is %s/%s, want F1's H.264 High", video.CodecName, video.Profile)
	}
	audio = streamsOf(probe(t, episode("Fennorquill - S01E02 - Second Pilot.mkv")), "audio")
	if len(audio) != 1 || audio[0].CodecName != "ac3" {
		t.Errorf("E2 audio is %+v, want F2's AC-3", audio)
	}
	e3 := episode("Fennorquill - S01E03 - Third Pilot.mkv")
	subs = streamsOf(probe(t, e3), "subtitle")
	if len(subs) != 1 || subs[0].CodecName != "subrip" {
		t.Errorf("E3 subtitles are %+v, want F5's in-file SRT", subs)
	}
	assertBeside(t, episode("Fennorquill - S01E03 - Third Pilot.fr.srt"))

	// The long film lasts as long as it was asked for: 4s, not the rows'
	// 3s, so using the wrong setting for it fails here. Half a second of
	// container rounding either way is allowed, no more.
	longPath := filepath.Join(out, "Caldrevane Long (2026).mkv")
	var seconds float64
	if _, err := fmt.Sscanf(probe(t, longPath).Format.Duration, "%f", &seconds); err != nil {
		t.Fatalf("long film duration: %v", err)
	}
	if math.Abs(seconds-4) > 0.5 {
		t.Errorf("long film is %.2fs, want 4s within half a second", seconds)
	}

	// Every cold copy is its own film: no two of the rows and copies
	// share a hash.
	films := map[string]string{
		"F2": f2, "F3": f3,
		"F2 cold 1": filepath.Join(out, "cold", "Brellowick Cold 01 (2026).mkv"),
		"F2 cold 2": filepath.Join(out, "cold", "Brellowick Cold 02 (2026).mkv"),
		"F3 cold 1": filepath.Join(out, "cold", "Caldrevane Cold 01 (2026).mkv"),
		"F3 cold 2": filepath.Join(out, "cold", "Caldrevane Cold 02 (2026).mkv"),
	}
	hashes := map[string]string{}
	for name, path := range films {
		hashes[name] = hashFile(t, path)
	}
	for first, firstHash := range hashes {
		for second, secondHash := range hashes {
			if first < second && firstHash == secondHash {
				t.Errorf("%s and %s are the same film, want a film of its own each", first, second)
			}
		}
	}
	if video := oneVideo(t, filepath.Join(out, "cold", "Caldrevane Cold 02 (2026).mkv")); video.CodecName != "hevc" {
		t.Errorf("F3 cold copy 2 video is %s, want hevc", video.CodecName)
	}

	// A second run with the same options builds nothing: the cache, keyed
	// by those options, still holds the same files, unrebuilt.
	before := cacheState(t, set.CacheDir)
	if len(before) == 0 {
		t.Fatal("the cache holds nothing after a first run")
	}
	set.Out = filepath.Join(t.TempDir(), "again")
	if err := Generate(ctx, set); err != nil {
		t.Fatal(err)
	}
	if after := cacheState(t, set.CacheDir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("a second run rebuilt films:\nbefore %v\nafter  %v", before, after)
	}
	if hashFile(t, filepath.Join(set.Out, "Brellowick (2026).mkv")) != hashFile(t, f2) {
		t.Errorf("the cached F2 differs between runs")
	}

	// A changed argument misses the cache: asking for a different length
	// makes new films rather than reusing the cached ones, and asking
	// for fewer cold copies takes the extra copies back out.
	set.Duration = "5"
	set.ColdCopies = 1
	if err := Generate(ctx, set); err != nil {
		t.Fatal(err)
	}
	if grown := cacheState(t, set.CacheDir); len(grown) <= len(before) {
		t.Errorf("a changed duration reused the cache: %d films cached before and after", len(before))
	}
	if hashFile(t, filepath.Join(set.Out, "Brellowick (2026).mkv")) == hashFile(t, f2) {
		t.Errorf("F2 at a changed duration is the cached film, want a newly made one")
	}
	assertGone(t, filepath.Join(set.Out, "cold", "Brellowick Cold 02 (2026).mkv"))
	assertGone(t, filepath.Join(set.Out, "cold", "Caldrevane Cold 02 (2026).mkv"))
	if _, err := os.Stat(filepath.Join(set.Out, "cold", "Brellowick Cold 01 (2026).mkv")); err != nil {
		t.Errorf("the one asked-for cold copy is gone: %v", err)
	}
}

func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s is still there (%v), want it removed", path, err)
	}
}

// TestMakerArgumentsNameTheFilm checks the cache key's maker's-arguments
// part: the same maker asks the same, a different maker asks differently,
// so editing a maker's encoding cannot reuse the old film.
func TestMakerArgumentsNameTheFilm(t *testing.T) {
	ctx := context.Background()
	direct, err := makerArguments(ctx, "out.mkv", "3", "640x360", 0, func(m *fixturekit.Maker, name, size string) { m.DirectPlay(name, size) })
	if err != nil {
		t.Fatal(err)
	}
	repeat, err := makerArguments(ctx, "out.mkv", "3", "640x360", 0, func(m *fixturekit.Maker, name, size string) { m.DirectPlay(name, size) })
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(repeat) != fmt.Sprint(direct) {
		t.Errorf("the same maker asked differently:\n%v\n%v", direct, repeat)
	}
	conversion, err := makerArguments(ctx, "out.mkv", "3", "640x360", 0, func(m *fixturekit.Maker, name, size string) { m.Conversion(name, size) })
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(conversion) == fmt.Sprint(direct) {
		t.Errorf("a different maker asked the same:\n%v", direct)
	}
	longer, err := makerArguments(ctx, "out.mkv", "4", "640x360", 0, func(m *fixturekit.Maker, name, size string) { m.DirectPlay(name, size) })
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(longer) == fmt.Sprint(direct) {
		t.Errorf("a different length asked the same:\n%v", direct)
	}
}

func assertBeside(t *testing.T, path string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("beside subtitle %s: %v", path, err)
	}
	if len(body) == 0 || !strings.Contains(string(body), "-->") {
		t.Errorf("beside subtitle %s is not an SRT: %q", path, body)
	}
}

func cacheState(t *testing.T, cache string) map[string]int64 {
	t.Helper()
	state := map[string]int64{}
	err := filepath.WalkDir(cache, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		state[path] = info.ModTime().UnixNano()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}
