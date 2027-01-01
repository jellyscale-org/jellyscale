//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
)

// The made location keeps the copies of the pictures titles have, and nothing
// of one that was replaced or whose title is gone.
func TestTheAssetSweepKeepsOnlyTheCopiesOfPicturesTitlesHave(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			e := newAssetEnv(t, tg.fresh(t))
			title := func(hiddenDays int) string {
				id := uuid.NewString()
				var hidden any
				if hiddenDays > 0 {
					hidden = time.Now().Add(-time.Duration(hiddenDays) * 24 * time.Hour)
				}
				e.exec("INSERT INTO items (id, hidden_since) VALUES ($1, $2)", id, hidden)
				return id
			}
			copies := func(file collection.PictureFile) []string {
				keys := []string{file.CopyKey(), file.SizeKey(300, "webp")}
				for _, key := range keys {
					putSized(t, e.st, key, 10)
				}
				return keys
			}
			beside := func(id, version string) collection.PictureFile {
				e.exec("UPDATE items SET picture_location = 'films', picture_key = 'A/poster.jpg', picture_version = $2 WHERE id = $1", id, version)
				return collection.PictureFile{Location: "films", Key: "A/poster.jpg", Version: version}
			}
			provider := func(id, sum string, ageDays int) collection.PictureFile {
				key := "metadata/posters/" + id + "/" + sum
				e.exec(`INSERT INTO title_provider_pictures (item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
					VALUES ($1, 'poster', '/p', 'made', $2, $3, 2, 3, now() - make_interval(days => $4))`, id, key, sum, ageDays)
				return collection.PictureFile{Location: "made", Key: key, Version: sum}
			}

			live := title(0)
			kept := copies(beside(live, "v2"))
			replaced := copies(collection.PictureFile{Location: "films", Key: "A/poster.jpg", Version: "v1"})
			e.exec(`UPDATE items SET next_pictures = '{"poster":{"location":"films","key":"A/new.jpg","version":"n1"}}' WHERE id = $1`, live)
			kept = append(kept, copies(collection.PictureFile{Location: "films", Key: "A/new.jpg", Version: "n1"})...)

			wide := title(0)
			e.exec(`UPDATE items SET wide_location = 'films', wide_key = 'B/fanart.jpg', wide_version = 'v1',
				wide_width = 2, wide_height = 1, wide_lettering = false WHERE id = $1`, wide)
			kept = append(kept, copies(collection.PictureFile{Location: "films", Key: "B/fanart.jpg", Version: "v1"})...)
			kept = append(kept, copies(provider(title(0), "aa", 1))...)
			expired := copies(provider(title(0), "bb", 152))

			episode := title(0)
			e.exec(`INSERT INTO title_enrichment (item_id, provider, still_location, still_key, still_version, still_sha256, still_at)
				VALUES ($1, 'tmdb', 'made', 'metadata/stills/x/y', 'cc', 'cc', now())`, episode)
			kept = append(kept, copies(collection.PictureFile{Location: "made", Key: "metadata/stills/x/y", Version: "cc"})...)

			kept = append(kept, copies(beside(title(10), "recent"))...)
			gone := title(31)
			longHidden := copies(beside(gone, "old"))

			putSized(t, e.st, "artwork/notes.txt", 10)
			if err := e.worker().Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			e.expect(append(kept, "artwork/notes.txt"), true, "a picture a title has, and a file the server did not make")
			e.expect(append(append(replaced, expired...), longHidden...), false, "a replaced, expired or long hidden title's picture")
		})
	}
}
