//go:build integration

package people_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/testenv/servertest"
)

// A profile keeps at most 1,000 titles' track picks. A new pair past that
// evicts the least recently kept row, refreshing an existing title makes it
// newest without adding a row, and clearing a title removes only that row.
// Both-track, subtitle-only, clear-all and unknown-title payloads all keep the
// existing answers and bound; unknown UUIDs are treated like any other title.
func TestTrackPicksBoundPerProfileAndKeepNewest(t *testing.T) {
	const bound = 1000
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "track-picks-bound-person", "Ada", "android-mobile")
	profileID := currentProfileScope(t, deploy, credential)
	ctx := context.Background()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(ctx)
	noPicks := map[string]any{"audioTrackId": nil, "subtitleTrackId": nil}

	seedTrackPicks(t, conn, profileID, bound, "seed")
	if got := countTrackPicksFor(t, conn, profileID); got != bound {
		t.Fatalf("seeded picks: %d rows, want %d", got, bound)
	}
	oldest := oldestTrackPickTitles(t, conn, profileID, 3)
	const freshTitle = "11111111-1111-4111-8111-111111111111"
	wantPicks(t, "both tracks past the bound",
		writeTrackPick(t, base, credential, freshTitle, map[string]any{
			"audioTrackId": "fresh-audio", "subtitleTrackId": "fresh-subtitle",
		}),
		map[string]any{"audioTrackId": "fresh-audio", "subtitleTrackId": "fresh-subtitle"})
	if got := countTrackPicksFor(t, conn, profileID); got != bound {
		t.Fatalf("rows after a both-track write past the bound: %d, want %d", got, bound)
	}
	if hasTrackPick(t, conn, profileID, oldest[0]) {
		t.Errorf("the least recently kept title %s survived past the bound", oldest[0])
	}
	for _, titleID := range []string{oldest[1], oldest[2], freshTitle} {
		if !hasTrackPick(t, conn, profileID, titleID) {
			t.Errorf("title %s was lost after a both-track write past the bound", titleID)
		}
	}
	wantPicks(t, "the newest title's both tracks", getTrackPick(t, base, credential, freshTitle),
		map[string]any{"audioTrackId": "fresh-audio", "subtitleTrackId": "fresh-subtitle"})

	// Updating a kept title with identical picks makes it newest, so the next
	// new title evicts the older row instead of it, and the count stays at 1,000.
	wantPicks(t, "refreshing the oldest kept title with identical picks",
		writeTrackPick(t, base, credential, oldest[1], map[string]any{
			"audioTrackId": "seed-audio", "subtitleTrackId": nil,
		}),
		map[string]any{"audioTrackId": "seed-audio", "subtitleTrackId": nil})
	if got := countTrackPicksFor(t, conn, profileID); got != bound {
		t.Fatalf("rows after refreshing an existing title: %d, want %d", got, bound)
	}
	const subtitleOnlyTitle = "22222222-2222-4222-8222-222222222222"
	wantPicks(t, "a subtitle-only write past the bound",
		writeTrackPick(t, base, credential, subtitleOnlyTitle, map[string]any{"subtitleTrackId": "subtitle-only"}),
		map[string]any{"audioTrackId": nil, "subtitleTrackId": "subtitle-only"})
	if got := countTrackPicksFor(t, conn, profileID); got != bound {
		t.Fatalf("rows after a subtitle-only write past the bound: %d, want %d", got, bound)
	}
	if hasTrackPick(t, conn, profileID, oldest[2]) {
		t.Errorf("an older title %s survived while the refreshed title was kept", oldest[2])
	}
	for _, titleID := range []string{oldest[1], freshTitle, subtitleOnlyTitle} {
		if !hasTrackPick(t, conn, profileID, titleID) {
			t.Errorf("title %s was lost after refreshing an older title", titleID)
		}
	}
	wantPicks(t, "the subtitle-only title's picks", getTrackPick(t, base, credential, subtitleOnlyTitle),
		map[string]any{"audioTrackId": nil, "subtitleTrackId": "subtitle-only"})

	// Clearing both tracks on an existing title at the bound removes just that
	// row; clearing an absent title changes nothing and trims nothing.
	wantPicks(t, "clearing all tracks on a kept title",
		writeTrackPick(t, base, credential, freshTitle, map[string]any{"audioTrackId": nil, "subtitleTrackId": nil}),
		noPicks)
	if got := countTrackPicksFor(t, conn, profileID); got != bound-1 {
		t.Fatalf("rows after clearing one title at the bound: %d, want %d", got, bound-1)
	}
	if hasTrackPick(t, conn, profileID, freshTitle) {
		t.Error("clearing both tracks kept the cleared title's row")
	}
	for _, titleID := range []string{oldest[1], subtitleOnlyTitle} {
		if !hasTrackPick(t, conn, profileID, titleID) {
			t.Errorf("clearing a title removed another title %s", titleID)
		}
	}
	wantPicks(t, "clearing an absent title",
		writeTrackPick(t, base, credential, "33333333-3333-4333-8333-333333333333", map[string]any{}), noPicks)
	if got := countTrackPicksFor(t, conn, profileID); got != bound-1 {
		t.Fatalf("rows after clearing an absent title at the bound: %d, want %d", got, bound-1)
	}
}

