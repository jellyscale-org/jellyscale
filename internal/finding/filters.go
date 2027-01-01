package finding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"jellyscale/internal/library"
	"jellyscale/internal/people"
)

const (
	// MaxFilterValues bounds how many values one repeatable filter accepts.
	MaxFilterValues = 32
	// MaxGenreRunes bounds one genre filter value in Unicode code points.
	MaxGenreRunes = 200
)

// Filters narrows a films or shows list and its letter jumps. Different fields
// are ANDed; multiple values within Genres, AudioLanguages, or SubtitleLanguages
// are ORed.
type Filters struct {
	Genres            []string
	Watched           *bool
	AudioLanguages    []string
	SubtitleLanguages []string
}

// Facets lists the filter values present in the whole unfiltered list.
type Facets struct {
	Genres            []string
	AudioLanguages    []string
	SubtitleLanguages []string
}

type canonicalFilter struct {
	Genres            []string `json:"g,omitempty"`
	Watched           *bool    `json:"w,omitempty"`
	AudioLanguages    []string `json:"a,omitempty"`
	SubtitleLanguages []string `json:"s,omitempty"`
}

func (filters Filters) empty() bool {
	return len(filters.Genres) == 0 && filters.Watched == nil &&
		len(filters.AudioLanguages) == 0 && len(filters.SubtitleLanguages) == 0
}

// cleanFilters validates and canonicalizes filter values and returns a stable
// cursor fingerprint ("" when unfiltered).
func cleanFilters(raw Filters) (Filters, string, error) {
	genres, err := cleanGenres(raw.Genres)
	if err != nil {
		return Filters{}, "", err
	}
	audio, err := cleanLanguages(raw.AudioLanguages)
	if err != nil {
		return Filters{}, "", err
	}
	subs, err := cleanLanguages(raw.SubtitleLanguages)
	if err != nil {
		return Filters{}, "", err
	}
	var watched *bool
	if raw.Watched != nil {
		w := *raw.Watched
		watched = &w
	}
	clean := Filters{
		Genres:            genres,
		Watched:           watched,
		AudioLanguages:    audio,
		SubtitleLanguages: subs,
	}
	if clean.empty() {
		return clean, "", nil
	}
	encoded, err := json.Marshal(canonicalFilter{
		Genres:            clean.Genres,
		Watched:           clean.Watched,
		AudioLanguages:    clean.AudioLanguages,
		SubtitleLanguages: clean.SubtitleLanguages,
	})
	if err != nil {
		return Filters{}, "", err
	}
	sum := sha256.Sum256(encoded)
	return clean, hex.EncodeToString(sum[:8]), nil
}

