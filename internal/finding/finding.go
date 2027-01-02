// Package finding reads titles for a viewer: the Films and Shows lists, where
// each first letter starts in them, and one title's details.
package finding

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/people"
	"jellyscale/internal/place"
	"jellyscale/internal/spec"
)

// MaxLimit is the largest page of a list.
const MaxLimit = 200

// ErrInvalid is a sort, order, limit or cursor this server won't accept.
var ErrInvalid = errors.New("invalid list request")

// ErrListChanged is a cursor that names a place in an order this server no longer lists in.
var ErrListChanged = errors.New("the list's order changed")

// Viewer is who titles are read for: an account, the profile whose history
// is theirs, and the signed-in device making the request. When Access is
// non-nil it carries the account approval and profile limitedness already read
// from shared storage for this request, avoiding a redundant lookup.
type Viewer struct {
	AccountID, ProfileID, DeviceID string
	Access                         *people.AccessState
	MaxPicture                     spec.Box // The server's largest picture, zero for none.
}

// Kind is what a list holds.
type Kind string

const (
	Films Kind = "film"
	Shows Kind = "show"
)

// Query asks for one page of a list.
type Query struct {
	Sort    string // name, year or added.
	Order   string // asc or desc.
	From    string // The cursor the page starts at, "" for the start of the list.
	Limit   int
	Filters Filters
}

// Entry is a title as a list holds it.
type Entry struct {
	ID      string
	Name    string
	Label   *string // The cut or part; nil for none.
	Year    *int    // nil for none.
	Poster  string  // The digest of the title's poster, "" for none.
	Wide    collection.WidePicture
	Watched *bool // Set for films when read for a profile.
	// PictureFormats is set for films in lists, nil when none is known.
	PictureFormats []PictureFormat
}

// Page is a part of a list.
type Page struct {
	Entries []Entry
	Next    string // The cursor of the first entry after the page, "" at the end.
}

// Letter is where the titles under one first letter start.
type Letter struct {
	Letter string // #, A to Z, or other.
	From   string
}

// direction is how an order reads its keys. An undated title's year reads as
// undated, which puts it last.
type direction struct {
	keyword  string
	atOrPast string
	undated  int32
}

var directions = map[string]direction{
	"asc":  {keyword: "ASC", atOrPast: ">=", undated: 10000},
	"desc": {keyword: "DESC", atOrPast: "<=", undated: 0},
}

var sorts = []string{"name", "year", "added"}

// Only the start of a label orders titles, which bounds a cursor. labelKey is
// written as the indexes have it.
const (
	labelRunes = 40
	labelKey   = `left(label, 40) COLLATE "C"`
)

// key is a column a list is ordered by, and a position's value of it.
type key struct {
	column string
	value  any
}

// keys are a sort's columns, each as an index of the migrations has it.
func (at position) keys(sort string, way direction) []key {
	year := at.Year
	if year == 0 {
		year = way.undated
	}
	byName := key{"sort_name", at.Name}
	byYear := key{fmt.Sprintf("COALESCE(year, %d)", way.undated), year}
	byLabel := key{labelKey, at.Label}
	byID := key{"id", at.ID}
	switch sort {
	case "year":
		return []key{byYear, byName, byLabel, byID}
	case "added":
		return []key{{"added_order", at.Added}, byID}
	case searchSort:
		return []key{{"matched.tier", at.Tier}, byName, byYear, byLabel, byID}
	}
	return []key{byName, byYear, byLabel, byID}
}

func orderBy(keys []key, way direction) string {
	var columns []string
	for _, each := range keys {
		columns = append(columns, each.column+" "+way.keyword)
	}
	return strings.Join(columns, ", ")
}

// listed is the titles of a kind that a list holds. The kind is written into the
// statement, never taken from a request, so that the partial indexes serve it.
func listed(kind Kind) string {
	return fmt.Sprintf("kind = '%s' AND hidden_since IS NULL AND merged_into IS NULL", kind)
}

// The id is renamed, so that ORDER BY id means the column and its index.
const columns = `id::text AS shown_id, name, NULLIF(label, '') AS shown_label, year,
	COALESCE(sort_name, '') AS read_name, ` + labelKey + ` AS label_key, added_order,
	COALESCE(picture_location, '') AS poster_location, COALESCE(picture_key, '') AS poster_key,
	COALESCE(picture_version, '') AS poster_version, ` + wideColumns

