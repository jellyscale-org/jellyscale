//go:build integration

package finding_test

import (
	"context"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

// An episode's still is one the enricher cached, and every reading of it says it is immutable.
func TestAnEpisodesStillIsReadAsImmutable(t *testing.T) {
	pool := openPictureDatabase(t)
	ctx := context.Background()
	show, season, episode := titleAt(1), titleAt(2), titleAt(3)
	addTitle(t, pool, show, "show", "Show", nil, nil)
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, season, created) VALUES ($1, 'season', $2, '', 1, 2)`, season, show); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, season, episode, created) VALUES ($1, 'episode', $2, 'One', 1, 1, 3)`, episode, season); err != nil {
		t.Fatal(err)
	}
	key := "metadata/stills/" + episode + "/cached-still-sha.png"
	if _, err := pool.Exec(ctx, `INSERT INTO title_enrichment
			(item_id, provider, still_location, still_key, still_version, still_sha256, still_at)
		VALUES ($1::uuid, 'tmdb', 'made', $2, 'stored-version', 'cached-still-sha', now())`, episode, key); err != nil {
		t.Fatal(err)
	}

	want := collection.PictureFile{Location: "made", Key: key, Version: "cached-still-sha", Immutable: true}
	if got, err := finding.Still(ctx, pool, episode); err != nil || got != want {
		t.Errorf("the still reads %+v, %v, want %+v", got, err, want)
	}
	if enrichment, err := collection.EnrichmentOf(ctx, pool, episode); err != nil || enrichment.Still != want {
		t.Errorf("the enrichment's still reads %+v, %v, want %+v", enrichment.Still, err, want)
	}
}
