//go:build integration

package playback_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

func TestTraceResolvesFilmsShowsAndEpisodesByFoldedName(t *testing.T) {
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	addItem := func(kind, name string, year int, reason string) string {
		t.Helper()
		id := uuid.NewString()
		nameKey := ""
		if kind != "episode" {
			nameKey = kind + "|" + collection.Fold(name) + "|0|"
			if year != 0 {
				nameKey = kind + "|" + collection.Fold(name) + "|2004|"
			}
		}
		var yearArg any
		if year != 0 {
			yearArg = year
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO items (id, kind, name, year, name_key) VALUES ($1, $2, $3, $4, $5)`,
			id, kind, name, yearArg, nameKey); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO playback_failures (kind, title_id, reason, cause, fix, at)
			 VALUES ('refused', $1, $2, 'cause', 'fix', $3)`,
			id, reason, base); err != nil {
			t.Fatal(err)
		}
		return id
	}

	addItem("film", "Signal: Zero", 2004, "machines-busy")
	addItem("show", "Signal Zero", 2004, "film-gone")
	addItem("episode", "Signal’s Call", 0, "track-not-found")
	addItem("episode", "Café: Dawn", 0, "film-changed")
	addItem("episode", "Part Ⅱ", 0, "machines-too-slow")
	addItem("episode", "二〇二〇年", 0, "data-cap-not-met")
	addItem("episode", "❤️❤️", 0, "rendition-unavailable")

	found, _, err := playbacks.Trace(ctx, pool, "signal zero", base)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 {
		t.Fatalf("Trace(\"signal zero\") found %d failures, want film and show: %+v", len(found), found)
	}
	reasons := map[string]bool{}
	for _, f := range found {
		reasons[f.Reason] = true
	}
	if !reasons["machines-busy"] || !reasons["film-gone"] {
		t.Errorf("Trace(\"signal zero\") reasons = %v, want machines-busy and film-gone", reasons)
	}

	epFound, _, err := playbacks.Trace(ctx, pool, "cafe dawn", base)
	if err != nil {
		t.Fatal(err)
	}
	if len(epFound) != 1 || epFound[0].Reason != "film-changed" || epFound[0].Title != "Café: Dawn" {
		t.Errorf("Trace(\"cafe dawn\") = %+v, want episode Café: Dawn with film-changed", epFound)
	}

	aposFound, _, err := playbacks.Trace(ctx, pool, "signals call", base)
	if err != nil {
		t.Fatal(err)
	}
	if len(aposFound) != 1 || aposFound[0].Reason != "track-not-found" {
		t.Errorf("Trace(\"signals call\") = %+v, want episode Signal's Call with track-not-found", aposFound)
	}

	for _, tc := range []struct {
		query  string
		title  string
		reason string
	}{
		{"part ⅱ", "Part Ⅱ", "machines-too-slow"},
		{"二〇二〇年", "二〇二〇年", "data-cap-not-met"},
		{"❤️❤️", "❤️❤️", "rendition-unavailable"},
	} {
		got, _, err := playbacks.Trace(ctx, pool, tc.query, base)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Title != tc.title || got[0].Reason != tc.reason {
			t.Errorf("Trace(%q) = %+v, want episode %q with %s", tc.query, got, tc.title, tc.reason)
		}
	}

	miss, _, err := playbacks.Trace(ctx, pool, "nothing here", base)
	if err != nil {
		t.Fatal(err)
	}
	if len(miss) != 0 {
		t.Errorf("Trace(\"nothing here\") = %+v, want empty", miss)
	}
}
