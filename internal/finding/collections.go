package finding

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/people"
	"jellyscale/internal/spec"
)

const (
	// MaxCollectionsPerProfile bounds how many personal collections one profile may keep.
	MaxCollectionsPerProfile = 50
	// MaxItemsPerCollection bounds how many saved title rows one personal collection may keep.
	MaxItemsPerCollection = 500
	// MaxCollectionNameRunes is the maximum length of a cleaned collection name in Unicode code points.
	MaxCollectionNameRunes = 128

	collectionDBWait = 5 * time.Second
)

var (
	// ErrCollectionNotFound is returned for an unknown, malformed, or another profile's collection id.
	ErrCollectionNotFound = errors.New("collection not found")
	// ErrTooManyCollections is returned when creating a collection past MaxCollectionsPerProfile.
	ErrTooManyCollections = errors.New("too many collections")
	// ErrCollectionFull is returned when adding a title to a collection already at MaxItemsPerCollection.
	ErrCollectionFull = errors.New("collection is full")
	// ErrCollectionChanged is returned when a well-formed reorder payload no longer matches the collection's listed membership.
	ErrCollectionChanged = errors.New("collection membership changed")
)

// PersonalCollectionSummary describes one profile-private collection without its items.
type PersonalCollectionSummary struct {
	ID        string
	Name      string
	ItemCount int
	CreatedAt time.Time
	UpdatedAt time.Time
}

// PersonalCollection describes one profile-private collection with its ordered listed titles.
type PersonalCollection struct {
	PersonalCollectionSummary
	Items []Found
}

// CleanCollectionName strips unsafe control/invisible/bidi characters, trims
// whitespace and joiners, and checks that the resulting length is within
// 1..MaxCollectionNameRunes Unicode code points without truncating.
func CleanCollectionName(raw string) (string, bool) {
	if !utf8.ValidString(raw) {
		return "", false
	}
	name := people.CleanName(raw)
	runes := utf8.RuneCountInString(name)
	if runes < 1 || runes > MaxCollectionNameRunes {
		return "", false
	}
	return name, true
}

// normalizeTitleIDs validates that every entry is a UUID and rejects duplicates
// regardless of letter case.
func normalizeTitleIDs(raw []string) ([]string, bool) {
	if raw == nil {
		return nil, false
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, len(raw))
	for i, id := range raw {
		if !idShape.MatchString(id) {
			return nil, false
		}
		lower := strings.ToLower(id)
		if _, dup := seen[lower]; dup {
			return nil, false
		}
		seen[lower] = struct{}{}
		out[i] = lower
	}
	return out, true
}

func inCollectionTx(ctx context.Context, pool *pgxpool.Pool, work func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, collectionDBWait)
	defer cancel()
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return work(ctx, tx) })
}

// collectionVisibleSQL filters listed films and shows in personal collections
// to titles allowed for access.
func collectionVisibleSQL(alias string, access people.AccessState, profileParam string) string {
	if !access.AccountApproved {
		return "false"
	}
	if !access.Limited {
		return "true"
	}
	return "((" + alias + ".kind = 'film' AND " + filmAllowedSQL(alias+".id", profileParam) +
		") OR (" + alias + ".kind = 'show' AND " + showVisibleSQL(alias+".id", profileParam) + "))"
}

