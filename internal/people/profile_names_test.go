package people

import (
	"strings"
	"testing"
)

// An account may have the operator's number of people, or the default when none is
// set: a number below 1 sets none, so no one who passes one directly shuts every
// account's additions.
func TestTheMostPeopleAnAccountMayHaveIsTheOperatorsNumberOrTheDefault(t *testing.T) {
	for _, row := range []struct {
		name       string
		configured int
		want       int
	}{
		{"none set", 0, defaultProfileLimit},
		{"a negative number", -3, defaultProfileLimit},
		{"one", 1, 1},
		{"fewer than the default", 6, 6},
		{"more than the default", 25, 25},
	} {
		t.Run(row.name, func(t *testing.T) {
			if got := (Settings{ProfileLimit: row.configured}).profileLimit(); got != row.want {
				t.Fatalf("a limit of %d is %d people, want %d", row.configured, got, row.want)
			}
		})
	}
}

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
		{"mongolian vowel separator only", "\u180e", ""},
		{"unicode language tag only", "\U000E0001", ""},
		{"standalone unicode tags only", "\U000E0020\U000E0067\U000E007F", ""},
		{"mongolian vowel separator inside it", "Ka\u180ete", "Kate"},
		{"unicode language tag inside it", "Ka\U000E0001te", "Kate"},
		{"standalone unicode tags inside it", "Ka\U000E0068\U000E0069te", "Kate"},
		{"england subdivision flag", "Fan " + flagEngland, "Fan " + flagEngland},
		{"scotland subdivision flag", "Fan " + flagScotland, "Fan " + flagScotland},
		{"wales subdivision flag", "Fan " + flagWales, "Fan " + flagWales},
		{"non-RGI tag sequence after black flag", "A\U0001F3F4\U000E0067\U000E0062\U000E0078\U000E0078\U000E0078\U000E007FB", "A\U0001F3F4B"},
		{"a name cut at the limit", strings.Repeat("é", 200), strings.Repeat("é", maxAccountNameRunes)},
		{"a space left at the end by the cut", longName + " " + "bbb", longName},
		{"a joiner left at the end by the cut", longName + "\U0000200d" + "bbb", longName},
		{"a subdivision flag cut mid-tag", strings.Repeat("a", maxAccountNameRunes-4) + flagScotland, strings.Repeat("a", maxAccountNameRunes-4) + "\U0001F3F4"},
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
