package finding

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// Playable is a listed film or episode and the versions its viewer may play.
type Playable struct {
	ID       string // The title a joined one reads as.
	Versions []collection.Version
}

// Playables is what Title answers about the id and versions of each film and
// episode among ids, by the id as asked in lower case, without the versions'
// chapter pictures. Whatever Title would not find, and any show or season, has
// no entry. It reads as often however many ids there are.
func Playables(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, ids []string) (map[string]Playable, error) {
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil || !access.AccountApproved {
		return nil, err
	}
	rows, err := pool.Query(ctx, `WITH RECURSIVE joined AS (
			SELECT id AS asked, id, merged_into FROM items WHERE id = ANY($1::uuid[])
			UNION
			SELECT j.asked, i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
		)
		SELECT j.asked::text, t.id::text
		FROM joined j JOIN items t ON t.id = j.id
		LEFT JOIN items p ON p.id = t.parent_id
		LEFT JOIN items g ON g.id = p.parent_id
		WHERE j.merged_into IS NULL AND t.kind IN ('film', 'episode')
			AND t.hidden_since IS NULL AND p.hidden_since IS NULL AND g.hidden_since IS NULL`, ids)
	if err != nil {
		return nil, err
	}
	listed := map[string]string{}
	var asked, id string
	var titleIDs []string
	_, err = pgx.ForEachRow(rows, []any{&asked, &id}, func() error {
		listed[asked], titleIDs = id, append(titleIDs, id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	allowed, err := filterAllowedTitleIDs(ctx, pool, access, titleIDs)
	if err != nil {
		return nil, err
	}
	versions, err := collection.VersionsOf(ctx, pool, titleIDs)
	if err != nil {
		return nil, err
	}
	if access.Limited {
		titles, readings, err := allowedReadings(ctx, pool, access.ProfileID, titleIDs)
		if err != nil {
			return nil, err
		}
		approved := map[string]bool{}
		for at, title := range titles {
			approved[title+strings.ToLower(readings[at])] = true
		}
		for title, each := range versions {
			kept := each[:0]
			for _, version := range each {
				if approved[title+strings.ToLower(version.ID)] {
					kept = append(kept, version)
				}
			}
			versions[title] = kept
		}
	}
	playables := map[string]Playable{}
	for asked, id := range listed {
		if allowed[id] {
			playables[asked] = Playable{ID: id, Versions: versions[id]}
		}
	}
	return playables, nil
}