// The bound belongs to one profile: evicting from a profile at the bound leaves
// another profile of the same account untouched.
func TestTrackPicksBoundIsPerProfile(t *testing.T) {
	const bound = 1000
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	first := signInNamed(t, provider, base, "track-picks-bound-profiles", "Ada", "android-mobile")
	accountID := deploy.accountOf("track-picks-bound-profiles")["id"]
	firstProfile := currentProfileScope(t, deploy, first)
	secondProfile := insertProfile(t, deploy, accountID, "Guest")
	second := signInNamed(t, provider, base, "track-picks-bound-profiles", "Ada", "apple-mobile")
	if got := selectProfileAt(t, base, second, secondProfile); got.status != http.StatusNoContent {
		t.Fatalf("selecting the second profile: %d %s, want 204", got.status, got.body)
	}
	ctx := context.Background()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(ctx)
	seedTrackPicks(t, conn, firstProfile, bound, "first")
	seedTrackPicks(t, conn, secondProfile, bound, "second")
	oldestFirst := oldestTrackPickTitles(t, conn, firstProfile, 1)
	oldestSecond := oldestTrackPickTitles(t, conn, secondProfile, 1)

	const freshTitle = "44444444-4444-4444-8444-444444444444"
	wantPicks(t, "the first profile's write past the bound",
		writeTrackPick(t, base, first, freshTitle, map[string]any{"audioTrackId": "first-fresh-audio", "subtitleTrackId": nil}),
		map[string]any{"audioTrackId": "first-fresh-audio", "subtitleTrackId": nil})
	if got := countTrackPicksFor(t, conn, firstProfile); got != bound {
		t.Fatalf("the first profile's rows: %d, want %d", got, bound)
	}
	if hasTrackPick(t, conn, firstProfile, oldestFirst[0]) {
		t.Errorf("the first profile's least recently kept title %s survived past the bound", oldestFirst[0])
	}
	if got := countTrackPicksFor(t, conn, secondProfile); got != bound {
		t.Fatalf("the second profile's rows after the first profile's write: %d, want %d", got, bound)
	}
	if !hasTrackPick(t, conn, secondProfile, oldestSecond[0]) {
		t.Errorf("the first profile's eviction removed the second profile's oldest title %s", oldestSecond[0])
	}
	wantPicks(t, "the second profile's oldest kept picks after the first profile's eviction",
		getTrackPick(t, base, second, oldestSecond[0]),
		map[string]any{"audioTrackId": "second-audio", "subtitleTrackId": nil})
}

