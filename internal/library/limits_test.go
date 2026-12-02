package library

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// A name is kept whole up to the limit, and past it is cut at a character
// boundary, valid, and reported.
func TestANameIsCutToAKiBAtACharacterAndTheCutIsReported(t *testing.T) {
	if name, cut := cutName("Opening"); name != "Opening" || cut {
		t.Errorf("a short name is %q, cut %v; want it kept", name, cut)
	}
	long := strings.Repeat("é", 1500)
	name, cut := cutName(long)
	if !cut || len(name) > maxNameBytes || !utf8.ValidString(name) || !strings.HasPrefix(long, name) {
		t.Errorf("a long name is %d bytes, cut %v, valid %v; want the first KiB of it", len(name), cut, utf8.ValidString(name))
	}
	if name, cut := cutName("a\x00b"); name != "a" || cut {
		t.Errorf("a name with NUL is %q, cut %v; want \"a\"", name, cut)
	}
	if name, cut := cutName("a\xffb"); name != "a\uFFFDb" || cut {
		t.Errorf("invalid text is %q, cut %v; want it made valid", name, cut)
	}
}
