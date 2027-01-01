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
func Search(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, query, from string, limit int) (FoundPage, error) {
	if limit < 1 || limit > MaxLimit {
		return FoundPage{}, ErrInvalid
	}
	term, err := searchTerm(query)
	if err != nil {
		return FoundPage{}, err
	}
	// A query of no letter or digit finds nothing and so has no page after the
	// first: no cursor of it is one the server gave.
	if term == "" {
		if from != "" {
			return FoundPage{}, ErrInvalid
		}
		return FoundPage{Entries: []Found{}}, nil
	}
	order := searchOrder(term)
	var at position
	if from != "" {
		if at, err = decode(from, searchSort, order, ""); err != nil {
			return FoundPage{}, err
		}
	}
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil {
		return FoundPage{}, err
	}
	if !access.AccountApproved {
		return FoundPage{Entries: []Found{}}, nil
	}
	way := directions["asc"]
	values := []any{term, query}
	statement := `WITH wanted AS MATERIALIZED (SELECT NULLIF(btrim(` + foldSQL("$2::text") + `), '') AS person)
		SELECT ` + qualifiedColumns + `, items.kind, matched.tier
		FROM items
		LEFT JOIN title_enrichment enrich ON enrich.item_id = items.id
		CROSS JOIN wanted
		CROSS JOIN LATERAL (SELECT ` + rank + ` AS tier) AS matched
		WHERE items.kind IN ('film', 'show') AND items.hidden_since IS NULL AND items.merged_into IS NULL AND matched.tier IS NOT NULL`
	if access.Limited {
		values = append(values, access.ProfileID)
		p := fmt.Sprintf("$%d", len(values))
		statement += fmt.Sprintf(" AND ((items.kind = 'film' AND %s) OR (items.kind = 'show' AND %s))",
			filmAllowedSQL("items.id", p), showVisibleSQL("items.id", p))
	}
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
	var ids []string
	for _, each := range found[:min(len(found), limit)] {
		ids = append(ids, each.entry.ID)
	}
	formats, err := pictureFormats(ctx, pool, access, viewer.MaxPicture, ids)
	if err != nil {
		return FoundPage{}, err
	}
	page := FoundPage{Entries: []Found{}}
	for index, each := range found {
		if index == limit {
			page.Next, err = each.cursor(searchSort, order, "")
			return page, err
		}
		each.entry.Poster = each.poster.Digest()
		each.entry.PictureFormats = formats[each.entry.ID]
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
// accents, no capitals, a sigma that is the one letter it is at the end of a
// word and inside it, and a space for each run of what is no letter or digit.
func foldSQL(text string) string {
	return `regexp_replace(replace(lower(regexp_replace(normalize(` + text + `, NFD), '[\u0300-\u036f''\u2019]', '', 'g') COLLATE "pg_unicode_fast"), 'ς', 'σ')
		COLLATE "pg_unicode_fast", '[^[:alnum:]]+', ' ', 'g')`
}

// names are the names of a title's facts, one row each: its director's, which
// the enricher joins with commas, and its cast members'. A fact of any other
// shape than the enricher stores holds no name, and is never an error.
const names = `SELECT director AS name FROM string_to_table(
			CASE WHEN jsonb_typeof(facts->'director') = 'string' THEN facts->>'director' END, ', ') AS director
		UNION ALL
		SELECT member #>> '{}' FROM jsonb_array_elements(
			CASE WHEN jsonb_typeof(facts->'cast') = 'array' THEN facts->'cast' END) AS member
		WHERE jsonb_typeof(member) = 'string'`

// qualifiedColumns mirrors finding.columns with explicit items. qualifiers so
// queries that join title_enrichment avoid ambiguous column names.
const qualifiedColumns = `items.id::text AS shown_id, items.name, NULLIF(items.label, '') AS shown_label, items.year,
	COALESCE(items.sort_name, '') AS read_name, left(items.label, 40) COLLATE "C" AS label_key, items.added_order,
	COALESCE(items.picture_location, '') AS poster_location, COALESCE(items.picture_key, '') AS poster_key,
	COALESCE(items.picture_version, '') AS poster_version,
	COALESCE(items.wide_location, ''), COALESCE(items.wide_key, ''), COALESCE(items.wide_version, ''),
	COALESCE(items.wide_width, 0), COALESCE(items.wide_height, 0), COALESCE(items.wide_lettering, false)`

// rank is the tier a title is found at, NULL where it is not found. Manual
// matches store their folded display name in enrich.search_name so search
// reflects overrides immediately without changing items.name_key.
var rank = fmt.Sprintf(`CASE
		WHEN COALESCE(enrich.search_name, split_part(items.name_key, '|', 2)) = $1 THEN %d
		WHEN starts_with(COALESCE(enrich.search_name, split_part(items.name_key, '|', 2)), $1) THEN %d
		WHEN strpos(' ' || COALESCE(enrich.search_name, split_part(items.name_key, '|', 2)), ' ' || $1) > 0 THEN %d
		WHEN EXISTS (SELECT 1 FROM title_enrichment CROSS JOIN LATERAL (%s) AS person
			WHERE item_id = items.id AND strpos(' ' || %s, ' ' || wanted.person) > 0) THEN %d
	END`, tierName, tierStart, tierWord, names, foldSQL("person.name"), tierPerson)
