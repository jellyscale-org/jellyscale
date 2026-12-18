package config

import (
	"strings"
	"testing"
)

// The claim that holds a person's display name is the one the server has always
// read, name, until the file names another.
func TestTheNameClaimIsNameUntilTheFileNamesAnother(t *testing.T) {
	for _, row := range []struct {
		lines []string
		want  string
	}{
		{nil, "name"},
		{[]string{"identity.nameClaim = preferred_username"}, "preferred_username"},
		{[]string{"identity.nameClaim = https://films.example.test/display_name"}, "https://films.example.test/display_name"},
	} {
		cfg, err := readWith(t, row.lines...)
		if err != nil || cfg.Identity.NameClaim != row.want {
			t.Errorf("%v: claim %q (%v), want %q", row.lines, cfg.Identity.NameClaim, err, row.want)
		}
	}
}

// A claim name is one plain word, as the groups claim's is: one with a space in
// it stops the role at start, naming the setting, its line and what it must be.
func TestABadNameClaimIsRefused(t *testing.T) {
	_, err := readWith(t, "identity.nameClaim = display name")
	if err == nil || !strings.Contains(err.Error(), "Not started: setting identity.nameClaim at line 10") ||
		!strings.Contains(err.Error(), "a plain name with no spaces") {
		t.Errorf("a claim with a space: %v", err)
	}
}

// The claim that holds the email address cannot be the one that names an account,
// whatever its case, so no file makes the address something apps are given.
func TestTheEmailClaimCannotBeTheNameClaim(t *testing.T) {
	for _, claim := range []string{"email", "Email", "EMAIL"} {
		_, err := readWith(t, "identity.nameClaim = "+claim)
		if err == nil || !strings.Contains(err.Error(), "Not started: setting identity.nameClaim at line 10") ||
			!strings.Contains(err.Error(), "never publishes an email address") {
			t.Errorf("the name claim %q: %v", claim, err)
		}
	}
}
