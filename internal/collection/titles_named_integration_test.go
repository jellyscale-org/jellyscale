//go:build integration

package collection_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/testenv/servertest"
)

func openCollectionTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

type seededTitle struct {
	id      string
	kind    string
	name    string
	nameKey string
}

func seedTitle(t *testing.T, pool *pgxpool.Pool, kind, name string, year int, label string) seededTitle {
	t.Helper()
	id := uuid.NewString()
	nameKey := ""
	if kind != "episode" {
		if label != "" {
			label = collection.Fold(label)
		}
		nameKey = fmt.Sprintf("%s|%s|%d|%s", kind, collection.Fold(name), year, label)
	}
	var yearArg any
	if year != 0 {
		yearArg = year
	}
	_, err := pool.Exec(context.Background(),
		`INSERT INTO items (id, kind, name, year, name_key) VALUES ($1, $2, $3, $4, $5)`,
		id, kind, name, yearArg, nameKey)
	if err != nil {
		t.Fatal(err)
	}
	return seededTitle{id: id, kind: kind, name: name, nameKey: nameKey}
}

func TestTitlesNamedMatchesFilmsShowsSeasonsAndEpisodes(t *testing.T) {
	ctx := context.Background()
	pool := openCollectionTestDB(t)

	filmOld := seedTitle(t, pool, "film", "Harbor Light", 1998, "")
	filmRemake := seedTitle(t, pool, "film", "Harbor: Light!", 2022, "")
	show := seedTitle(t, pool, "show", "Harbor Light", 2015, "")
	season := seedTitle(t, pool, "season", "Harbor Light", 0, "")
	ep := seedTitle(t, pool, "episode", "Harbor’s Light", 0, "")
	epMatch := seedTitle(t, pool, "episode", "Harbor Light", 0, "")
	other := seedTitle(t, pool, "episode", "Harbor Lights", 0, "")

	// Hidden and merged titles stay matched just as the catalogue keeps them.
	hiddenFilm := seedTitle(t, pool, "film", "Harbor Light", 2001, "")
	if _, err := pool.Exec(ctx, `UPDATE items SET hidden_since = now() WHERE id = $1`, hiddenFilm.id); err != nil {
		t.Fatal(err)
	}
	mergedFilm := seedTitle(t, pool, "film", "Harbor Light", 2003, "")
	if _, err := pool.Exec(ctx, `UPDATE items SET merged_into = $2 WHERE id = $1`, mergedFilm.id, filmOld.id); err != nil {
		t.Fatal(err)
	}

	got, err := collection.TitlesNamed(ctx, pool, "  harbor   light ")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)

	want := []string{filmOld.id, filmRemake.id, show.id, season.id, epMatch.id, hiddenFilm.id, mergedFilm.id}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("TitlesNamed(\"harbor light\") = %v, want %v", got, want)
	}
	if slices.Contains(got, ep.id) {
		t.Errorf("TitlesNamed(\"harbor light\") unexpectedly matched %s (Harbor’s Light)", ep.id)
	}
	if slices.Contains(got, other.id) {
		t.Errorf("TitlesNamed(\"harbor light\") unexpectedly matched %s (Harbor Lights)", other.id)
	}

	// Misses return empty.
	miss, err := collection.TitlesNamed(ctx, pool, "No Such Title")
	if err != nil {
		t.Fatal(err)
	}
	if len(miss) != 0 {
		t.Errorf("TitlesNamed(\"No Such Title\") = %v, want empty", miss)
	}
}

func TestTitlesNamedMatchesUnicodeFoldingOracleOnEpisodes(t *testing.T) {
	ctx := context.Background()
	pool := openCollectionTestDB(t)

	names := []string{
		"Café",
		"e\u0301clair",
		"Éclair",
		"O'Brien",
		"O’Brien",
		"OBrien",
		"Lantern: Dusk",
		"  Lantern   Dusk  ",
		"ΛΥΣΣΙΟΣ",
		"λυσσιοσ",
		"λυσσιος",
		"Strauß",
		"STRAUẞ",
		"İstanbul",
		"istanbul",
		"foo\u0940bar",
		"foo bar",
		" \u0940 ",
		"\u0940",
		"٣",
		"2049",
		"C++",
		"C",
		"...",
		"?!",
		"—",
		"''",
		"\u0301",
		"   ",
		"",
		"Part Ⅱ",
		"二〇二〇年",
		"❤️❤️",
	}
	seeded := make([]seededTitle, 0, len(names))
	for _, name := range names {
		seeded = append(seeded, seedTitle(t, pool, "episode", name, 0, ""))
	}

	queries := append(slices.Clone(names),
		"cafe", "eclair", "obrien", "lantern dusk",
		"Σ", "σ", "ς", "strauß", "foo\u0940bar", "foo bar", "\u0940",
		"part ⅱ",
	)
	for _, query := range queries {
		folded := collection.Fold(query)
		var want []string
		for _, item := range seeded {
			if collection.Fold(item.name) == folded {
				want = append(want, item.id)
			}
		}
		slices.Sort(want)

		got, err := collection.TitlesNamed(ctx, pool, query)
		if err != nil {
			t.Fatalf("TitlesNamed(%q): %v", query, err)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("TitlesNamed(%q) (fold=%q) = %v, want %v", query, folded, got, want)
		}
	}
}
