package collection

import (
	"context"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/unicode/norm"
)

// TitlesNamed are the IDs of every title whose folded name matches name: a
// film, show or season by its stored name key, and an episode by its own name
// folded the same way (an episode's key names its show, not it).
func TitlesNamed(ctx context.Context, pool *pgxpool.Pool, name string) ([]string, error) {
	folded := fold(name)
	clause, arg := episodeMatchClause(folded)
	rows, err := pool.Query(ctx, `SELECT id::text, kind, name FROM items
		WHERE (kind <> 'episode' AND split_part(name_key, '|', 2) = $1)
			OR (kind = 'episode' AND `+clause+`)`, folded, arg)
	if err != nil {
		return nil, err
	}
	var ids []string
	var id, kind, storedName string
	_, err = pgx.ForEachRow(rows, []any{&id, &kind, &storedName}, func() error {
		// SQL narrows episodes with a coarser fold so no match is missed; confirm
		// exact equality with fold() here.
		if kind != kindEpisode || fold(storedName) == folded {
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}

// episodeMatchClause builds a SQL predicate over items.name that matches every
// episode row where fold(name) == folded (and may include extra rows when SQL's
// Unicode fold is coarser than fold()).
func episodeMatchClause(folded string) (clause, arg string) {
	switch {
	case strings.ContainsFunc(folded, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }):
		return episodeFoldSQL("name") + " = " + episodeFoldSQL("$2::text"), folded
	case strings.ContainsFunc(folded, func(r rune) bool { return unicode.IsMark(r) && (r < 0x300 || r > 0x36f) }):
		return `strpos(lower(normalize(name, NFD) COLLATE "pg_unicode_fast"), $2) > 0`, norm.NFD.String(folded)
	default:
		return `lower(name COLLATE "pg_unicode_fast") = $2`, folded
	}
}

// episodeFoldSQL folds a name in PostgreSQL with Unicode collation, mapping
// final sigma to medial sigma so case folding agrees with fold() as a superset.
func episodeFoldSQL(expr string) string {
	return `btrim(regexp_replace(replace(lower(regexp_replace(normalize(` + expr + `, NFD), '[\u0300-\u036f''\u2019]', '', 'g') COLLATE "pg_unicode_fast"), 'ς', 'σ') COLLATE "pg_unicode_fast", '[^[:alnum:]]+', ' ', 'g'))`
}
