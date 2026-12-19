//go:build integration

package playback

import (
	"context"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/metrics"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// ownPlaybackPool opens a migrated database no other test writes to. The path
// of the DSN is set, not the parsed config: a config's ConnString is the string
// it was parsed from, so a pool opened from it reaches the shared database,
// where another test's live playbacks would be counted.
func ownPlaybackPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	database := servertest.NewDatabase(t)
	dsn, err := url.Parse(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	dsn.Path = "/" + database.Name
	pool, err := dbtest.OpenDSN(context.Background(), dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func activeGauge(t *testing.T, pool *pgxpool.Pool) map[string]float64 {
	t.Helper()
	recorder := httptest.NewRecorder()
	metrics.Handler(Collectors(pool, Silence)...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	out := map[string]float64{}
	for _, line := range strings.Split(body, "\n") {
		if rest, ok := strings.CutPrefix(line, "jellyscale_playbacks_active{"); ok {
			labels, value, _ := strings.Cut(rest, "} ")
			n := 0.0
			if _, err := fmt.Sscan(value, &n); err != nil {
				t.Fatalf("bad active gauge line %q: %v", line, err)
			}
			out[labels] = n
		}
	}
	for _, labels := range []string{
		`delivery="file",state="playing"`, `delivery="converted",state="playing"`, `delivery="reencoded",state="playing"`,
		`delivery="file",state="paused"`, `delivery="converted",state="paused"`, `delivery="reencoded",state="paused"`,
	} {
		if _, ok := out[labels]; !ok {
			t.Errorf("/metrics has no jellyscale_playbacks_active{%s}", labels)
		}
	}
	return out
}

// Active playbacks are read from Postgres at scrape time, by state and delivery
// kind, and only live ones are counted.
func TestActivePlaybacksAreGaugedByStateAndDelivery(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	titleID, deviceID := uuid.NewString(), uuid.NewString()
	insert := func(plan string, paused, live bool) {
		t.Helper()
		reported := "now() - interval '10 seconds'"
		ended := "NULL"
		if !live {
			reported = "now() - interval '10 minutes'"
		}
		if plan == "{}" && !live {
			ended = "now()"
		}
		_, err := pool.Exec(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, paused, reported_at, ended_at)
			VALUES ($1, $2::uuid, gen_random_uuid(), $3::uuid, gen_random_uuid(), $4::jsonb, 0, 0, $5, `+reported+`, `+ended+`)`,
			[]byte(uuid.NewString()), deviceID, titleID, plan, paused)
		if err != nil {
			t.Fatal(err)
		}
	}
	livePlans := []struct {
		plan   string
		paused bool
	}{
		{`{}`, false}, {`{"delivery":""}`, true},
		{`{"delivery":"hls","reencoded":false}`, false}, {`{"delivery":"hls","reencoded":false}`, true},
		{`{"delivery":"hls","reencoded":true}`, false}, {`{"delivery":"hls","reencoded":true}`, true},
	}
	for _, each := range livePlans {
		insert(each.plan, each.paused, true)
	}
	// An ended playback and a silent one are not live, even with fresh-looking fields.
	insert(`{}`, false, false)
	insert(`{"delivery":"hls","reencoded":false}`, true, false)

	got := activeGauge(t, pool)
	for labels, n := range got {
		if n != 1 {
			t.Errorf("jellyscale_playbacks_active{%s} = %v, want 1", labels, n)
		}
	}
	// The scrape carries no identity.
	recorder := httptest.NewRecorder()
	metrics.Handler(Collectors(pool, Silence)...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if strings.Contains(recorder.Body.String(), titleID) || strings.Contains(recorder.Body.String(), deviceID) {
		t.Error("/metrics carries a title or device id")
	}
}

// A live report persists whether the playback is paused, so the active gauge
// can tell playing from paused.
func TestReportPersistsPaused(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	deviceID, playbackID := uuid.NewString(), uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_at)
		VALUES ($1::uuid, $2, $3::uuid, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}', 0, 0, now())`,
		playbackID, []byte(uuid.NewString()), deviceID)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{Pool: pool, Silence: Silence}
	paused := func() bool {
		t.Helper()
		var value bool
		if err := pool.QueryRow(ctx, `SELECT paused FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if _, err := service.Report(ctx, deviceID, playbackID, 0, true); err != nil {
		t.Fatal(err)
	}
	if !paused() {
		t.Error("a paused report did not persist paused")
	}
	if _, err := service.Report(ctx, deviceID, playbackID, 0, false); err != nil {
		t.Fatal(err)
	}
	if paused() {
		t.Error("a playing report left paused true")
	}
}
