package finding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// MaxQueryRunes is the longest query a search takes, in characters.
const MaxQueryRunes = 100

// searchSort is the sort a search's cursors name.
const searchSort = "search"

// A title is found at the best of these, and listed by it before the rest.
const (
	tierName   = iota // The name is the query.
	tierStart         // The name starts with the query.
	tierWord          // A later word of the name starts with the query.
	tierPerson        // A word of the director's or a cast member's name starts with the query.
	lastTier   = tierPerson
)

// Found is a film or a show a search found.
type Found struct {
	Kind Kind
	Entry
}

// FoundPage is a part of what a search found.
type FoundPage struct {
	Entries []Found
	Next    string // The cursor of the first entry after the page, "" at the end.
}

// Search is one page of the films and shows a query finds, those it names best
// first and by name within them: by the title's name, which is compared as the
// catalogue compares names, and by the name of its director or of a cast member
// the title has facts of. It reads what is stored, and no provider.
func Search(ctx context.Context, pool *pgxpool.Pool, _ Viewer, query, from string, limit int) (FoundPage, error) {
	if limit < 1 || limit > MaxLimit {
		return FoundPage{}, ErrInvalid
	}
	term, err := searchTerm(query)
	if err != nil {
		return FoundPage{}, err
	}
	order := searchOrder(term)
	var at position
	if from != "" {
		if at, err = decode(from, searchSort, order); err != nil {
			return FoundPage{}, err
		}
	}
	if term == "" {
		return FoundPage{Entries: []Found{}}, nil
	}
	way := directions["asc"]
	values := []any{term, query}
	statement := `WITH wanted AS MATERIALIZED (SELECT NULLIF(btrim(` + foldSQL("$2::text") + `), '') AS person)
		SELECT ` + columns + `, kind, matched.tier
		FROM items CROSS JOIN wanted CROSS JOIN LATERAL (SELECT ` + rank + ` AS tier) AS matched
		WHERE kind IN ('film', 'show') AND hidden_since IS NULL AND merged_into IS NULL AND matched.tier IS NOT NULL`
	if from != "" {
		var names, places []string
		for _, each := range at.keys(searchSort, way) {
			values = append(values, each.value)
			names = append(names, each.column)
			places = append(places, fmt.Sprintf("$%d", len(values)))
		}
		statement += fmt.Sprintf(" AND (%s) %s (%s)", strings.Join(names, ", "), way.atOrPast, strings.Join(places, ", "))
	}
	// One more than the page says where the next one starts.
	values = append(values, limit+1)
	statement += fmt.Sprintf(" ORDER BY %s LIMIT $%d", orderBy(position{}.keys(searchSort, way), way), len(values))

	rows, err := pool.Query(ctx, statement, values...)
	if err != nil {
		return FoundPage{}, err
	}
	var found []row
	var next row
	_, err = pgx.ForEachRow(rows, append(next.targets(), &next.kind, &next.at.Tier), func() error {
		found = append(found, next)
		next = row{}
		return nil
	})
	if err != nil {
		return FoundPage{}, err
	}
	if err := addProviderPictures(ctx, pool, found[:min(len(found), limit)]); err != nil {
		return FoundPage{}, err
	}
	page := FoundPage{Entries: []Found{}}
	for index, each := range found {
		if index == limit {
			page.Next, err = each.cursor(searchSort, order)
			return page, err
		}
		each.entry.Poster = each.poster.Digest()
		page.Entries = append(page.Entries, Found{Kind: each.kind, Entry: each.entry})
	}
	return page, nil
}

// searchTerm is what a query looks for: its text as the catalogue compares
// names, so that each start of a name, as it is typed, is a start of the name as
// it is stored. A query with no letter or digit looks for nothing, "".
func searchTerm(query string) (string, error) {
	if !utf8.ValidString(query) || utf8.RuneCountInString(query) > MaxQueryRunes ||
		strings.TrimSpace(query) == "" || strings.IndexFunc(query, unicode.IsControl) >= 0 {
		return "", ErrInvalid
	}
	term := collection.Fold(query)
	if strings.IndexFunc(term, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0 {
		return "", nil
	}
	return term, nil
}

// searchOrder is the order the cursors of a query name: its own, so that no
// cursor of another query is taken for one of this.
func searchOrder(term string) string {
	sum := sha256.Sum256([]byte(term))
	return hex.EncodeToString(sum[:8])
}

// foldSQL is a text as collection.Fold folds a name, but for the capitals of
// every script, which Unicode's rules, and not the database's locale, lower: no
// accents, no capitals, and a space for each run of what is no letter or digit.
// A control character, which no query holds, is kept to bound names.
func foldSQL(text string) string {
	return `regexp_replace(lower(regexp_replace(normalize(` + text + `, NFD), '[\u0300-\u036f''\u2019]', '', 'g') COLLATE "pg_unicode_fast")
		COLLATE "pg_unicode_fast", '[^[:alnum:]\x01]+', ' ', 'g')`
}

// peopleText is the names of a title's facts: its director, then its cast, each
// name ended by a control character so that no query is found across two. Facts
// of any other shape than the enricher stores give less text, never an error.
const peopleText = `' ' || replace(coalesce(facts->>'director', ''), ', ', E'\x01 ') || E'\x01 '
	|| replace(regexp_replace(coalesce(facts->>'cast', ''), '^\["|"\]$', '', 'g'), '", "', E'\x01 ')`

// rank is the tier a title is found at, NULL where it is not found. The name is
// read as the catalogue stored it, folded; the people are as the provider gave
// them, and folded as the query is. The query is text and never a pattern.
var rank = fmt.Sprintf(`CASE
		WHEN split_part(name_key, '|', 2) = $1 THEN %d
		WHEN starts_with(split_part(name_key, '|', 2), $1) THEN %d
		WHEN strpos(' ' || split_part(name_key, '|', 2), ' ' || $1) > 0 THEN %d
		WHEN EXISTS (SELECT 1 FROM title_enrichment WHERE item_id = items.id
			AND strpos(%s, ' ' || wanted.person) > 0) THEN %d
	END`, tierName, tierStart, tierWord, foldSQL(peopleText), tierPerson)