// wideColumns reads a title's wide picture, zero for none, as wideTargets takes
// it. Its names have no alias: only a statement over items alone may use it.
const wideColumns = `COALESCE(wide_location, ''), COALESCE(wide_key, ''), COALESCE(wide_version, ''),
	COALESCE(wide_width, 0), COALESCE(wide_height, 0), COALESCE(wide_lettering, false)`

func wideTargets(wide *collection.WidePicture) []any {
	return []any{&wide.Location, &wide.Key, &wide.Version, &wide.Width, &wide.Height, &wide.Lettering}
}

// row is a listed title with the position a cursor names it by.
type row struct {
	entry  Entry
	at     position
	poster collection.PictureFile
	kind   Kind // What a search found; a list holds one kind.
}

func (found *row) targets() []any {
	return append([]any{&found.entry.ID, &found.entry.Name, &found.entry.Label, &found.entry.Year,
		&found.at.Name, &found.at.Label, &found.at.Added,
		&found.poster.Location, &found.poster.Key, &found.poster.Version}, wideTargets(&found.entry.Wide)...)
}

// cursor names where the title is in a sort, order and filter set.
func (found row) cursor(sort, order, filter string) (string, error) {
	at := position{Sort: cursorSort(sort, filter), Order: order, ID: found.entry.ID}
	if sort == "added" {
		at.Added = found.at.Added
		return at.encode()
	}
	at.Rule, at.Name, at.Label, at.Tier = collection.SortRule, found.at.Name, found.at.Label, found.at.Tier
	if found.entry.Year != nil {
		at.Year = int32(*found.entry.Year)
	}
	return at.encode()
}

// List is one page of the viewer's films or shows.
func List(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, kind Kind, query Query) (Page, error) {
	way, known := directions[query.Order]
	if !known || !slices.Contains(sorts, query.Sort) || query.Limit < 1 || query.Limit > MaxLimit {
		return Page{}, ErrInvalid
	}
	filters, filterHash, err := cleanFilters(query.Filters)
	if err != nil {
		return Page{}, err
	}
	if query.From != "" {
		if _, err := decode(query.From, query.Sort, query.Order, filterHash); err != nil {
			return Page{}, err
		}
	}
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil {
		return Page{}, err
	}
	if !access.AccountApproved {
		return Page{Entries: []Entry{}}, nil
	}
	var values []any
	var clauses []string
	if query.From != "" {
		at, err := decode(query.From, query.Sort, query.Order, filterHash)
		if err != nil {
			return Page{}, err
		}
		var names, places []string
		for _, each := range at.keys(query.Sort, way) {
			values = append(values, each.value)
			names = append(names, each.column)
			places = append(places, fmt.Sprintf("$%d", len(values)))
		}
		clauses = append(clauses, fmt.Sprintf("(%s) %s (%s)", strings.Join(names, ", "), way.atOrPast, strings.Join(places, ", ")))
	}
	var profileParam string
	if access.Limited {
		values = append(values, access.ProfileID)
		profileParam = fmt.Sprintf("$%d", len(values))
		if kind == Films {
			clauses = append(clauses, filmAllowedSQL("items.id", profileParam))
		} else {
			clauses = append(clauses, showVisibleSQL("items.id", profileParam))
		}
	}
	var watchedIDs []string
	if filters.Watched != nil && access.ProfileID != "" {
		watchedIDs, err = place.WatchedTitleIDs(ctx, pool, access.ProfileID)
		if err != nil {
			return Page{}, err
		}
	}
	var empty bool
	clauses, values, empty = appendFilterClauses(kind, filters, watchedIDs, profileParam, clauses, values)
	if empty {
		return Page{Entries: []Entry{}}, nil
	}
	statement := "SELECT " + columns + " FROM items WHERE " + listed(kind)
	if len(clauses) > 0 {
		statement += " AND " + strings.Join(clauses, " AND ")
	}
	// One more than the page says where the next one starts.
	values = append(values, query.Limit+1)
	statement += fmt.Sprintf(" ORDER BY %s LIMIT $%d", orderBy(position{}.keys(query.Sort, way), way), len(values))

	rows, err := pool.Query(ctx, statement, values...)
	if err != nil {
		return Page{}, err
	}
	var found []row
	var next row
	_, err = pgx.ForEachRow(rows, next.targets(), func() error {
		found = append(found, next)
		next = row{}
		return nil
	})
	if err != nil {
		return Page{}, err
	}
	if err := addProviderPictures(ctx, pool, found[:min(len(found), query.Limit)]); err != nil {
		return Page{}, err
	}
	var states map[string]place.State
	var formats map[string][]PictureFormat
	if kind == Films && len(found) > 0 {
		ids := make([]string, 0, min(len(found), query.Limit))
		for _, each := range found[:min(len(found), query.Limit)] {
			ids = append(ids, each.entry.ID)
		}
		if formats, err = pictureFormats(ctx, pool, access, viewer.MaxPicture, ids); err != nil {
			return Page{}, err
		}
		if access.ProfileID != "" {
			states, err = place.States(ctx, pool, access.ProfileID, ids)
			if err != nil {
				return Page{}, err
			}
		}
	}
	page := Page{Entries: []Entry{}}
	for index, each := range found {
		if index == query.Limit {
			page.Next, err = each.cursor(query.Sort, query.Order, filterHash)
			return page, err
		}
		each.entry.Poster = each.poster.Digest()
		each.entry.PictureFormats = formats[each.entry.ID]
		if kind == Films && states != nil {
			watched := states[strings.ToLower(each.entry.ID)].Watched
			each.entry.Watched = &watched
		}
		page.Entries = append(page.Entries, each.entry)
	}
	return page, nil
}