func cleanGenres(values []string) ([]string, error) {
	if len(values) > MaxFilterValues {
		return nil, ErrInvalid
	}
	if len(values) == 0 {
		return nil, nil
	}
	// Use full Unicode casing (matching PostgreSQL pg_unicode_fast lower()) so
	// mappings like Turkish İ and word-final Greek Σ agree between Go and SQL.
	lower := cases.Lower(language.Und)
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return nil, ErrInvalid
		}
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || utf8.RuneCountInString(trimmed) > MaxGenreRunes {
			return nil, ErrInvalid
		}
		out = append(out, lower.String(trimmed))
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func cleanLanguages(values []string) ([]string, error) {
	if len(values) > MaxFilterValues {
		return nil, ErrInvalid
	}
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		base := baseFilterLanguage(value)
		if base == "" {
			return nil, ErrInvalid
		}
		out = append(out, base)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func isExcludedFilterLanguage(code string) bool {
	switch code {
	case "", "und", "zxx", "mul", "mis", "zzz":
		return true
	}
	return false
}

// baseFilterLanguage normalizes a BCP-47 or ISO-639 tag to its lower-case
// ISO 639-3 base code, returning "" for empty, invalid, undetermined, or
// non-single-language values.
func baseFilterLanguage(raw string) string {
	if !utf8.ValidString(raw) || strings.TrimSpace(raw) == "" {
		return ""
	}
	normalized := library.NormalizeLanguage(raw)
	if normalized == "" {
		return ""
	}
	base, _, _ := strings.Cut(normalized, "-")
	if isExcludedFilterLanguage(base) {
		return ""
	}
	return base
}

// excludedLangSQL matches isExcludedFilterLanguage.
const excludedLangSQL = `('', 'und', 'zxx', 'mul', 'mis', 'zzz')`

func baseLangSQL(expr string) string {
	return `lower(split_part(btrim(` + expr + `), '-', 1))`
}

func trackPredicateSQL(kind, alias string) string {
	base := alias + `->>'kind' = '` + kind + `' AND NOT COALESCE((` + alias + `->>'unreadable')::boolean, false)`
	if kind == "subtitle" {
		base += ` AND (COALESCE((` + alias + `->>'text')::boolean, false) OR COALESCE((` + alias + `->>'image')::boolean, false))`
	}
	return base
}

func copyHasLangSQL(copyAlias, kind, param string) string {
	embeddedCheck := trackPredicateSQL(kind, "t") +
		` AND jsonb_typeof(t->'language') = 'string'` +
		` AND ` + baseLangSQL("t->>'language'") + ` = ANY(` + param + `::text[])`
	embedded := `(jsonb_typeof(` + copyAlias + `.tracks->'tracks') = 'array' AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(` + copyAlias + `.tracks->'tracks') AS t
			WHERE ` + embeddedCheck + `
		))`
	if kind != "subtitle" {
		return embedded
	}
	// Playback delivers only text subtitles from files beside a copy, never beside
	// audio or picture subtitles.
	sidecarCheck := `t->>'kind' = 'subtitle' AND NOT COALESCE((t->>'unreadable')::boolean, false)` +
		` AND COALESCE((t->>'text')::boolean, false)` +
		` AND jsonb_typeof(t->'language') = 'string'` +
		` AND ` + baseLangSQL("t->>'language'") + ` = ANY(` + param + `::text[])`
	return `(
		` + embedded + `
		OR EXISTS (
			SELECT 1 FROM side_files sf
			JOIN readings sr ON sr.id = sf.reading_id
			WHERE sf.media_source_id = ` + copyAlias + `.id
				AND sf.checked_token IS NOT NULL
				AND sr.state = 'read'
				AND jsonb_typeof(sr.tracks->'tracks') = 'array'
				AND EXISTS (
					SELECT 1 FROM jsonb_array_elements(sr.tracks->'tracks') AS t
					WHERE ` + sidecarCheck + `
				)
		)
	)`
}

func itemHasGenreSQL(itemExpr, param string) string {
	return `EXISTS (
		SELECT 1 FROM title_enrichment te
		WHERE te.item_id = ` + itemExpr + `
			AND jsonb_typeof(te.facts->'genres') = 'array'
			AND EXISTS (
				SELECT 1 FROM jsonb_array_elements(te.facts->'genres') AS g
				WHERE jsonb_typeof(g) = 'string'
					AND lower(btrim(g #>> '{}') COLLATE "pg_unicode_fast") COLLATE "C" = ANY(
						ARRAY(SELECT lower(val COLLATE "pg_unicode_fast") COLLATE "C" FROM unnest(` + param + `::text[]) AS val)
					)
			)
	)`
}

// regularEpisodesSQL matches listed regular episodes (season > 0) of the show
// row aliased as items.
const regularEpisodesSQL = `FROM items r
	JOIN items e ON e.parent_id = r.id
	WHERE r.parent_id = items.id AND r.kind = 'season' AND r.season > 0
		AND r.hidden_since IS NULL AND r.merged_into IS NULL
		AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL`

// regularEpisodesFor returns the FROM/WHERE fragment matching listed regular
// episodes (season > 0) of the show row aliased as items, narrowed to episodes
// allowed for profileParam when non-empty.
func regularEpisodesFor(profileParam string) string {
	sql := regularEpisodesSQL
	if profileParam != "" {
		sql += " AND " + episodeAllowedSQL("e.id", "r.id", "COALESCE(r.season, 0)", "items.id", profileParam)
	}
	return sql
}

// appendFilterClauses appends SQL predicates for filters to clauses and their
// bind arguments to values. When watched=true and watchedIDs is empty, the
// returned empty flag tells callers to return an empty answer without querying.
func appendFilterClauses(kind Kind, filters Filters, watchedIDs []string, profileParam string, clauses []string, values []any) (outClauses []string, outValues []any, empty bool) {
	regEps := regularEpisodesFor(profileParam)
	if filters.Watched != nil {
		if *filters.Watched {
			if len(watchedIDs) == 0 {
				return nil, nil, true
			}
			values = append(values, watchedIDs)
			p := fmt.Sprintf("$%d", len(values))
			if kind == Films {
				clauses = append(clauses, "items.id = ANY("+p+"::uuid[])")
			} else {
				clauses = append(clauses,
					"EXISTS (SELECT 1 "+regEps+")"+
						" AND NOT EXISTS (SELECT 1 "+regEps+" AND e.id NOT IN (SELECT unnest("+p+"::uuid[])))")
			}
		} else if len(watchedIDs) > 0 {
			// When watchedIDs is empty, every listed film or show is unwatched.
			values = append(values, watchedIDs)
			p := fmt.Sprintf("$%d", len(values))
			if kind == Films {
				clauses = append(clauses, "items.id NOT IN (SELECT unnest("+p+"::uuid[]))")
			} else {
				clauses = append(clauses,
					"(NOT EXISTS (SELECT 1 "+regEps+")"+
						" OR EXISTS (SELECT 1 "+regEps+" AND e.id NOT IN (SELECT unnest("+p+"::uuid[]))))")
			}
		}
	}

	if len(filters.Genres) > 0 {
		values = append(values, filters.Genres)
		p := fmt.Sprintf("$%d", len(values))
		if kind == Films {
			clauses = append(clauses, itemHasGenreSQL("items.id", p))
		} else {
			clauses = append(clauses,
				"("+itemHasGenreSQL("items.id", p)+
					" OR EXISTS (SELECT 1 "+regEps+" AND "+itemHasGenreSQL("e.id", p)+"))")
		}
	}

	if len(filters.AudioLanguages) > 0 || len(filters.SubtitleLanguages) > 0 {
		var langChecks []string
		if len(filters.AudioLanguages) > 0 {
			values = append(values, filters.AudioLanguages)
			langChecks = append(langChecks, copyHasLangSQL("c", "audio", fmt.Sprintf("$%d", len(values))))
		}
		if len(filters.SubtitleLanguages) > 0 {
			values = append(values, filters.SubtitleLanguages)
			langChecks = append(langChecks, copyHasLangSQL("c", "subtitle", fmt.Sprintf("$%d", len(values))))
		}
		cond := strings.Join(langChecks, " AND ")
		if kind == Films {
			copyFilter := ""
			if profileParam != "" {
				copyFilter = " AND " + filmAllowedCopySQL("c", "items.id", profileParam)
			}
			clauses = append(clauses,
				"EXISTS (SELECT 1 FROM checked_sources c WHERE c.item_id = items.id AND c.state IN ('present', 'held') AND c.reading_state = 'read'"+copyFilter+" AND "+cond+")")
		} else {
			copyFilter := ""
			if profileParam != "" {
				copyFilter = " AND " + episodeAllowedCopySQL("c", "e.id", "r.id", "COALESCE(r.season, 0)", "items.id", profileParam)
			}
			clauses = append(clauses,
				"EXISTS (SELECT 1 "+regEps+
					" AND EXISTS (SELECT 1 FROM checked_sources c WHERE c.item_id = e.id AND c.state IN ('present', 'held') AND c.reading_state = 'read'"+copyFilter+" AND "+cond+"))")
		}
	}

	return clauses, values, false
}

// ListFacets returns the genres, audio languages, and subtitle languages
// present in the whole unfiltered Films or Shows list visible to viewer.
func ListFacets(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, kind Kind) (Facets, error) {
	if kind != Films && kind != Shows {
		return Facets{}, ErrInvalid
	}
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil {
		return Facets{}, err
	}
	if !access.AccountApproved {
		return Facets{Genres: []string{}, AudioLanguages: []string{}, SubtitleLanguages: []string{}}, nil
	}
	genres, err := listFacetGenres(ctx, pool, access, kind)
	if err != nil {
		return Facets{}, err
	}
	audio, subs, err := listFacetLanguages(ctx, pool, access, kind)
	if err != nil {
		return Facets{}, err
	}
	return Facets{Genres: genres, AudioLanguages: audio, SubtitleLanguages: subs}, nil
}

func listFacetGenres(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, kind Kind) ([]string, error) {
	var args []any
	var targetCTE string
	if kind == Films {
		targetCTE = `SELECT id FROM items WHERE kind = 'film' AND hidden_since IS NULL AND merged_into IS NULL`
		if access.Limited {
			args = append(args, access.ProfileID)
			targetCTE += ` AND ` + filmAllowedSQL("items.id", "$1")
		}
	} else {
		showCond := ""
		epCond := ""
		if access.Limited {
			args = append(args, access.ProfileID)
			showCond = ` AND ` + showVisibleSQL("s.id", "$1")
			epCond = ` AND ` + episodeAllowedSQL("e.id", "r.id", "COALESCE(r.season, 0)", "s.id", "$1")
		}
		// An allowed episode already makes its show visible. Asking again on the
		// episodes would check the whole show once for each of them.
		targetCTE = `SELECT s.id FROM items s WHERE s.kind = 'show' AND s.hidden_since IS NULL AND s.merged_into IS NULL` + showCond + `
			UNION
			SELECT e.id FROM items s
			JOIN items r ON r.parent_id = s.id AND r.kind = 'season' AND r.season > 0 AND r.hidden_since IS NULL AND r.merged_into IS NULL
			JOIN items e ON e.parent_id = r.id AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
			WHERE s.kind = 'show' AND s.hidden_since IS NULL AND s.merged_into IS NULL` + epCond
	}
	statement := `WITH target AS (` + targetCTE + `),
		raw_genres AS (
			SELECT DISTINCT btrim(g #>> '{}') AS name
			FROM target t
			JOIN title_enrichment te ON te.item_id = t.id
			CROSS JOIN LATERAL jsonb_array_elements(
				CASE WHEN jsonb_typeof(te.facts->'genres') = 'array' THEN te.facts->'genres' ELSE '[]'::jsonb END
			) AS g
			WHERE jsonb_typeof(g) = 'string' AND btrim(g #>> '{}') <> ''
		),
		dedup AS (
			SELECT DISTINCT ON (lower(name COLLATE "pg_unicode_fast") COLLATE "C")
				name,
				lower(name COLLATE "pg_unicode_fast") COLLATE "C" AS folded
			FROM raw_genres
			ORDER BY lower(name COLLATE "pg_unicode_fast") COLLATE "C", name COLLATE "C"
		)
		SELECT name FROM dedup ORDER BY folded, name COLLATE "C"`
	rows, err := pool.Query(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	genres, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if genres == nil {
		genres = []string{}
	}
	return genres, nil
}

func listFacetLanguages(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, kind Kind) (audio, subs []string, err error) {
	var args []any
	var targetCTE string
	var copyAccessFilter string
	if kind == Films {
		targetCTE = `SELECT id FROM items WHERE kind = 'film' AND hidden_since IS NULL AND merged_into IS NULL`
		if access.Limited {
			args = append(args, access.ProfileID)
			targetCTE += ` AND ` + filmAllowedSQL("items.id", "$1")
			copyAccessFilter = ` AND ` + filmAllowedCopySQL("c", "t.id", "$1")
		}
	} else {
		epCond := ""
		if access.Limited {
			args = append(args, access.ProfileID)
			epCond = ` AND ` + episodeAllowedSQL("e.id", "r.id", "COALESCE(r.season, 0)", "s.id", "$1")
			copyAccessFilter = ` AND ` + episodeAllowedCopySQL("c", "t.id", "t.season_id", "t.season_num", "t.show_id", "$1")
		}
		targetCTE = `SELECT e.id, r.id AS season_id, COALESCE(r.season, 0) AS season_num, s.id AS show_id FROM items s
			JOIN items r ON r.parent_id = s.id AND r.kind = 'season' AND r.season > 0 AND r.hidden_since IS NULL AND r.merged_into IS NULL
			JOIN items e ON e.parent_id = r.id AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
			WHERE s.kind = 'show' AND s.hidden_since IS NULL AND s.merged_into IS NULL` + epCond
	}
	statement := `WITH target AS (` + targetCTE + `),
		copies AS (
			SELECT c.id, c.reading_id
			FROM target t
			JOIN checked_sources c ON c.item_id = t.id
			WHERE c.state IN ('present', 'held') AND c.reading_state = 'read'` + copyAccessFilter + `
		),
		embedded_readings AS (
			SELECT DISTINCT reading_id AS id FROM copies
		),
		sidecar_readings AS (
			SELECT DISTINCT sf.reading_id AS id
			FROM copies c
			JOIN side_files sf ON sf.media_source_id = c.id
			JOIN readings sr ON sr.id = sf.reading_id
			WHERE sf.checked_token IS NOT NULL AND sr.state = 'read'
		)
		SELECT DISTINCT t->>'kind' AS kind, ` + baseLangSQL("t->>'language'") + ` AS lang
		FROM embedded_readings ri
		JOIN readings r ON r.id = ri.id
		CROSS JOIN LATERAL jsonb_array_elements(
			CASE WHEN jsonb_typeof(r.tracks->'tracks') = 'array' THEN r.tracks->'tracks' ELSE '[]'::jsonb END
		) AS t
		WHERE jsonb_typeof(t->'language') = 'string'
			AND ` + baseLangSQL("t->>'language'") + ` NOT IN ` + excludedLangSQL + `
			AND (
				(` + trackPredicateSQL("audio", "t") + `)
				OR (` + trackPredicateSQL("subtitle", "t") + `)
			)
		UNION
		SELECT DISTINCT 'subtitle' AS kind, ` + baseLangSQL("t->>'language'") + ` AS lang
		FROM sidecar_readings ri
		JOIN readings r ON r.id = ri.id
		CROSS JOIN LATERAL jsonb_array_elements(
			CASE WHEN jsonb_typeof(r.tracks->'tracks') = 'array' THEN r.tracks->'tracks' ELSE '[]'::jsonb END
		) AS t
		WHERE jsonb_typeof(t->'language') = 'string'
			AND ` + baseLangSQL("t->>'language'") + ` NOT IN ` + excludedLangSQL + `
			AND t->>'kind' = 'subtitle'
			AND NOT COALESCE((t->>'unreadable')::boolean, false)
			AND COALESCE((t->>'text')::boolean, false)
		ORDER BY kind, lang`
	rows, err := pool.Query(ctx, statement, args...)
	if err != nil {
		return nil, nil, err
	}
	audio, subs = []string{}, []string{}
	var trackKind, lang string
	_, err = pgx.ForEachRow(rows, []any{&trackKind, &lang}, func() error {
		switch trackKind {
		case "audio":
			audio = append(audio, lang)
		case "subtitle":
			subs = append(subs, lang)
		}
		return nil
	})
	return audio, subs, err
}