// An over-cap profile from before the bound existed keeps its rows on a
// clearing PUT and is trimmed to the newest 1,000 on the next non-clearing PUT.
func TestTrackPicksOverCapProfileTrimsOnNonClearingPut(t *testing.T) {
	const bound = 1000
	const overCap = 1005
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "track-picks-over-cap", "Ada", "android-mobile")
	profileID := currentProfileScope(t, deploy, credential)
	ctx := context.Background()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(ctx)

	seedTrackPicks(t, conn, profileID, overCap, "over")
	if got := countTrackPicksFor(t, conn, profileID); got != overCap {
		t.Fatalf("pre-existing rows: %d, want %d", got, overCap)
	}
	oldest := oldestTrackPickTitles(t, conn, profileID, 7)
	wantPicks(t, "a clearing PUT on an over-cap profile",
		writeTrackPick(t, base, credential, "55555555-5555-4555-8555-555555555555", map[string]any{}),
		map[string]any{"audioTrackId": nil, "subtitleTrackId": nil})
	if got := countTrackPicksFor(t, conn, profileID); got != overCap {
		t.Fatalf("rows after a clearing PUT on an over-cap profile: %d, want %d unchanged", got, overCap)
	}

	const freshTitle = "66666666-6666-4666-8666-666666666666"
	wantPicks(t, "a non-clearing PUT on an over-cap profile",
		writeTrackPick(t, base, credential, freshTitle, map[string]any{
			"audioTrackId": "fresh-audio", "subtitleTrackId": "fresh-subtitle",
		}),
		map[string]any{"audioTrackId": "fresh-audio", "subtitleTrackId": "fresh-subtitle"})
	if got := countTrackPicksFor(t, conn, profileID); got != bound {
		t.Fatalf("rows after the non-clearing PUT on an over-cap profile: %d, want %d", got, bound)
	}
	for _, titleID := range oldest[:6] {
		if hasTrackPick(t, conn, profileID, titleID) {
			t.Errorf("an old over-cap title %s survived the trim", titleID)
		}
	}
	if !hasTrackPick(t, conn, profileID, oldest[6]) {
		t.Errorf("the trim removed a title %s that should be within the newest %d", oldest[6], bound)
	}
	if !hasTrackPick(t, conn, profileID, freshTitle) {
		t.Errorf("the trim removed the title just kept %s", freshTitle)
	}
}

