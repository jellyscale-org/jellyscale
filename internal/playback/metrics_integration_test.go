//go:build integration

package playback

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/metrics"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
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
	return out
}

// signedInDevice is a device of its own account, signed in as the app given.
func signedInDevice(t *testing.T, pool *pgxpool.Pool, app string) string {
	t.Helper()
	ctx := context.Background()
	account, profile, device := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts (id, issuer, subject, name, groups, approved) VALUES ($1::uuid, 'https://idp.test', $2, 'Test Viewer', '{}', true)`, []any{account, account}},
		{`INSERT INTO profiles (id, account_id, name, limited) VALUES ($1::uuid, $2::uuid, 'Default', false)`, []any{profile, account}},
		// A web device, and no other, has a page key.
		{`INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash, page_key_hash)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'https://idp.test', 'jellyscale', $5, CASE WHEN $4 = 'web' THEN $5::bytea END)`,
			[]any{device, account, profile, app, []byte(uuid.NewString())[:32]}},
	} {
		if _, err := pool.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	return device
}

// Active playbacks are read from Postgres at scrape time, by app, state and
// delivery kind, and only live ones are counted. Every series is there, at zero
// where nothing plays. A device of no known app, and one that signed out while
// its playback still runs, count as other.
func TestActivePlaybacksAreGaugedByAppStateAndDelivery(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	titleID := uuid.NewString()
	insert := func(device, plan string, paused, live bool) {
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
			[]byte(uuid.NewString()), device, titleID, plan, paused)
		if err != nil {
			t.Fatal(err)
		}
	}

	want := map[string]float64{}
	for _, app := range []string{"web", "android-tv", "android-mobile", "apple-mobile", "other"} {
		for _, state := range []string{"playing", "paused"} {
			for _, delivery := range []string{"file", "converted", "reencoded"} {
				want[fmt.Sprintf(`app=%q,delivery=%q,state=%q`, app, delivery, state)] = 0
			}
		}
	}
	check := func(when string) {
		t.Helper()
		got := activeGauge(t, pool)
		if !maps.Equal(got, want) {
			t.Errorf("%s: jellyscale_playbacks_active = %v, want %v", when, got, want)
		}
	}
	check("with nothing playing")

	web := signedInDevice(t, pool, "web")
	for _, each := range []struct {
		device, app, plan, delivery string
		paused                      bool
	}{
		{web, "web", `{}`, "file", false},
		// A second playback of one app adds to its series.
		{signedInDevice(t, pool, "web"), "web", `{"delivery":""}`, "file", false},
		{signedInDevice(t, pool, "android-tv"), "android-tv", `{"delivery":"hls","reencoded":false}`, "converted", false},
		{signedInDevice(t, pool, "android-mobile"), "android-mobile", `{"delivery":"hls","reencoded":true}`, "reencoded", true},
		{signedInDevice(t, pool, "apple-mobile"), "apple-mobile", `{"delivery":""}`, "file", true},
		{signedInDevice(t, pool, "a-name-an-app-made-up"), "other", `{"delivery":"hls","reencoded":false}`, "converted", true},
		// No device row: it signed out while this playback still runs.
		{uuid.NewString(), "other", `{"delivery":"hls","reencoded":true}`, "reencoded", false},
	} {
		insert(each.device, each.plan, each.paused, true)
		state := "playing"
		if each.paused {
			state = "paused"
		}
		want[fmt.Sprintf(`app=%q,delivery=%q,state=%q`, each.app, each.delivery, state)]++
	}
	// An ended playback and a silent one are not live, even with fresh-looking fields.
	insert(web, `{}`, false, false)
	insert(web, `{"delivery":"hls","reencoded":false}`, true, false)

	check("with playbacks of every app")
	total := 0.0
	for _, n := range activeGauge(t, pool) {
		total += n
	}
	if total != 7 {
		t.Errorf("the gauge counts %v playbacks across apps, want the 7 live ones", total)
	}
	// The scrape carries no identity.
	recorder := httptest.NewRecorder()
	metrics.Handler(Collectors(pool, Silence)...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	for _, forbidden := range []string{titleID, web, "a-name-an-app-made-up"} {
		if strings.Contains(recorder.Body.String(), forbidden) {
			t.Errorf("/metrics carries %q", forbidden)
		}
	}
}

// A live report persists whether the playback is paused, so the active gauge
// can tell playing from paused.
func TestReportPersistsPaused(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	deviceID, playbackID := livePlayback(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET reported_at = now() WHERE id = $1::uuid`, playbackID); err != nil {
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

// Segment refusals coming from transcode's ErrNoWorker and ErrBusy are not
// double-counted by playback, while store errors count unavailable while waiting
// and playback_ended once recovery budget is exhausted.
func TestSegmentRefusalMetricsWithPostgresRecovery(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	playbackID, deviceID := uuid.NewString(), uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_at)
		VALUES ($1::uuid, $2, $3::uuid, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{"delivery":"hls","reencoded":true,"activeStream":"video","streams":{"video":{"reencoded":true,"lengthMs":60000,"hash":"invented-hash"}}}', 0, 0, now())`,
		playbackID, []byte(uuid.NewString()), deviceID)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{Pool: pool, Silence: Silence, Recovery: 7 * time.Second, Hold: 2 * time.Second}
	link := Link{
		PlaybackID: playbackID,
		Plan: Plan{
			Delivery:     "hls",
			ActiveStream: "video",
			Streams:      map[string]PlanStream{"video": {Reencoded: true, LengthMs: 60000, Hash: "invented-hash"}},
		},
	}

	beforeUnavail := segmentRefusalCount(t, "unavailable")
	beforeEnded := segmentRefusalCount(t, "playback_ended")
	expired := make(chan struct{})
	close(expired)
	ask := segmentAsk{begin: time.Now().Add(-2 * time.Second), expired: expired}

	if err := service.segmentFailed(ctx, link, "video", link.Plan.Streams["video"], ask, transcode.ErrNoWorker); !errors.Is(err, WaitAgain) {
		t.Fatalf("ErrNoWorker = %v, want WaitAgain", err)
	}
	if err := service.segmentFailed(ctx, link, "video", link.Plan.Streams["video"], ask, transcode.ErrBusy); !errors.Is(err, WaitAgain) {
		t.Fatalf("ErrBusy = %v, want WaitAgain", err)
	}
	if got := segmentRefusalCount(t, "unavailable") - beforeUnavail; got != 0 {
		t.Errorf("unavailable rose by %v on ErrNoWorker/ErrBusy (double-count!), want 0", got)
	}

	// Non-transcode-counted error (ErrTimeout) counts unavailable.
	if err := service.segmentFailed(ctx, link, "video", link.Plan.Streams["video"], ask, transcode.ErrTimeout); !errors.Is(err, WaitAgain) {
		t.Fatalf("timeout error = %v, want WaitAgain", err)
	}
	if got := segmentRefusalCount(t, "unavailable") - beforeUnavail; got != 1 {
		t.Errorf("unavailable rose by %v on timeout error, want 1", got)
	}

	// FailedError ends the playback through segmentFailed -> playback_ended.
	if err := service.segmentFailed(ctx, link, "video", link.Plan.Streams["video"], ask, transcode.FailedError{Reason: "invented job failure"}); !errors.Is(err, Ended) {
		t.Fatalf("failed job error = %v, want Ended", err)
	}
	if got := segmentRefusalCount(t, "playback_ended") - beforeEnded; got != 1 {
		t.Errorf("playback_ended rose by %v on failed job, want 1", got)
	}

	// Canceled or caller-deadline-exceeded cut preserves context error and never increments unavailable.
	beforeUnavail = segmentRefusalCount(t, "unavailable")
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	copyStream := PlanStream{Reencoded: false, LengthMs: 60000, ReadingID: uuid.NewString()}
	if _, err := service.cut(canceledCtx, link, copyStream); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cut = %v, want context.Canceled", err)
	}
	expiredCtx, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancelExpired()
	if _, err := service.cut(expiredCtx, link, copyStream); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline-exceeded cut = %v, want context.DeadlineExceeded", err)
	}
	if got := segmentRefusalCount(t, "unavailable") - beforeUnavail; got != 0 {
		t.Errorf("canceled/expired cut rose unavailable by %v, want 0", got)
	}

	// Under a request tracker, waitOut returning context.DeadlineExceeded after ErrBusy
	// preserves busy and never commits unavailable.
	beforeBusy := segmentRefusalCount(t, "busy")
	beforeUnavail = segmentRefusalCount(t, "unavailable")
	deadlineCtx, cancelDeadline := context.WithCancel(ctx)
	cancelDeadline()
	trackedCtx, refusal := transcode.TrackSegmentRefusal(deadlineCtx)
	transcode.RecordSegmentRefusal(trackedCtx, "busy")
	if err := service.segmentFailed(trackedCtx, link, "video", link.Plan.Streams["video"], ask, transcode.ErrBusy); !errors.Is(err, context.Canceled) {
		t.Logf("segmentFailed returned %v", err)
	}
	refusal.Commit("unavailable")
	if got := segmentRefusalCount(t, "busy") - beforeBusy; got != 1 {
		t.Errorf("busy rose by %v, want 1", got)
	}
	if got := segmentRefusalCount(t, "unavailable") - beforeUnavail; got != 0 {
		t.Errorf("unavailable rose by %v, want 0", got)
	}
}
