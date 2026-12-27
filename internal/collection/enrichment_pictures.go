package collection

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
)

const (
	// ProviderPictureDays is how long after its download a provider picture is
	// still given to viewers. The provider's terms allow six months, and the
	// made sweep, which keeps its own copy of this figure, removes the object a
	// day later.
	ProviderPictureDays = 150

	// pictureRenewal is the age at which the next refresh downloads a provider
	// picture again, so a picture is renewed long before it expires.
	pictureRenewal = 30 * 24 * time.Hour
)

// storedPicture is a cached provider picture as its row names it; the zero
// value is none.
type storedPicture struct {
	path      string
	key       string
	fetchedAt time.Time
}

// syncPictures makes a film's or show's cached provider poster and wide
// picture follow what the provider names now. It runs before the title's facts
// are stored, so a made location that cannot hold a picture backs the title off
// like any other failure. When recordChanged is true, an unavailable new image
// drops the previous record's picture instead of keeping it.
func (enricher *Enricher) syncPictures(ctx context.Context, itemID string, result providerResult, recordChanged bool) error {
	rows, err := enricher.Pool.Query(ctx, `SELECT kind, provider_path, key, fetched_at
		FROM title_provider_pictures WHERE item_id = $1::uuid`, itemID)
	if err != nil {
		return err
	}
	defer rows.Close()
	stored := map[string]storedPicture{}
	for rows.Next() {
		var kind string
		var picture storedPicture
		if err := rows.Scan(&kind, &picture.path, &picture.key, &picture.fetchedAt); err != nil {
			return err
		}
		stored[kind] = picture
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := enricher.syncPicture(ctx, itemID, "poster", "posters", result.PosterPath, stored["poster"], enricher.client.image, recordChanged); err != nil {
		return err
	}
	return enricher.syncPicture(ctx, itemID, "wide", "backdrops", result.BackdropPath, stored["wide"], enricher.client.backdrop, recordChanged)
}

func (enricher *Enricher) syncPicture(ctx context.Context, itemID, kind, folder, wanted string, stored storedPicture, download func(context.Context, string) (stillBytes, error), recordChanged bool) error {
	if wanted == "" {
		return enricher.dropPicture(ctx, itemID, kind, stored)
	}
	if stored.path == wanted && enricher.now().Sub(stored.fetchedAt) < pictureRenewal {
		switch _, err := enricher.Made.Stat(ctx, stored.key); {
		case err == nil:
			return nil
		case !errors.Is(err, store.ErrNotFound):
			return &providerError{reason: failureStore}
		}
	}
	picture, err := download(ctx, wanted)
	if imageUnavailable(err) {
		if recordChanged {
			enricher.log().Warn("a provider picture for the new record is unavailable; dropping the previous record's picture", "item_id", itemID, "kind", kind, "reason", err.Error())
			return enricher.dropPicture(ctx, itemID, kind, stored)
		}
		// What is kept stays as dated, so a picture the provider no longer gives ages out.
		enricher.log().Warn("a provider picture is unavailable; the one kept is left as it is", "item_id", itemID, "kind", kind, "reason", err.Error())
		return nil
	}
	if err != nil {
		return err
	}
	return enricher.savePicture(ctx, itemID, kind, wanted, picture.under(folder, itemID), stored.key)
}

// savePicture writes the object and names it in its row while holding the
// title's shared asset lock, which the made sweep must win before it deletes
// anything of the title, so the sweep cannot take an object no row names yet.
func (enricher *Enricher) savePicture(ctx context.Context, itemID, kind, providerPath string, picture stillBytes, oldKey string) error {
	return saveProviderPicture(ctx, enricher.Pool, enricher.Made, enricher.MadeLocation, enricher.now(), enricher.log(), itemID, kind, providerPath, picture, oldKey)
}

func saveProviderPicture(ctx context.Context, pool *pgxpool.Pool, made store.Store, madeLocation string, now time.Time, log *slog.Logger, itemID, kind, providerPath string, picture stillBytes, oldKey string) error {
	conn, err := lockAssetShared(ctx, pool, itemID)
	if err != nil {
		return err
	}
	defer unlockAssetShared(ctx, conn)
	if err := ensureObject(ctx, made, picture.key, picture.bytes); err != nil {
		return &providerError{reason: failureStore}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO title_provider_pictures
			(item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (item_id, kind) DO UPDATE SET
			provider_path = EXCLUDED.provider_path, location = EXCLUDED.location, key = EXCLUDED.key,
			sha256 = EXCLUDED.sha256, width = EXCLUDED.width, height = EXCLUDED.height,
			fetched_at = EXCLUDED.fetched_at`,
		itemID, kind, providerPath, madeLocation, picture.key, picture.sha256, picture.width, picture.height, now); err != nil {
		return err
	}
	if oldKey != "" && oldKey != picture.key {
		deleteRetiredObject(ctx, made, log, oldKey)
	}
	return nil
}

func (enricher *Enricher) dropPicture(ctx context.Context, itemID, kind string, stored storedPicture) error {
	if stored.key == "" {
		return nil
	}
	if _, err := enricher.Pool.Exec(ctx, `DELETE FROM title_provider_pictures WHERE item_id = $1::uuid AND kind = $2`, itemID, kind); err != nil {
		return err
	}
	deleteRetiredObject(ctx, enricher.Made, enricher.log(), stored.key)
	return nil
}

// retirePictures deletes a title's cached provider pictures in its
// transaction and returns their keys, to be deleted once it has committed.
func retirePictures(ctx context.Context, tx pgx.Tx, itemID string) ([]string, error) {
	rows, err := tx.Query(ctx, `DELETE FROM title_provider_pictures WHERE item_id = $1::uuid RETURNING key`, itemID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