// addProviderPictures applies provider pictures for a page: filling missing
// kinds on automatic matches and overriding local pictures on hand-picked ones.
func addProviderPictures(ctx context.Context, pool *pgxpool.Pool, page []row) error {
	ids := make([]string, len(page))
	for i, each := range page {
		ids[i] = each.entry.ID
	}
	sets, err := providerPictures(ctx, pool, ids)
	if err != nil {
		return err
	}
	for place := range page {
		sets[page[place].entry.ID].fill(&page[place].poster, &page[place].entry.Wide)
	}
	return nil
}

// letterGroups are the first letters in ascending name order.
var letterGroups = strings.Fields("# A B C D E F G H I J K L M N O P Q R S T U V W X Y Z other")

// Letters says where each first letter that holds a matching title starts in
// the list by name, in the order asked for.
func Letters(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, kind Kind, order string, rawFilters Filters) ([]Letter, error) {
	way, known := directions[order]
	if !known {
		return nil, ErrInvalid
	}
	filters, filterHash, err := cleanFilters(rawFilters)
	if err != nil {
		return nil, err
	}
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil {
		return nil, err
	}
	if !access.AccountApproved {
		return []Letter{}, nil
	}
	var watchedIDs []string
	if filters.Watched != nil && access.ProfileID != "" {
		watchedIDs, err = place.WatchedTitleIDs(ctx, pool, access.ProfileID)
		if err != nil {
			return nil, err
		}
	}
	groups := slices.Clone(letterGroups)
	if order == "desc" {
		slices.Reverse(groups)
	}
	values := []any{groups}
	var clauses []string
	var profileParam string
	if access.Limited {
		values = append(values, access.ProfileID)
		profileParam = fmt.Sprintf("$%d", len(values))
		if kind == Films {
			clauses = append(clauses, filmAllowedSQL("items.id", profileParam))
		} else {
			clauses = append(clauses, showVisibleSQL("items.id", profileParam))
		}
	}
	clauses, values, empty := appendFilterClauses(kind, filters, watchedIDs, profileParam, clauses, values)
	if empty {
		return []Letter{}, nil
	}
	where := listed(kind) + " AND sort_group = wanted.letter"
	if len(clauses) > 0 {
		where += " AND " + strings.Join(clauses, " AND ")
	}
	// One index probe for each group.
	statement := fmt.Sprintf(`SELECT wanted.letter, first.* FROM unnest($1::text[]) WITH ORDINALITY AS wanted(letter, place)
		CROSS JOIN LATERAL (SELECT %s FROM items WHERE %s ORDER BY %s LIMIT 1) AS first
		ORDER BY wanted.place`, columns, where, orderBy(position{}.keys("name", way), way))
	rows, err := pool.Query(ctx, statement, values...)
	if err != nil {
		return nil, err
	}
	letters := []Letter{}
	var letter string
	var first row
	_, err = pgx.ForEachRow(rows, append([]any{&letter}, first.targets()...), func() error {
		from, err := first.cursor("name", order, filterHash)
		if err != nil {
			return err
		}
		letters = append(letters, Letter{Letter: letter, From: from})
		first = row{}
		return nil
	})
	return letters, err
}
