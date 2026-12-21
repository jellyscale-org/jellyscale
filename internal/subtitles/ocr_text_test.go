package subtitles

import (
	"strings"
	"testing"
)

func TestCleanText(t *testing.T) {
	for _, c := range []struct{ name, raw, want string }{
		{"a bar that is a capital I", "| love you", "I love you"},
		{"a bar before an apostrophe", "|'m fine", "I'm fine"},
		{"a bar after a comma", "Hello, |'m Bob", "Hello, I'm Bob"},
		{"a bar between words", "you | me", "you I me"},
		{"a bar in brackets", "(|)", "(I)"},
		{"two bars", "||", "II"},
		{"a bar at the end of a line", "so am |\nyes", "so am I\nyes"},
		{"a bar inside a word is left", "a|b", "a|b"},
		{"a bar before a letter is left", "|t's", "|t's"},
		{"a bar after a digit is left", "5|", "5|"},
		{"a bar between letters of another script", "и|я", "и|я"},
		{"blank lines go", "one\n\n \n\ntwo\n", "one\ntwo"},
		{"lines are trimmed", "  one  \n\ttwo\t", "one\ntwo"},
		{"a tab between words is a space", "a\tb", "a b"},
		{"control characters go", "a\x00b\r\n\x0cc", "ab\nc"},
		{"bytes that are not text go", "a\xffb", "ab"},
		{"nothing", "", ""},
		{"a page of nothing", " \n\x0c\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := cleanText(c.raw); got != c.want {
				t.Fatalf("cleanText(%q) = %q, want %q", c.raw, got, c.want)
			}
		})
	}
}

func TestWebVTT(t *testing.T) {
	cues := []textCue{
		{startMs: 3_723_004, endMs: 3_724_000, text: "later"},
		{startMs: 0, endMs: 999, text: "first\nof two lines"},
		{startMs: 3_723_004, endMs: 3_725_000, text: "begins as the other does"},
	}
	want := "WEBVTT\n\n" +
		"00:00:00.000 --> 00:00:00.999\nfirst\nof two lines\n\n" +
		"01:02:03.004 --> 01:02:04.000\nlater\n\n" +
		"01:02:03.004 --> 01:02:05.000\nbegins as the other does\n\n"
	if got := string(webVTT(cues)); got != want {
		t.Fatalf("webVTT =\n%q\nwant\n%q", got, want)
	}
	if cues[0].text != "later" {
		t.Fatalf("the caller's cues were sorted: %+v", cues)
	}
	if got := string(webVTT(nil)); got != "WEBVTT\n\n" {
		t.Fatalf("webVTT of no cues = %q", got)
	}
}

func TestWebVTTKeepsTheTextOfACueFromEndingItOrBecomingMarkup(t *testing.T) {
	file := string(webVTT([]textCue{{startMs: 1000, endMs: 2000, text: "Tom & Jerry <i>--> x"}}))
	if want := "Tom &amp; Jerry &lt;i&gt;--&gt; x\n"; !strings.Contains(file, want) {
		t.Fatalf("file = %q, want the text escaped as %q", file, want)
	}
	if arrows := strings.Count(file, "-->"); arrows != 1 {
		t.Fatalf("file = %q holds %d arrows, want only the one of the timing line", file, arrows)
	}
}