// ListCollections returns all collections belonging to the device's acting
// profile, ordered by creation time then id. Each itemCount counts only
// currently listed and allowed films and shows (deduplicated across merges).
func ListCollections(ctx context.Context, pool *pgxpool.Pool, viewer Viewer) ([]PersonalCollectionSummary, error) {
	access, err := people.ActingAccess(ctx, pool, viewer.DeviceID)
	if err != nil {
		return nil, err
	}
	profileID := access.ProfileID
	ctx, cancel := context.WithTimeout(ctx, collectionDBWait)
	defer cancel()

	rows, err := pool.Query(ctx, `SELECT id::text, name, created_at, updated_at
		FROM profile_collections
		WHERE profile_id = $1::uuid
		ORDER BY created_at, id`, profileID)
	if err != nil {
		return nil, err
	}
	collections := []PersonalCollectionSummary{}
	var next PersonalCollectionSummary
	_, err = pgx.ForEachRow(rows, []any{&next.ID, &next.Name, &next.CreatedAt, &next.UpdatedAt}, func() error {
		collections = append(collections, next)
		next = PersonalCollectionSummary{}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(collections) == 0 || !access.AccountApproved {
		return collections, nil
	}

	// Count distinct canonical listed and allowed films and shows per
	// collection so hidden, removed, or disallowed titles never show up in itemCount.
	countRows, err := pool.Query(ctx, `WITH RECURSIVE resolved AS (
			SELECT ci.collection_id, ci.title_id AS orig_id, i.id AS current_id, i.merged_into
			FROM profile_collection_items ci
			JOIN profile_collections pc ON pc.id = ci.collection_id
			JOIN items i ON i.id = ci.title_id
			WHERE pc.profile_id = $1::uuid
			UNION
			SELECT r.collection_id, r.orig_id, i.id, i.merged_into
			FROM resolved r
			JOIN items i ON i.id = r.merged_into
		)
		SELECT r.collection_id::text, COUNT(DISTINCT t.id)
		FROM resolved r
		JOIN items t ON t.id = r.current_id
		WHERE r.merged_into IS NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')
			AND `+collectionVisibleSQL("t", access, "$1")+`
		GROUP BY r.collection_id`, profileID)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	var colID string
	var count int
	_, err = pgx.ForEachRow(countRows, []any{&colID, &count}, func() error {
		counts[colID] = count
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range collections {
		collections[i].ItemCount = counts[collections[i].ID]
	}
	return collections, nil
}

// CreateCollection creates a new collection owned by the device's acting profile.
func CreateCollection(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, rawName string) (PersonalCollectionSummary, error) {
	name, ok := CleanCollectionName(rawName)
	if !ok {
		return PersonalCollectionSummary{}, ErrInvalid
	}
	var created PersonalCollectionSummary
	err := inCollectionTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := people.LockActingProfile(ctx, tx, viewer.AccountID, viewer.DeviceID)
		if err != nil {
			return err
		}
		// FOR NO KEY UPDATE serializes collection creation per profile without
		// blocking foreign-key FOR KEY SHARE checks.
		if _, err := tx.Exec(ctx, `SELECT id FROM profiles WHERE id = $1::uuid FOR NO KEY UPDATE`, profileID); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM profile_collections WHERE profile_id = $1::uuid`, profileID).Scan(&count); err != nil {
			return err
		}
		if count >= MaxCollectionsPerProfile {
			return ErrTooManyCollections
		}
		return tx.QueryRow(ctx, `INSERT INTO profile_collections (profile_id, name)
			VALUES ($1::uuid, $2)
			RETURNING id::text, name, created_at, updated_at`,
			profileID, name).Scan(&created.ID, &created.Name, &created.CreatedAt, &created.UpdatedAt)
	})
	if err != nil {
		return PersonalCollectionSummary{}, err
	}
	return created, nil
}

// GetCollection returns one collection owned by the device's acting profile
// together with its ordered listed and allowed titles.
func GetCollection(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, collectionID string) (PersonalCollection, error) {
	if !idShape.MatchString(collectionID) {
		return PersonalCollection{}, ErrCollectionNotFound
	}
	access, err := people.ActingAccess(ctx, pool, viewer.DeviceID)
	if err != nil {
		return PersonalCollection{}, err
	}
	profileID := access.ProfileID
	ctx, cancel := context.WithTimeout(ctx, collectionDBWait)
	defer cancel()

	var result PersonalCollection
	err = pool.QueryRow(ctx, `SELECT id::text, name, created_at, updated_at
		FROM profile_collections
		WHERE id = $1::uuid AND profile_id = $2::uuid`,
		collectionID, profileID).Scan(&result.ID, &result.Name, &result.CreatedAt, &result.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PersonalCollection{}, ErrCollectionNotFound
	}
	if err != nil {
		return PersonalCollection{}, err
	}
	items, err := readCollectionItems(ctx, pool, result.ID, access, viewer.MaxPicture)
	if err != nil {
		return PersonalCollection{}, err
	}
	result.Items = items
	result.ItemCount = len(items)
	return result, nil
}

// RenameCollection renames a collection owned by the device's acting profile.
func RenameCollection(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, collectionID, rawName string) (PersonalCollectionSummary, error) {
	name, ok := CleanCollectionName(rawName)
	if !ok {
		return PersonalCollectionSummary{}, ErrInvalid
	}
	if !idShape.MatchString(collectionID) {
		return PersonalCollectionSummary{}, ErrCollectionNotFound
	}
	var updated PersonalCollectionSummary
	err := inCollectionTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := people.LockActingProfile(ctx, tx, viewer.AccountID, viewer.DeviceID)
		if err != nil {
			return err
		}
		access, err := people.ProfileAccess(ctx, tx, viewer.AccountID, profileID)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `UPDATE profile_collections
			SET name = $3, updated_at = now()
			WHERE id = $1::uuid AND profile_id = $2::uuid
			RETURNING id::text, name, created_at, updated_at`,
			collectionID, profileID, name).Scan(&updated.ID, &updated.Name, &updated.CreatedAt, &updated.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCollectionNotFound
		}
		if err != nil {
			return err
		}
		if !access.AccountApproved {
			updated.ItemCount = 0
			return nil
		}
		countArgs := []any{updated.ID}
		visFilter := ""
		if access.Limited {
			countArgs = append(countArgs, profileID)
			visFilter = ` AND ` + collectionVisibleSQL("t", access, "$2")
		}
		return tx.QueryRow(ctx, `WITH RECURSIVE resolved AS (
				SELECT ci.title_id AS orig_id, i.id AS current_id, i.merged_into
				FROM profile_collection_items ci
				JOIN items i ON i.id = ci.title_id
				WHERE ci.collection_id = $1::uuid
				UNION
				SELECT r.orig_id, i.id, i.merged_into
				FROM resolved r
				JOIN items i ON i.id = r.merged_into
			)
			SELECT COUNT(DISTINCT t.id)
			FROM resolved r
			JOIN items t ON t.id = r.current_id
			WHERE r.merged_into IS NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')`+visFilter,
			countArgs...).Scan(&updated.ItemCount)
	})
	if err != nil {
		return PersonalCollectionSummary{}, err
	}
	return updated, nil
}

// DeleteCollection deletes a collection owned by the device's acting profile.
func DeleteCollection(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, collectionID string) error {
	if !idShape.MatchString(collectionID) {
		return ErrCollectionNotFound
	}
	return inCollectionTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := people.LockActingProfile(ctx, tx, viewer.AccountID, viewer.DeviceID)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM profile_collections
			WHERE id = $1::uuid AND profile_id = $2::uuid`, collectionID, profileID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrCollectionNotFound
		}
		return nil
	})
}

// AddCollectionItem appends a listed film or show to the collection if not
// already present (idempotent across duplicates and merged aliases), and
// returns the updated collection.
func AddCollectionItem(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, collectionID, rawTitleID string) (PersonalCollection, error) {
	if !idShape.MatchString(rawTitleID) {
		return PersonalCollection{}, ErrInvalid
	}
	if !idShape.MatchString(collectionID) {
		return PersonalCollection{}, ErrCollectionNotFound
	}
	var result PersonalCollection
	err := inCollectionTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := people.LockActingProfile(ctx, tx, viewer.AccountID, viewer.DeviceID)
		if err != nil {
			return err
		}
		access, err := people.ProfileAccess(ctx, tx, viewer.AccountID, profileID)
		if err != nil {
			return err
		}
		// Verify and lock ownership before looking up titleId so cross-profile
		// probes never leak whether a title exists.
		err = tx.QueryRow(ctx, `SELECT id::text, name, created_at, updated_at
			FROM profile_collections
			WHERE id = $1::uuid AND profile_id = $2::uuid
			FOR NO KEY UPDATE`,
			collectionID, profileID).Scan(&result.ID, &result.Name, &result.CreatedAt, &result.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCollectionNotFound
		}
		if err != nil {
			return err
		}

		canonicalID, err := resolveListedTitle(ctx, tx, rawTitleID)
		if err != nil {
			return err
		}
		allowed, err := isCanonicalTitleAllowed(ctx, tx, access, canonicalID, true)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrNotFound
		}

		// Check if canonicalID is already present (directly or via a merged alias).
		var exists bool
		err = tx.QueryRow(ctx, `WITH RECURSIVE resolved AS (
				SELECT ci.title_id AS orig_id, i.id AS current_id, i.merged_into
				FROM profile_collection_items ci
				LEFT JOIN items i ON i.id = ci.title_id
				WHERE ci.collection_id = $1::uuid
				UNION
				SELECT r.orig_id, i.id, i.merged_into
				FROM resolved r
				JOIN items i ON i.id = r.merged_into
			)
			SELECT EXISTS (
				SELECT 1 FROM resolved
				WHERE merged_into IS NULL AND COALESCE(current_id, orig_id) = $2::uuid
			)`, result.ID, canonicalID).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			var total int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM profile_collection_items WHERE collection_id = $1::uuid`, result.ID).Scan(&total); err != nil {
				return err
			}
			if total >= MaxItemsPerCollection {
				return ErrCollectionFull
			}
			var nextPos int
			if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(position) + 1, 0) FROM profile_collection_items WHERE collection_id = $1::uuid`, result.ID).Scan(&nextPos); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO profile_collection_items (collection_id, title_id, position)
				VALUES ($1::uuid, $2::uuid, $3)`, result.ID, canonicalID, nextPos); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `UPDATE profile_collections SET updated_at = now()
				WHERE id = $1::uuid RETURNING updated_at`, result.ID).Scan(&result.UpdatedAt); err != nil {
				return err
			}
		}

		items, err := readCollectionItems(ctx, tx, result.ID, access, viewer.MaxPicture)
		if err != nil {
			return err
		}
		result.Items = items
		result.ItemCount = len(items)
		return nil
	})
	if err != nil {
		return PersonalCollection{}, err
	}
	return result, nil
}

