// Package subtitles turns a text subtitle track inside a media file into the
// formats clients ask for, reading the file once per track.
package subtitles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"jellyscale/internal/mediatool"
)

const ticksPerSecond = 10_000_000

// Track is one extracted subtitle track, in each format. ffmpeg writes them in
// one pass over the file, so a request for any format costs one read of it
// between them.
type Track struct {
	VTT, SRT, ASS string
}

// ErrBadFile means ffmpeg or the checks before it rejected the file itself, so
// reading the same file again gives the same answer. A failure that is not the
// file's (a store that didn't answer, a timeout, no ffmpeg) is not this.
var ErrBadFile = errors.New("the file can't be read as subtitles")

// Extract reads stream index of input, a path or URL, and converts it.
func Extract(ctx context.Context, input string, index int) (Track, error) {
	tracks, err := ExtractAll(ctx, input, []int{index})
	return tracks[index], err
}

// ExtractAll reads streams indexes of input in one run of ffmpeg, so the file
// is read once whatever the number of tracks.
func ExtractAll(ctx context.Context, input string, indexes []int) (map[int]Track, error) {
	return extractAll(ctx, input, indexes, 0, nil)
}

// extractConfined is Extract of a subtitle file, which is whatever somebody put
// beside a film: ffmpeg decides what it is by its content, not its name, and is
// kept from every format that names other files.
func extractConfined(ctx context.Context, path string) (Track, error) {
	tracks, err := extractAll(ctx, path, []int{0}, 0, nil, mediatool.Confined(path, mediatool.SubtitleFormats)...)
	return tracks[0], err
}

// extractAll is ExtractAll with a stall limit (see mediatool.Options); zero is none.
// confinement are the input options, none for a film's own tracks.
func extractAll(ctx context.Context, input string, indexes []int, stall time.Duration, progress func() int64, confinement ...string) (map[int]Track, error) {
	dir, err := os.MkdirTemp("", "subtitles-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	args := []string{"-nostdin", "-v", "error"}
	args = append(args, confinement...)
	args = append(args, "-i", input)
	for _, index := range indexes {
		for _, ext := range []string{"vtt", "srt", "ass"} {
			args = append(args, "-map", "0:"+strconv.Itoa(index), filepath.Join(dir, fmt.Sprintf("%d-track.%s", index, ext)))
		}
	}
	if err := runFFmpegStalling(ctx, args, stall, progress); err != nil {
		return nil, err
	}
	tracks := map[int]Track{}
	for _, index := range indexes {
		var track Track
		for ext, text := range map[string]*string{"vtt": &track.VTT, "srt": &track.SRT, "ass": &track.ASS} {
			data, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d-track.%s", index, ext)))
			if err != nil {
				return nil, err
			}
			*text = string(data)
		}
		tracks[index] = track
	}
	return tracks, nil
}

// runFFmpeg runs ffmpeg and says whether it did what it was asked.
func runFFmpeg(ctx context.Context, args []string) error {
	return runFFmpegStalling(ctx, args, 0, nil)
}

// runFFmpegStalling is runFFmpeg that ends ffmpeg once it makes no progress for
// stall (zero: never), with an error that is ErrStalled.
func runFFmpegStalling(ctx context.Context, args []string, stall time.Duration, progress func() int64) error {
	// A file cut short makes ffmpeg complain and exit 0, with whatever it had
	// read, so any output at all means the tracks can't be trusted.
	res, err := mediatool.Run(ctx, "ffmpeg", args, mediatool.Options{Output: mediatool.AnyOutputIsFailure, Stall: stall, Progress: progress, Background: true})
	if err == nil {
		return nil
	}
	if errors.Is(err, mediatool.ErrStalled) {
		return fmt.Errorf("ffmpeg: %w", err)
	}
	cause, text := errors.Unwrap(err), strings.TrimSpace(string(res.Combined)) // No cause for a complaint at exit 0.
	if !mediatool.FileFailure(err) {
		return fmt.Errorf("ffmpeg: %v: %s", cause, text)
	}
	return fmt.Errorf("%w: ffmpeg: %v: %s", ErrBadFile, cause, text)
}

// Encode and Decode are how a Track is kept in a store: one object, so a
// reader never sees half of it.
func (t Track) Encode() io.Reader {
	data, _ := json.Marshal(t)
	return bytes.NewReader(data)
}

func Decode(r io.Reader) (Track, error) {
	var t Track
	err := json.NewDecoder(r).Decode(&t)
	return t, err
}

// Render returns the track in a format ("vtt", "srt", "ass" or "js") with every
// cue moved earlier by shift ticks, none going below zero, as a client does to
// start a track part-way in. ok is false for any other format.
func (t Track) Render(format string, shift int64) (body, contentType string, ok bool) {
	switch format {
	case "vtt":
		return shiftCues(t.VTT, shift), "text/vtt", true
	case "srt":
		return shiftCues(t.SRT, shift), "application/x-subrip", true
	case "ass":
		return shiftCues(t.ASS, shift), "text/x-ssa", true
	case "js":
		data, _ := json.Marshal(map[string]any{"TrackEvents": events(shiftCues(t.VTT, shift))})
		return string(data), "application/json", true
	}
	return "", "", false
}

// Within is the track with only the cues that touch the window from start to
// end ticks, both ends included as Jellyfin 12.4 does; end 0 is no end. The
// ASS text, which only a burn-in reads, is left whole.
func (t Track) Within(start, end int64) Track {
	t.VTT, t.SRT = cuesWithin(t.VTT, start, end), cuesWithin(t.SRT, start, end)
	return t
}

func cuesWithin(text string, start, end int64) string {
	blocks := strings.Split(text, "\n\n")
	kept := blocks[:0]
	for _, block := range blocks {
		for _, line := range strings.Split(block, "\n") {
			times := clock.FindAllStringSubmatch(line, 2)
			if !strings.Contains(line, "-->") || len(times) != 2 {
				continue
			}
			from, ok1 := parseClock(times[0])
			to, ok2 := parseClock(times[1])
			if ok1 && ok2 && (to < start || end > 0 && from > end) {
				block = ""
			}
			break
		}
		if block != "" {
			kept = append(kept, block)
		}
	}
	return strings.Join(kept, "\n\n")
}

// WithTimeMap adds to WebVTT the line that tells a player its times are the
// video's, not counted from the start of the piece (what an HLS segment needs).
func WithTimeMap(vtt string) string {
	return strings.Replace(vtt, "WEBVTT\n", "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n", 1)
}

// Delay moves every cue of ASS text later by seconds.
func Delay(ass string, seconds float64) string {
	return shiftCues(ass, -int64(seconds*ticksPerSecond))
}

// clock matches 00:00:02.000 in WebVTT and SubRip (which writes a comma) and
// 0:00:02.00 in ASS. ffmpeg's WebVTT leaves the hours out below one hour, as
// 00:02.000.
var clock = regexp.MustCompile(`(?:(\d+):)?(\d\d):(\d\d)([.,])(\d+)`)

// shiftCues moves the time of every cue earlier by shift ticks. It also gives
// WebVTT times their hours, as Jellyfin's do, whatever the shift.
func shiftCues(text string, shift int64) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		switch {
		case strings.Contains(line, "-->"):
			lines[i] = shiftClocks(line, shift)
		case strings.HasPrefix(line, "Dialogue:"):
			// The start and end are the second and third fields; the text may
			// hold anything after them.
			if parts := strings.SplitN(line, ",", 4); len(parts) == 4 {
				lines[i] = shiftClocks(strings.Join(parts[:3], ","), shift) + "," + parts[3]
			}
		}
	}
	return strings.Join(lines, "\n")
}

