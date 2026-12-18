//go:build integration

package metrics

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"jellyscale/internal/db"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A pool's outage is its own: while Postgres is away the active gauge is 1 and
// the outage counter rises; once it comes back, the recovery, its duration and
// the total time away are reported.
func TestPoolReportsPostgresOutagesAndRecoveries(t *testing.T) {
	ctx := context.Background()
	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	pool, err := dbtest.OpenDSN(ctx, proxy.DSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	scrape := func() string {
		recorder := httptest.NewRecorder()
		Handler(Pool{Pool: pool}).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
		return recorder.Body.String()
	}
	text := scrape()
	for series, want := range map[string]float64{
		"jellyscale_db_outage_active":        0,
		"jellyscale_db_outages_total":        0,
		"jellyscale_db_recoveries_total":     0,
		"jellyscale_db_outage_seconds_total": 0,
		"jellyscale_db_last_outage_seconds":  0,
	} {
		if got := seriesValue(t, text, series); got != want {
			t.Errorf("%s = %v before any outage, want %v", series, got, want)
		}
	}

	proxy.Away()
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	_, _ = pool.Exec(checkCtx, "SELECT 1")
	cancel()
	servertest.WaitUntil(t, "Postgres to be marked away", func() bool {
		return db.Of(pool).Away()
	})
	text = scrape()
	if got := seriesValue(t, text, "jellyscale_db_outage_active"); got != 1 {
		t.Errorf("active = %v during an outage, want 1", got)
	}
	if got := seriesValue(t, text, "jellyscale_db_outages_total"); got != 1 {
		t.Errorf("outages = %v after one outage, want 1", got)
	}
	if got := seriesValue(t, text, "jellyscale_db_recoveries_total"); got != 0 {
		t.Errorf("recoveries = %v during an outage, want 0", got)
	}
	if got := seriesValue(t, text, "jellyscale_db_last_outage_seconds"); got != 0 {
		t.Errorf("last outage = %v during the first outage, want 0", got)
	}

	proxy.Back()
	servertest.WaitUntil(t, "Postgres to be marked back", func() bool {
		return !db.Of(pool).Away()
	})
	text = scrape()
	if got := seriesValue(t, text, "jellyscale_db_outage_active"); got != 0 {
		t.Errorf("active = %v after recovery, want 0", got)
	}
	if got := seriesValue(t, text, "jellyscale_db_outages_total"); got != 1 {
		t.Errorf("outages = %v after one outage, want 1", got)
	}
	if got := seriesValue(t, text, "jellyscale_db_recoveries_total"); got != 1 {
		t.Errorf("recoveries = %v after recovery, want 1", got)
	}
	if got := seriesValue(t, text, "jellyscale_db_last_outage_seconds"); got <= 0 {
		t.Errorf("last outage = %v after recovery, want greater than 0", got)
	}
	if total, last := seriesValue(t, text, "jellyscale_db_outage_seconds_total"), seriesValue(t, text, "jellyscale_db_last_outage_seconds"); total < last {
		t.Errorf("total outage %v is less than the last outage %v", total, last)
	}
}
