package subtitles

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// textCue is the text read from one picture of a subtitle track, and when the
// picture is on screen.
type textCue struct {
	startMs, endMs int64
	text           string
}

// cleanText is what Tesseract read from a picture, made fit for a cue: only
// lines with something in them, trimmed, without control characters, and with
// the capital I that Tesseract takes for a bar put back.
func cleanText(raw string) string {
	var lines []string
	for _, line := range strings.Split(strings.ToValidUTF8(raw, ""), "\n") {
		line = strings.TrimSpace(strings.Map(visible, fixBars(line)))
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func visible(r rune) rune {
	switch {
	case r == '\t':
		return ' '
	case unicode.IsControl(r):
		return -1
	}
	return r
}

// fixBars reads a | that touches no letter or digit as the I it is: the faces
// of subtitles draw a capital I as a bar ("| love you", "|'m"), and no text of a
// film has the bar to itself. A bar inside a word is left as read.
func fixBars(line string) string {
	runes := []rune(line)
	fixed := slices.Clone(runes)
	for i, r := range runes {
		if r == '|' && !(i > 0 && isWordRune(runes[i-1])) && !(i+1 < len(runes) && isWordRune(runes[i+1])) {
			fixed[i] = 'I'
		}
	}
	return string(fixed)
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// vttEscape makes text safe in a cue: a cue's text may hold no markup of its
// own, and with > gone it can never hold the arrow that ends a timing line.
var vttEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

const vttHeader = "WEBVTT\n\n"

// vttCue is what a cue takes in a WebVTT file.
func vttCue(cue textCue) string {
	return fmt.Sprintf("%s --> %s\n%s\n\n", vttTime(cue.startMs), vttTime(cue.endMs), vttEscape.Replace(cue.text))
}

// webVTT writes cues, in the order they begin, as a WebVTT file with no style
// of its own: the player decides how the text looks.
func webVTT(cues []textCue) []byte {
	cues = slices.Clone(cues)
	slices.SortStableFunc(cues, func(a, b textCue) int { return cmp.Compare(a.startMs, b.startMs) })
	var file bytes.Buffer
	file.WriteString(vttHeader)
	for _, cue := range cues {
		file.WriteString(vttCue(cue))
	}
	return file.Bytes()
}

func vttTime(ms int64) string {
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3_600_000, ms/60_000%60, ms/1000%60, ms%1000)
}
