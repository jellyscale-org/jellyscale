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

// matchGuard ensures a worker write only commits if the guarded item (the film
// itself, or an episode's parent show) still has the expected chosen_by_hand
// flag and match_revision under the per-title advisory lock.
type matchGuard struct {
	lockItemID       string
	expectedRevision int64
	expectChosen     bool
}

var errMatchRevisionChanged = errors.New("match revision changed during enrichment")

func checkMatchGuardTx(ctx context.Context, tx pgx.Tx, guard matchGuard) (bool, error) {
	if guard.lockItemID == "" {
		return true, nil
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('enrichment:' || $1::uuid::text, 0))", guard.lockItemID); err != nil {
		return false, err
	}
	var chosen bool
	var revision int64
	err := tx.QueryRow(ctx, `SELECT chosen_by_hand, match_revision FROM title_enrichment
		WHERE item_id = $1::uuid FOR UPDATE`, guard.lockItemID).Scan(&chosen, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return !guard.expectChosen && guard.expectedRevision == 0, nil
	}
	if err != nil {
		return false, err
	}
	return chosen == guard.expectChosen && revision == guard.expectedRevision, nil
}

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
func (enricher *Enricher) syncPictures(ctx context.Context, itemID string, result providerResult, recordChanged bool, guard matchGuard) error {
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
	if err := enricher.syncPicture(ctx, itemID, "poster", "posters", result.PosterPath, stored["poster"], enricher.client.image, recordChanged, guard); err != nil {
		return err
	}
	return enricher.syncPicture(ctx, itemID, "wide", "backdrops", result.BackdropPath, stored["wide"], enricher.client.backdrop, recordChanged, guard)
}

func (enricher *Enricher) syncPicture(ctx context.Context, itemID, kind, folder, wanted string, stored storedPicture, download func(context.Context, string) (stillBytes, error), recordChanged bool, guard matchGuard) error {
	if wanted == "" {
		return enricher.dropPicture(ctx, itemID, kind, stored, guard)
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
			return enricher.dropPicture(ctx, itemID, kind, stored, guard)
		}
		// What is kept stays as dated, so a picture the provider no longer gives ages out.
		enricher.log().Warn("a provider picture is unavailable; the one kept is left as it is", "item_id", itemID, "kind", kind, "reason", err.Error())
		return nil
	}
	if err != nil {
		return err
	}
	return saveProviderPicture(ctx, enricher.Pool, enricher.Made, enricher.MadeLocation, enricher.now(), enricher.log(), itemID, kind, wanted, picture.under(folder, itemID), stored.key, guard)
}

func saveProviderPicture(ctx context.Context, pool *pgxpool.Pool, made store.Store, madeLocation string, now time.Time, log *slog.Logger, itemID, kind, providerPath string, picture stillBytes, oldKey string, guard matchGuard) error {
	conn, err := lockAssetShared(ctx, pool, itemID)
	if err != nil {
		return err
	}
	defer unlockAssetShared(ctx, conn)
	if err := ensureObject(ctx, made, picture.key, picture.bytes); err != nil {
		return &providerError{reason: failureStore}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	ok, err := checkMatchGuardTx(ctx, tx, guard)
	if err != nil {
		return err
	}
	if !ok {
		return errMatchRevisionChanged
	}
	if _, err := tx.Exec(ctx, `INSERT INTO title_provider_pictures
			(item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (item_id, kind) DO UPDATE SET
			provider_path = EXCLUDED.provider_path, location = EXCLUDED.location, key = EXCLUDED.key,
			sha256 = EXCLUDED.sha256, width = EXCLUDED.width, height = EXCLUDED.height,
			fetched_at = EXCLUDED.fetched_at`,
		itemID, kind, providerPath, madeLocation, picture.key, picture.sha256, picture.width, picture.height, now); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if oldKey != "" && oldKey != picture.key {
		deleteRetiredObject(ctx, made, log, oldKey)
	}
	return nil
}

func (enricher *Enricher) dropPicture(ctx context.Context, itemID, kind string, stored storedPicture, guard matchGuard) error {
	if stored.key == "" {
		return nil
	}
	tx, err := enricher.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	ok, err := checkMatchGuardTx(ctx, tx, guard)
	if err != nil {
		return err
	}
	if !ok {
		return errMatchRevisionChanged
	}
	if _, err := tx.Exec(ctx, `DELETE FROM title_provider_pictures WHERE item_id = $1::uuid AND kind = $2`, itemID, kind); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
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
