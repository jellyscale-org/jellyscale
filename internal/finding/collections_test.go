package finding

import (
	"slices"
	"strings"
	"testing"
)

func TestCleanCollectionName(t *testing.T) {
	accepted := []struct {
		raw  string
		want string
	}{
		{"Weekend Rewatch", "Weekend Rewatch"},
		{"  Weekend\tRewatch  ", "Weekend Rewatch"},
		{"Line\nBreak", "Line Break"},
		{"\u200BHidden\u202E", "Hidden"},
		{strings.Repeat("é", MaxCollectionNameRunes), strings.Repeat("é", MaxCollectionNameRunes)},
		{strings.Repeat("日", MaxCollectionNameRunes), strings.Repeat("日", MaxCollectionNameRunes)},
		{strings.Repeat("🎬", MaxCollectionNameRunes), strings.Repeat("🎬", MaxCollectionNameRunes)},
	}
	for _, tc := range accepted {
		got, ok := CleanCollectionName(tc.raw)
		if !ok || got != tc.want {
			t.Errorf("CleanCollectionName(%q) = (%q, %t), want (%q, true)", tc.raw, got, ok, tc.want)
		}
	}

	rejected := []string{
		"",
		"   \t\n  ",
		"\u200B\u200C\u200D\uFEFF",
		"\u202E\u2066",
		string([]byte{0xff, 0xfe}),
		strings.Repeat("a", MaxCollectionNameRunes+1),
		strings.Repeat("é", MaxCollectionNameRunes+1),
		strings.Repeat("🎬", MaxCollectionNameRunes+1),
	}
	for _, raw := range rejected {
		if got, ok := CleanCollectionName(raw); ok {
			t.Errorf("CleanCollectionName(%q) accepted as %q, want rejection", raw, got)
		}
	}
}

func TestNormalizeTitleIDs(t *testing.T) {
	const (
		idOne = "5EB97DB7-0E14-4F7E-A883-38F7173F875F"
		idTwo = "0d8c3a52-7b1e-4a4c-9c2f-6f1b2a9d4e11"
	)

	got, ok := normalizeTitleIDs([]string{})
	if !ok || len(got) != 0 {
		t.Fatalf("empty slice: (%v, %t), want ([], true)", got, ok)
	}

	got, ok = normalizeTitleIDs([]string{idOne, idTwo})
	want := []string{strings.ToLower(idOne), idTwo}
	if !ok || !slices.Equal(got, want) {
		t.Fatalf("valid slice: (%v, %t), want (%v, true)", got, ok, want)
	}

	invalid := [][]string{
		nil,
		{"not-a-uuid"},
		{idOne, "bad"},
		{idOne, idOne},
		{idOne, strings.ToLower(idOne)},
	}
	for _, input := range invalid {
		if got, ok := normalizeTitleIDs(input); ok {
			t.Errorf("normalizeTitleIDs(%v) accepted as %v, want rejection", input, got)
		}
	}
}