func shiftClocks(line string, shift int64) string {
	return clock.ReplaceAllStringFunc(line, func(match string) string {
		p := clock.FindStringSubmatch(match)
		ticks, ok := parseClock(p)
		if !ok {
			return match
		}
		digits := len(p[5])
		unit := int64(ticksPerSecond) / pow10(digits)
		whole := max(ticks-shift, 0) / unit // In the fraction's unit, 1/1000 s or 1/100 s.
		perSecond := pow10(digits)
		seconds := whole / perSecond
		hourWidth := len(p[1]) // ASS writes one digit, WebVTT two.
		if p[1] == "" {
			hourWidth = 2
		}
		return fmt.Sprintf("%0*d:%02d:%02d%s%0*d", hourWidth, seconds/3600, seconds/60%60, seconds%60, p[4], digits, whole%perSecond)
	})
}

// parseClock reads the groups of clock as ticks.
func parseClock(p []string) (int64, bool) {
	var n [4]int64
	for i, text := range []string{p[1], p[2], p[3], p[5]} {
		if text == "" { // No hours.
			continue
		}
		v, err := strconv.ParseInt(text, 10, 64)
		if err != nil || len(p[5]) > 7 {
			return 0, false
		}
		n[i] = v
	}
	seconds := (n[0]*60+n[1])*60 + n[2]
	return seconds*ticksPerSecond + n[3]*(ticksPerSecond/pow10(len(p[5]))), true
}

func pow10(n int) int64 {
	result := int64(1)
	for range n {
		result *= 10
	}
	return result
}

type event struct {
	Id                                   string
	Text                                 string
	StartPositionTicks, EndPositionTicks int64
}

// events reads SubRip into the shape jellyfin-web renders: one per cue.
func events(srt string) []event {
	list := []event{}
	for _, block := range strings.Split(strings.ReplaceAll(srt, "\r\n", "\n"), "\n\n") {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		for i, line := range lines {
			times := clock.FindAllStringSubmatch(line, 2)
			if !strings.Contains(line, "-->") || len(times) != 2 {
				continue
			}
			start, ok1 := parseClock(times[0])
			end, ok2 := parseClock(times[1])
			if ok1 && ok2 {
				list = append(list, event{strconv.Itoa(len(list) + 1), strings.Join(lines[i+1:], "\n"), start, end})
			}
			break
		}
	}
	return list
}
