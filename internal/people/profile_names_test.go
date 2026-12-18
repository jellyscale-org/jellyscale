package people

import (
	"strings"
	"testing"
)

// A person's name is kept as the list shows it, and a name that is nothing once
// cleaned is refused instead of kept as "".
func TestAProfileNameIsKeptAsTheListShowsItOrRefused(t *testing.T) {
	longName := strings.Repeat("a", maxAccountNameRunes-1)
	for _, row := range []struct {
		name string
		in   string
		want string // "" means refused.
	}{
		{"a plain name", "Kids", "Kids"},
		{"spaces around it", "  Kids \t", "Kids"},
		{"a name of words", "Mum & Dad", "Mum & Dad"},
		{"letters of another script", "José 太郎", "José 太郎"},
		{"a control inside it", "a\x00b", "a b"},
		{"a zero width space inside it", "Ka\U0000200bte", "Kate"},
		{"a soft hyphen inside it", "Ka\U000000adte", "Kate"},
		{"nothing", "", ""},
		{"spaces only", "   ", ""},
		{"a no-break space and an ideographic space only", "\U000000a0\U00003000", ""},
		{"tabs and newlines only", "\t\n\r", ""},
		{"controls only", "\x00\x01\x1b", ""},
		{"zero width and soft hyphen only", "\U0000200b\U00002060\U0000feff\U000000ad", ""},
		{"direction controls only", "\U0000202e\U00002066\U0000200f", ""},
		{"joiners only", "\U0000200d\U0000200c", ""},
		{"a combining mark only", "\U00000301", ""},
		{"a name cut at the limit", strings.Repeat("é", 200), strings.Repeat("é", maxAccountNameRunes)},
		{"a space left at the end by the cut", longName + " " + "bbb", longName},
		{"a joiner left at the end by the cut", longName + "\U0000200d" + "bbb", longName},
	} {
		t.Run(row.name, func(t *testing.T) {
			got, ok := profileName(row.in)
			if ok != (row.want != "") || got != row.want {
				t.Fatalf("profileName(%q) = %q, %v; want %q, %v", row.in, got, ok, row.want, row.want != "")
			}
			if ok && cleanAccountText(got, maxAccountNameRunes) != got {
				t.Fatalf("profileName(%q) = %q, which a list would show as %q", row.in, got, cleanAccountText(got, maxAccountNameRunes))
			}
		})
	}
}