// RemoveCollectionItem removes a title (and any merged alias pointing to the
// same canonical title) from the collection and compacts remaining positions.
// Removing a title not in the collection succeeds idempotently.
func RemoveCollectionItem(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, collectionID, rawTitleID string) error {
	if !idShape.MatchString(rawTitleID) {
		return ErrInvalid
	}
	if !idShape.MatchString(collectionID) {
		return ErrCollectionNotFound
	}
	return inCollectionTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := people.LockActingProfile(ctx, tx, viewer.AccountID, viewer.DeviceID)
		if err != nil {
			return err
		}
		var lockedID string
		err = tx.QueryRow(ctx, `SELECT id::text FROM profile_collections
			WHERE id = $1::uuid AND profile_id = $2::uuid
			FOR NO KEY UPDATE`, collectionID, profileID).Scan(&lockedID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCollectionNotFound
		}
		if err != nil {
			return err
		}

		// Match both the exact saved id (handles deleted/hidden titles) and any
		// row whose merge chain lands on the same canonical id.
		targetCanonical := strings.ToLower(rawTitleID)
		if resolved, err := resolveAnyTitle(ctx, tx, rawTitleID); err == nil {
			targetCanonical = resolved
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		tag, err := tx.Exec(ctx, `WITH RECURSIVE resolved AS (
				SELECT ci.title_id AS orig_id, i.id AS current_id, i.merged_into
				FROM profile_collection_items ci
				LEFT JOIN items i ON i.id = ci.title_id
				WHERE ci.collection_id = $1::uuid
				UNION
				SELECT r.orig_id, i.id, i.merged_into
				FROM resolved r
				JOIN items i ON i.id = r.merged_into
			),
			victims AS (
				SELECT DISTINCT orig_id FROM resolved
				WHERE merged_into IS NULL AND (orig_id = $2::uuid OR current_id = $3::uuid)
			)
			DELETE FROM profile_collection_items ci
			USING victims v
			WHERE ci.collection_id = $1::uuid AND ci.title_id = v.orig_id`,
			lockedID, rawTitleID, targetCanonical)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `WITH ordered AS (
				SELECT title_id, ROW_NUMBER() OVER (ORDER BY position, added_at, title_id) - 1 AS new_pos
				FROM profile_collection_items
				WHERE collection_id = $1::uuid
			)
			UPDATE profile_collection_items ci
			SET position = ordered.new_pos
			FROM ordered
			WHERE ci.collection_id = $1::uuid AND ci.title_id = ordered.title_id`, lockedID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE profile_collections SET updated_at = now() WHERE id = $1::uuid`, lockedID)
		return err
	})
}

// ReorderCollectionItems sets the exact order of currently listed titles in the
// collection. titleIDs must contain each listed canonical title id once and no
// unknown or duplicate ids. Hidden or removed rows are preserved at the end in
// their previous relative order so they are not silently dropped.
func ReorderCollectionItems(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, collectionID string, rawTitleIDs []string) (PersonalCollection, error) {
	if !idShape.MatchString(collectionID) {
		return PersonalCollection{}, ErrCollectionNotFound
	}
	wantOrder, ok := normalizeTitleIDs(rawTitleIDs)
	if !ok {
		return PersonalCollection{}, ErrInvalid
	}
	var result PersonalCollection
	err := inCollectionTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		profileID, err := people.LockActingProfile(ctx, tx, viewer.AccountID, viewer.DeviceID)
		if err != nil {
			return err
		}
		access, err := people.ProfileAccess(ctx, tx, viewer.AccountID, profileID)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT id::text, name, created_at, updated_at
			FROM profile_collections
			WHERE id = $1::uuid AND profile_id = $2::uuid
			FOR NO KEY UPDATE`,
			collectionID, profileID).Scan(&result.ID, &result.Name, &result.CreatedAt, &result.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCollectionNotFound
		}
		if err != nil {
			return err
		}

		// Read every saved row ordered as stored, paired with its listed and
		// allowed canonical id (empty if hidden/removed/disallowed).
		queryArgs := []any{result.ID}
		visExpr := ""
		if !access.AccountApproved {
			visExpr = " AND false"
		} else if access.Limited {
			queryArgs = append(queryArgs, profileID)
			visExpr = " AND " + collectionVisibleSQL("t", access, "$2")
		}
		rows, err := tx.Query(ctx, `WITH RECURSIVE resolved AS (
				SELECT ci.title_id AS orig_id, ci.position, ci.added_at, i.id AS current_id, i.merged_into
				FROM profile_collection_items ci
				LEFT JOIN items i ON i.id = ci.title_id
				WHERE ci.collection_id = $1::uuid
				UNION
				SELECT r.orig_id, r.position, r.added_at, i.id, i.merged_into
				FROM resolved r
				JOIN items i ON i.id = r.merged_into
			)
			SELECT r.orig_id::text,
				CASE WHEN t.id IS NOT NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')`+visExpr+` THEN t.id::text ELSE '' END
			FROM resolved r
			LEFT JOIN items t ON t.id = r.current_id
			WHERE r.merged_into IS NULL
			ORDER BY r.position, r.added_at, r.orig_id`, queryArgs...)
		if err != nil {
			return err
		}
		listedByCanonical := map[string][]string{}
		var unlisted []string
		var origID, canonicalID string
		_, err = pgx.ForEachRow(rows, []any{&origID, &canonicalID}, func() error {
			if canonicalID == "" {
				unlisted = append(unlisted, origID)
			} else {
				listedByCanonical[canonicalID] = append(listedByCanonical[canonicalID], origID)
			}
			return nil
		})
		if err != nil {
			return err
		}

		if len(wantOrder) != len(listedByCanonical) {
			return ErrCollectionChanged
		}
		orderedIDs := make([]string, 0, len(wantOrder)+len(unlisted))
		for _, id := range wantOrder {
			raws, exists := listedByCanonical[id]
			if !exists {
				return ErrCollectionChanged
			}
			orderedIDs = append(orderedIDs, raws...)
		}
		orderedIDs = append(orderedIDs, unlisted...)

		if len(orderedIDs) > 0 {
			positions := make([]int32, len(orderedIDs))
			for i := range positions {
				positions[i] = int32(i)
			}
			if _, err := tx.Exec(ctx, `UPDATE profile_collection_items ci
				SET position = new_order.pos
				FROM unnest($2::uuid[], $3::integer[]) AS new_order(title_id, pos)
				WHERE ci.collection_id = $1::uuid AND ci.title_id = new_order.title_id`,
				result.ID, orderedIDs, positions); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `UPDATE profile_collections SET updated_at = now()
				WHERE id = $1::uuid RETURNING updated_at`, result.ID).Scan(&result.UpdatedAt); err != nil {
				return err
			}
		}

		items, err := readCollectionItems(ctx, tx, result.ID, access, viewer.MaxPicture)
		if err != nil {
			return err
		}
		result.Items = items
		result.ItemCount = len(items)
		return nil
	})
	if err != nil {
		return PersonalCollection{}, err
	}
	return result, nil
}

