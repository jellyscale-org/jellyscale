//go:build integration

package people_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A profile keeps at most 1,000 titles' track picks. A new title past that
// evicts the least recently kept row, refreshing an existing title makes it
// newest, and concurrent writes cannot exceed the bound while keeping every
// new title; all titles are unknown UUIDs, so no write tells a viewer whether
// a title exists.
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

	seed := func() {
		t.Helper()
		if _, err := conn.Exec(ctx, `DELETE FROM profile_track_picks WHERE profile_id = $1::uuid`, profileID); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `
			INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id)
			SELECT $1::uuid, md5('bound-seed-' || n)::uuid, 'seed-audio', NULL
			FROM generate_series(1, $2::int) AS n
			ORDER BY n`, profileID, bound); err != nil {
			t.Fatalf("seeding %d track picks: %v", bound, err)
		}
	}
	countPicks := func() int {
		t.Helper()
		var count int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid`, profileID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	hasTitle := func(titleID string) bool {
		t.Helper()
		var count int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
			profileID, titleID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count == 1
	}
	oldestTitles := func(limit int) []string {
		t.Helper()
		rows, err := conn.Query(ctx, `
			SELECT title_id::text FROM profile_track_picks
			WHERE profile_id = $1::uuid ORDER BY kept_seq LIMIT $2`, profileID, limit)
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
	write := func(titleID, audioID string) reply {
		t.Helper()
		answer := send(t, appClient, http.MethodPut, base+"/api/v1/titles/"+titleID+"/track-picks", bearer(credential),
			map[string]any{"audioTrackId": audioID, "subtitleTrackId": nil})
		wantPicks(t, "a track pick write for "+titleID, answer, map[string]any{"audioTrackId": audioID, "subtitleTrackId": nil})
		return answer
	}

	seed()
	if got := countPicks(); got != bound {
		t.Fatalf("seeded picks: %d rows, want %d", got, bound)
	}
	oldest := oldestTitles(3)
	const freshTitle = "11111111-1111-4111-8111-111111111111"
	write(freshTitle, "fresh-audio")
	if got := countPicks(); got != bound {
		t.Fatalf("rows after a write past the bound: %d, want %d", got, bound)
	}
	if hasTitle(oldest[0]) {
		t.Errorf("the least recently kept title %s survived past the bound", oldest[0])
	}
	for _, titleID := range []string{oldest[1], oldest[2], freshTitle} {
		if !hasTitle(titleID) {
			t.Errorf("title %s was lost after a write past the bound", titleID)
		}
	}
	wantPicks(t, "the newest title's picks", send(t, appClient, http.MethodGet,
		base+"/api/v1/titles/"+freshTitle+"/track-picks", bearer(credential), nil),
		map[string]any{"audioTrackId": "fresh-audio", "subtitleTrackId": nil})

	// Updating a kept title makes it newest, so the next new title evicts the
	// older row instead of it.
	write(oldest[1], "refreshed-audio")
	const secondFreshTitle = "22222222-2222-4222-8222-222222222222"
	write(secondFreshTitle, "second-fresh-audio")
	if got := countPicks(); got != bound {
		t.Fatalf("rows after refreshing and adding a title: %d, want %d", got, bound)
	}
	if hasTitle(oldest[2]) {
		t.Errorf("an older title %s survived while the refreshed title was kept", oldest[2])
	}
	for _, titleID := range []string{oldest[1], freshTitle, secondFreshTitle} {
		if !hasTitle(titleID) {
			t.Errorf("title %s was lost after refreshing an older title", titleID)
		}
	}

	// Concurrent writes for distinct new titles past the bound all answer their
	// own picks, keep every new title and still leave no more than the bound.
	const concurrentWrites = 24
	evicted := oldestTitles(concurrentWrites)
	concurrent := make([]string, concurrentWrites)
	for index := range concurrentWrites {
		concurrent[index] = fmt.Sprintf("00000000-0000-4000-8000-%012d", index+1)
	}
	answers := make([]reply, concurrentWrites)
	failures := make([]error, concurrentWrites)
	var wait sync.WaitGroup
	for index, titleID := range concurrent {
		wait.Add(1)
		go func() {
			defer wait.Done()
			payload, err := json.Marshal(map[string]any{
				"audioTrackId":    fmt.Sprintf("concurrent-audio-%d", index),
				"subtitleTrackId": nil,
			})
			if err != nil {
				failures[index] = err
				return
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodPut,
				base+"/api/v1/titles/"+titleID+"/track-picks", bytes.NewReader(payload))
			if err != nil {
				failures[index] = err
				return
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+credential)
			response, err := appClient.Do(request)
			if err != nil {
				failures[index] = err
				return
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				failures[index] = err
				return
			}
			answers[index] = reply{status: response.StatusCode, body: body}
		}()
	}
	wait.Wait()
	for index, failure := range failures {
		if failure != nil {
			t.Fatalf("concurrent write %d for %s: %v", index, concurrent[index], failure)
		}
		if answers[index].status != http.StatusOK {
			t.Fatalf("concurrent write %d for %s: status %d, want 200: %s",
				index, concurrent[index], answers[index].status, answers[index].body)
		}
		wantPicks(t, fmt.Sprintf("concurrent write %d", index), answers[index],
			map[string]any{"audioTrackId": fmt.Sprintf("concurrent-audio-%d", index), "subtitleTrackId": nil})
	}
	if got := countPicks(); got != bound {
		t.Fatalf("rows after %d concurrent writes past the bound: %d, want %d", concurrentWrites, got, bound)
	}
	for _, titleID := range concurrent {
		if !hasTitle(titleID) {
			t.Errorf("concurrent title %s was evicted or not stored", titleID)
		}
	}
	for _, titleID := range evicted {
		if hasTitle(titleID) {
			t.Errorf("an older title %s survived %d concurrent writes past the bound", titleID, concurrentWrites)
		}
	}
	wantPicks(t, "a concurrent title's stored picks", send(t, appClient, http.MethodGet,
		base+"/api/v1/titles/"+concurrent[0]+"/track-picks", bearer(credential), nil),
		map[string]any{"audioTrackId": "concurrent-audio-0", "subtitleTrackId": nil})
}
