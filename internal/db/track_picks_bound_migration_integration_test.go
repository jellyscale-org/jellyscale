//go:build integration

package db

import (
	"context"
	"io/fs"
	"net/url"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

// The track picks bound migration adds an identity column and index that an
// earlier release ignores: pre-existing rows get distinct non-null sequence
// values, minimum_revision is not raised, old-style inserts and upserts keep
// working, reopening is idempotent and the previous release can open the
// upgraded database.
func TestTrackPicksBoundMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "track_picks_bound_upgrade"
	for _, statement := range []string{"DROP DATABASE IF EXISTS " + name, "CREATE DATABASE " + name} {
		if _, err := admin.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") }) //nolint:errcheck
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + name

	original := migrationSource
	t.Cleanup(func() { migrationSource = original })
	older := fstest.MapFS{}
	entries, err := fs.ReadDir(original, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() >= "0041" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		older["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}
	migrationSource = older
	pool, err := openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	var accountID, profileID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO accounts (issuer, subject) VALUES ('https://id.example.test', 'track-picks-bound') RETURNING id::text`).Scan(&accountID); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO profiles (account_id) VALUES ($1::uuid) RETURNING id::text`, accountID).Scan(&profileID); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	const rowA, rowB, rowC = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	if _, err := pool.Exec(ctx,
		`INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id) VALUES
			($1::uuid, $2::uuid, 'audio-a', NULL),
			($1::uuid, $3::uuid, NULL, 'subtitle-b'),
			($1::uuid, $4::uuid, 'audio-c', 'subtitle-c')`,
		profileID, rowA, rowB, rowC); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	var minimumBefore int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumBefore); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()

	target := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() >= "0042" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		target["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}
	migrationSource = target
	pool, err = openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var minimumAfter int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumAfter); err != nil {
		t.Fatal(err)
	}
	if minimumAfter != minimumBefore {
		t.Fatalf("minimum_revision changed from %d to %d; the migration is additive", minimumBefore, minimumAfter)
	}
	var rows, distinctSeq, nullSeq int
	if err := pool.QueryRow(ctx,
		`SELECT count(*), count(DISTINCT kept_seq), count(*) FILTER (WHERE kept_seq IS NULL)
		FROM profile_track_picks WHERE profile_id = $1::uuid`, profileID).Scan(&rows, &distinctSeq, &nullSeq); err != nil {
		t.Fatal(err)
	}
	if rows != 3 || distinctSeq != rows || nullSeq != 0 {
		t.Fatalf("pre-existing rows after upgrade: %d rows, %d distinct kept_seq, %d null kept_seq; want 3 distinct non-null",
			rows, distinctSeq, nullSeq)
	}

	// An earlier release's insert omitting kept_seq still uses the sequence default.
	const oldInsert = "44444444-4444-4444-8444-444444444444"
	if _, err := pool.Exec(ctx,
		`INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id)
		VALUES ($1::uuid, $2::uuid, 'old-insert-audio', 'old-insert-subtitle')`, profileID, oldInsert); err != nil {
		t.Fatalf("an old-style insert after upgrade: %v", err)
	}
	var insertedSeq int64
	if err := pool.QueryRow(ctx,
		`SELECT kept_seq FROM profile_track_picks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		profileID, oldInsert).Scan(&insertedSeq); err != nil {
		t.Fatal(err)
	}
	if insertedSeq == 0 {
		t.Error("an old-style insert left kept_seq at zero")
	}

	// An earlier release's upsert updates the picks without naming kept_seq,
	// leaving the row's position in the sequence unchanged.
	var seqBefore int64
	if err := pool.QueryRow(ctx,
		`SELECT kept_seq FROM profile_track_picks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		profileID, rowA).Scan(&seqBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id)
		VALUES ($1::uuid, $2::uuid, 'old-upsert-audio', 'old-upsert-subtitle')
		ON CONFLICT (profile_id, title_id) DO UPDATE SET
			audio_track_id = EXCLUDED.audio_track_id,
			subtitle_track_id = EXCLUDED.subtitle_track_id`,
		profileID, rowA); err != nil {
		t.Fatalf("an old-style upsert after upgrade: %v", err)
	}
	var upsertedAudio string
	var seqAfter int64
	if err := pool.QueryRow(ctx,
		`SELECT audio_track_id, kept_seq FROM profile_track_picks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		profileID, rowA).Scan(&upsertedAudio, &seqAfter); err != nil {
		t.Fatal(err)
	}
	if upsertedAudio != "old-upsert-audio" {
		t.Errorf("the old-style upsert stored audio %q, want old-upsert-audio", upsertedAudio)
	}
	if seqAfter != seqBefore {
		t.Errorf("the old-style upsert changed kept_seq from %d to %d", seqBefore, seqAfter)
	}

	var revisionBeforeReopen int
	if err := pool.QueryRow(ctx, "SELECT revision FROM jellyscale_schema").Scan(&revisionBeforeReopen); err != nil {
		t.Fatal(err)
	}
	again, err := openDSN(ctx, address.String())
	if err != nil {
		t.Fatalf("reopening at revision %d: %v", revisionBeforeReopen, err)
	}
	var revisionAgain int
	if err := again.QueryRow(ctx, "SELECT revision FROM jellyscale_schema").Scan(&revisionAgain); err != nil {
		again.Close()
		t.Fatal(err)
	}
	if revisionAgain != revisionBeforeReopen {
		t.Errorf("reopening changed revision from %d to %d", revisionBeforeReopen, revisionAgain)
	}
	if count := countTrackPicks(t, again, profileID); count != 4 {
		t.Errorf("track picks after reopening: %d rows, want 4", count)
	}
	again.Close()

	// The previous release still opens the upgraded database.
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