func resolveListedTitle(ctx context.Context, db rowQuerier, id string) (string, error) {
	rows, err := db.Query(ctx, `WITH RECURSIVE joined AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
		)
		SELECT t.id::text
		FROM joined j JOIN items t ON t.id = j.id
		WHERE j.merged_into IS NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')`, id)
	if err != nil {
		return "", err
	}
	var resolved string
	found := false
	_, err = pgx.ForEachRow(rows, []any{&resolved}, func() error {
		found = true
		return nil
	})
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrNotFound
	}
	return resolved, nil
}

func resolveAnyTitle(ctx context.Context, db rowQuerier, id string) (string, error) {
	rows, err := db.Query(ctx, `WITH RECURSIVE joined AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
		)
		SELECT id::text FROM joined WHERE merged_into IS NULL`, id)
	if err != nil {
		return "", err
	}
	var resolved string
	found := false
	_, err = pgx.ForEachRow(rows, []any{&resolved}, func() error {
		found = true
		return nil
	})
	if err != nil {
		return "", err
	}
	if !found {
		return "", pgx.ErrNoRows
	}
	return resolved, nil
}

func readCollectionItems(ctx context.Context, db rowQuerier, collectionID string, access people.AccessState, largest spec.Box) ([]Found, error) {
	if !access.AccountApproved {
		return []Found{}, nil
	}
	queryArgs := []any{collectionID}
	visFilter := ""
	if access.Limited {
		queryArgs = append(queryArgs, access.ProfileID)
		visFilter = ` AND ` + collectionVisibleSQL("t", access, "$2")
	}
	rows, err := db.Query(ctx, `WITH RECURSIVE resolved AS (
			SELECT ci.title_id AS orig_id, ci.position, ci.added_at, i.id AS current_id, i.merged_into
			FROM profile_collection_items ci
			JOIN items i ON i.id = ci.title_id
			WHERE ci.collection_id = $1::uuid
			UNION
			SELECT r.orig_id, r.position, r.added_at, i.id, i.merged_into
			FROM resolved r
			JOIN items i ON i.id = r.merged_into
		)
		SELECT t.kind, t.id::text, t.name, NULLIF(t.label, ''), t.year,
			COALESCE(t.picture_location, ''), COALESCE(t.picture_key, ''), COALESCE(t.picture_version, ''),
			COALESCE(t.wide_location, ''), COALESCE(t.wide_key, ''), COALESCE(t.wide_version, ''),
			COALESCE(t.wide_width, 0), COALESCE(t.wide_height, 0), COALESCE(t.wide_lettering, false)
		FROM resolved r
		JOIN items t ON t.id = r.current_id
		WHERE r.merged_into IS NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')`+visFilter+`
		ORDER BY r.position, r.added_at, r.orig_id`, queryArgs...)
	if err != nil {
		return nil, err
	}
	type collectionRow struct {
		kind   Kind
		entry  Entry
		poster collection.PictureFile
	}
	var fetched []collectionRow
	seen := map[string]struct{}{}
	var next collectionRow
	targets := []any{
		&next.kind, &next.entry.ID, &next.entry.Name, &next.entry.Label, &next.entry.Year,
		&next.poster.Location, &next.poster.Key, &next.poster.Version,
	}
	targets = append(targets, wideTargets(&next.entry.Wide)...)
	_, err = pgx.ForEachRow(rows, targets, func() error {
		if _, dup := seen[next.entry.ID]; !dup {
			seen[next.entry.ID] = struct{}{}
			fetched = append(fetched, next)
		}
		next = collectionRow{}
		return nil
	})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(fetched))
	for i, each := range fetched {
		ids[i] = each.entry.ID
	}
	sets, err := providerPictures(ctx, db, ids)
	if err != nil {
		return nil, err
	}
	formats, err := pictureFormats(ctx, db, access, largest, ids)
	if err != nil {
		return nil, err
	}
	items := make([]Found, len(fetched))
	for i, each := range fetched {
		sets[each.entry.ID].fill(&each.poster, &each.entry.Wide)
		each.entry.Poster = each.poster.Digest()
		each.entry.PictureFormats = formats[each.entry.ID]
		items[i] = Found{Kind: each.kind, Entry: each.entry}
	}
	return items, nil
}