// One write held inside its transaction before eviction keeps the account's lock
// and the profile row lock: a second concurrent write waits for it instead of
// racing past the bound, and foreign-key key-share checks from an old-release
// insert are not blocked while the locks are held.
func TestTrackPicksConcurrentWritesSerializeWithProfileLock(t *testing.T) {
	const bound = 1000
	const seeded = bound - 1
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, proxy := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "track-picks-bound-race", "Ada", "android-mobile")
	profileID := currentProfileScope(t, deploy, credential)
	ctx := context.Background()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(ctx)
	seedTrackPicks(t, conn, profileID, seeded, "seed")
	oldest := oldestTrackPickTitles(t, conn, profileID, 2)

	held, release := holdStatement(t, proxy, "DELETE FROM profile_track_picks")
	const firstTitle = "77777777-7777-4777-8777-777777777777"
	const secondTitle = "88888888-8888-4888-8888-888888888888"
	firstAnswers := startTrackPickWrite(heldBase, credential, firstTitle,
		map[string]any{"audioTrackId": "first-audio", "subtitleTrackId": nil})
	awaitStep(t, "the first track-pick write's eviction", held, firstAnswers)

	// While the first write holds the profile row, a key-share check and an
	// old-release insert for another title still reach Postgres at once.
	probe := servertest.Connect(t, deploy.db.Name)
	probeTx, err := probe.Begin(ctx)
	if err != nil {
		probe.Close(ctx)
		t.Fatal(err)
	}
	if _, err := probeTx.Exec(ctx, `SET LOCAL lock_timeout = '1s'`); err != nil {
		_ = probeTx.Rollback(ctx)
		probe.Close(ctx)
		t.Fatal(err)
	}
	if _, err := probeTx.Exec(ctx,
		`INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id)
		VALUES ($1::uuid, $2::uuid, 'old-release-audio', NULL)`,
		profileID, "99999999-9999-4999-8999-999999999999"); err != nil {
		_ = probeTx.Rollback(ctx)
		probe.Close(ctx)
		t.Fatalf("an old-release insert was blocked by the held track-pick write: %v", err)
	}
	if err := probeTx.Rollback(ctx); err != nil {
		probe.Close(ctx)
		t.Fatal(err)
	}
	probe.Close(ctx)

	secondAnswers := startTrackPickWrite(heldBase, credential, secondTitle,
		map[string]any{"audioTrackId": "second-audio", "subtitleTrackId": nil})
	servertest.WaitUntil(t, "the second track-pick write waiting on the first's account lock", func() bool {
		select {
		case early := <-secondAnswers:
			t.Fatalf("the second write answered %d before the first released its locks (error %v): %s",
				early.answer.status, early.err, early.answer.body)
		default:
		}
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
				AND query ILIKE '%FROM accounts%FOR UPDATE%'`) >= 1
	})
	if got := countTrackPicksFor(t, conn, profileID); got != seeded {
		t.Fatalf("committed rows while the first write is held: %d, want %d", got, seeded)
	}
	release()

	firstAnswer := <-firstAnswers
	if firstAnswer.err != nil {
		t.Fatalf("the first held write gave no answer: %v", firstAnswer.err)
	}
	wantPicks(t, "the first held write", firstAnswer.answer,
		map[string]any{"audioTrackId": "first-audio", "subtitleTrackId": nil})
	secondAnswer := <-secondAnswers
	if secondAnswer.err != nil {
		t.Fatalf("the second write gave no answer: %v", secondAnswer.err)
	}
	wantPicks(t, "the second write after the first committed", secondAnswer.answer,
		map[string]any{"audioTrackId": "second-audio", "subtitleTrackId": nil})

	if got := countTrackPicksFor(t, conn, profileID); got != bound {
		t.Fatalf("rows after both concurrent writes: %d, want %d", got, bound)
	}
	if hasTrackPick(t, conn, profileID, oldest[0]) {
		t.Errorf("the least recently kept title %s survived both writes", oldest[0])
	}
	for _, titleID := range []string{oldest[1], firstTitle, secondTitle} {
		if !hasTrackPick(t, conn, profileID, titleID) {
			t.Errorf("title %s was lost after both concurrent writes", titleID)
		}
	}
	wantPicks(t, "the first concurrent title's kept picks", getTrackPick(t, base, credential, firstTitle),
		map[string]any{"audioTrackId": "first-audio", "subtitleTrackId": nil})
	wantPicks(t, "the second concurrent title's kept picks", getTrackPick(t, base, credential, secondTitle),
		map[string]any{"audioTrackId": "second-audio", "subtitleTrackId": nil})
}

func getTrackPick(t *testing.T, base, credential, titleID string) reply {
	t.Helper()
	return send(t, appClient, http.MethodGet, base+"/api/v1/titles/"+titleID+"/track-picks", bearer(credential), nil)
}

func writeTrackPick(t *testing.T, base, credential, titleID string, body map[string]any) reply {
	t.Helper()
	answer := send(t, appClient, http.MethodPut, base+"/api/v1/titles/"+titleID+"/track-picks", bearer(credential), body)
	if answer.status != http.StatusOK {
		t.Fatalf("write track picks for %s: status %d, want 200: %s", titleID, answer.status, answer.body)
	}
	return answer
}

func startTrackPickWrite(base, credential, titleID string, body map[string]any) <-chan inFlight {
	answers := make(chan inFlight, 1)
	go func() {
		payload, err := json.Marshal(body)
		if err != nil {
			answers <- inFlight{err: err}
			return
		}
		header := http.Header{}
		header.Set("Content-Type", "application/json")
		header.Set("Authorization", "Bearer "+credential)
		answer, err := rawSend(appClient, http.MethodPut, base+"/api/v1/titles/"+titleID+"/track-picks", header, payload)
		answers <- inFlight{answer: answer.reply, err: err}
	}()
	return answers
}

func seedTrackPicks(t *testing.T, conn *pgx.Conn, profileID string, count int, label string) {
	t.Helper()
	if _, err := conn.Exec(context.Background(),
		`DELETE FROM profile_track_picks WHERE profile_id = $1::uuid`, profileID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(context.Background(), `
		INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id)
		SELECT $1::uuid, md5($3 || '-seed-' || n)::uuid, $3 || '-audio', NULL
		FROM generate_series(1, $2::int) AS n
		ORDER BY n`, profileID, count, label); err != nil {
		t.Fatalf("seeding %d track picks: %v", count, err)
	}
}

func countTrackPicksFor(t *testing.T, conn *pgx.Conn, profileID string) int {
	t.Helper()
	var count int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid`, profileID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func hasTrackPick(t *testing.T, conn *pgx.Conn, profileID, titleID string) bool {
	t.Helper()
	var count int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		profileID, titleID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count == 1
}

func oldestTrackPickTitles(t *testing.T, conn *pgx.Conn, profileID string, limit int) []string {
	t.Helper()
	rows, err := conn.Query(context.Background(), `
		SELECT title_id::text FROM profile_track_picks
		WHERE profile_id = $1::uuid ORDER BY kept_seq, title_id LIMIT $2`, profileID, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var titles []string
	for rows.Next() {
		var titleID string
		if err := rows.Scan(&titleID); err != nil {
			t.Fatal(err)
		}
		titles = append(titles, titleID)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return titles
}
