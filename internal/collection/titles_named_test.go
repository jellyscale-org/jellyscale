package collection

import (
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"
)

func TestEpisodeMatchClauseSelectsStrategyByFoldedContent(t *testing.T) {
	tests := []struct {
		name         string
		input        string
		wantContains string
		wantArg      string
	}{
		{
			name:         "plain latin words",
			input:        "Trace Tide",
			wantContains: `= btrim(regexp_replace(`,
			wantArg:      "trace tide",
		},
		{
			name:         "accented and punctuated title",
			input:        "Café: O’Brien",
			wantContains: `= btrim(regexp_replace(`,
			wantArg:      "cafe obrien",
		},
		{
			name:         "digits only",
			input:        "2049",
			wantContains: `= btrim(regexp_replace(`,
			wantArg:      "2049",
		},
		{
			name:         "non-latin mark only",
			input:        " \u0940 ",
			wantContains: `strpos(`,
			wantArg:      norm.NFD.String("\u0940"),
		},
		{
			name:         "punctuation only",
			input:        "...",
			wantContains: `lower(name COLLATE "pg_unicode_fast") = $2`,
			wantArg:      "...",
		},
		{
			name:         "combining accent only",
			input:        "\u0301",
			wantContains: `lower(name COLLATE "pg_unicode_fast") = $2`,
			wantArg:      "\u0301",
		},
		{
			name:         "whitespace only",
			input:        "   ",
			wantContains: `lower(name COLLATE "pg_unicode_fast") = $2`,
			wantArg:      "   ",
		},
		{
			name:         "empty",
			input:        "",
			wantContains: `lower(name COLLATE "pg_unicode_fast") = $2`,
			wantArg:      "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clause, arg := episodeMatchClause(fold(tc.input))
			if !strings.Contains(clause, tc.wantContains) {
				t.Errorf("episodeMatchClause(fold(%q)) clause = %q, want substring %q", tc.input, clause, tc.wantContains)
			}
			if arg != tc.wantArg {
				t.Errorf("episodeMatchClause(fold(%q)) arg = %q, want %q", tc.input, arg, tc.wantArg)
			}
		})
	}
}
