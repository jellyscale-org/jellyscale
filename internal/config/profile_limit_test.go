package config

import (
	"strings"
	"testing"
)

// The profile limit is a whole number of people, and 0, which the people domain
// reads as its own default, where the file does not set it.
func TestTheProfileLimitIsReadAsAWholeNumberOfPeople(t *testing.T) {
	for value, want := range map[string]int{"1": 1, "6": 6, "10": 10, "250": 250, "2147483647": 2147483647} {
		cfg, err := readWith(t, "people.profileLimit = "+value)
		if err != nil || cfg.PeopleProfileLimit != want {
			t.Errorf("%s: limit %d (%v), want %d", value, cfg.PeopleProfileLimit, err, want)
		}
	}
	if cfg, err := readWith(t); err != nil || cfg.PeopleProfileLimit != 0 {
		t.Errorf("unset: limit %d (%v), want 0, the default", cfg.PeopleProfileLimit, err)
	}
}

// A value that is no whole number above 0 stops the role at start, naming the
// setting, its line and what it must be.
func TestABadProfileLimitIsRefused(t *testing.T) {
	for _, value := range []string{"0", "-1", "-3", "1.5", "2.0", "six", "6 people", "1e3", "2147483648", "99999999999999999999"} {
		_, err := readWith(t, "people.profileLimit = "+value)
		if err == nil || !strings.Contains(err.Error(), "Not started: setting people.profileLimit at line 10") ||
			!strings.Contains(err.Error(), "a whole number of people above 0") {
			t.Errorf("%q: %v", value, err)
		}
	}
}

// The limit may be set once only, as every setting.
func TestTheProfileLimitCannotBeSetTwice(t *testing.T) {
	_, err := readWith(t, "people.profileLimit = 2", "people.profileLimit = 3")
	if err == nil || !strings.Contains(err.Error(), "setting people.profileLimit is set again at line 11") {
		t.Errorf("a repeated limit: %v", err)
	}
}
