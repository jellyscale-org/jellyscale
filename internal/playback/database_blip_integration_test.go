//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/metrics"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// replica is a stream replica of the check's own, in this process, whose
// Postgres is reached through a proxy the check can cut, with one film on disk.
// Nothing here signs in or scans: the check puts the rows a request reads.
type replica struct {
	t       *testing.T
	proxy   *testenv.DBProxy
	direct  *pgxpool.Pool // Postgres itself: what the check puts and reads.
	pool    *pgxpool.Pool // The replica's, through the proxy.
	service *playbacks.Service
	address string
	films   string
	film    []byte
	secret  string // Of the playback put, once there is one.
}

func startReplica(t *testing.T) *replica {
	t.Helper()
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	onDatabase := func(config *pgxpool.Config) { config.ConnConfig.Database = database.Name }
	direct, err := dbtest.OpenDSN(ctx, testenv.DatabaseURL(t), onDatabase)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(direct.Close)
	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	// Every statement goes with its text, so the proxy can tell which one it cuts.
	pool, err := dbtest.OpenDSN(ctx, proxy.DSN(), onDatabase, func(config *pgxpool.Config) {
		config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	films := t.TempDir()
	film := bytes.Repeat([]byte("a film's own bytes "), 500)
	if err := os.WriteFile(filepath.Join(films, "film.mkv"), film, 0o600); err != nil {
		t.Fatal(err)
	}
	service := &playbacks.Service{Pool: pool, Silence: playbacks.Silence}
	server, err := contract.New(&contract.Dependencies{
		DB: pool, PublicAddress: "http://127.0.0.1", Role: "stream", Playback: service,
		Stores:       map[string]store.Store{"films": store.NewPosix(films)},
		SendProgress: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	httpServer, conns := contract.NewHTTPServer(server, contract.ServerLimits{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(conns.Wrap(listener)) }()
	t.Cleanup(func() {
		_ = httpServer.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the replica in the check's process stopped: %v", err)
		}
	})
	return &replica{t: t, proxy: proxy, direct: direct, pool: pool, service: service,
		address: "http://" + listener.Addr().String(), films: films, film: film}
}

// filmPlan is the plan of a playback that sends the film on disk as it is.
func (r *replica) filmPlan() playbacks.Plan {
	r.t.Helper()
	object, err := store.NewPosix(r.films).Stat(context.Background(), "film.mkv")
	if err != nil {
		r.t.Fatal(err)
	}
	return playbacks.Plan{Location: "films", Key: "film.mkv", Token: object.ETag, Size: object.Size, Extension: ".mkv", MimeType: "video/x-matroska"}
}

// play puts a playback of a signed-in phone that plays plan, and returns its
// link up to the name of the file or stream.
func (r *replica) play(plan playbacks.Plan) string {
	r.t.Helper()
	body, err := json.Marshal(plan)
	if err != nil {
		r.t.Fatal(err)
	}
	r.secret = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	hash := sha256.Sum256([]byte(r.secret))
	account, profile, device := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts (id, issuer, subject, name, email, state) VALUES ($1::uuid, 'https://id.example.test', $2, 'Viewer', 'viewer@example.test', 'active')`,
			[]any{account, account}},
		{`INSERT INTO profiles (id, account_id, name) VALUES ($1::uuid, $2::uuid, 'Viewer')`,
			[]any{profile, account}},
		{`INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash, name)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $4, 'Phone')`,
			[]any{device, account, profile, hash[:]}},
		{`INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_at)
			VALUES ($1, $2::uuid, $3::uuid, gen_random_uuid(), gen_random_uuid(), $4::jsonb, 0, 0, now())`,
			[]any{hash[:], device, profile, string(body)}},
	} {
		if _, err := r.direct.Exec(context.Background(), statement.sql, statement.args...); err != nil {
			r.t.Fatal(err)
		}
	}
	return "/api/stream/v1/playbacks/" + r.secret + "/"
}

// retries is jellyscale_playback_database_retries_total as /metrics serves it.
func (r *replica) retries() float64 {
	r.t.Helper()
	recorder := httptest.NewRecorder()
	metrics.Handler(playbacks.Collectors(r.direct, playbacks.Silence)...).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if value, ok := strings.CutPrefix(line, "jellyscale_playback_database_retries_total "); ok {
			n, err := strconv.ParseFloat(value, 64)
			if err != nil {
				r.t.Fatalf("the retries counter reads %q: %v", value, err)
			}
			return n
		}
	}
	r.t.Fatal("/metrics has no jellyscale_playback_database_retries_total")
	return 0
}

// wantCut fails unless the proxy cut the connections on the statement it was
// armed for: a check that was never cut proves nothing.
func wantCut(t *testing.T, cut <-chan struct{}) {
	t.Helper()
	select {
	case <-cut:
	default:
		t.Fatal("the proxy never saw the statement it was armed for, so Postgres was never away")
	}
}

// wantMadeAgain fails unless the replica read again once, since before.
func (r *replica) wantMadeAgain(what string, before float64) {
	r.t.Helper()
	if made := r.retries() - before; made != 1 {
		r.t.Errorf("%s: Postgres was asked again %v times, want once", what, made)
	}
}

// A film request whose link check finds Postgres gone for a moment, as a
// switchover or a restart leaves it, is sent: the player never sees the blink,
// whichever of the check's two reads it cuts.
func TestAFilmIsSentWhenPostgresBlinksDuringItsLinkCheck(t *testing.T) {
	for name, statement := range map[string]string{
		"the playback's row":        "FROM playbacks WHERE link_hash",
		"the device's sign-in read": "FROM devices JOIN accounts",
	} {
		t.Run(name, func(t *testing.T) {
			r := startReplica(t)
			link := r.play(r.filmPlan())
			before := r.retries()
			cut := r.proxy.SeverOn(statement)
			got := fetch(t, r.address, link+"film.mkv", map[string]string{"Range": "bytes=0-99"})
			wantCut(t, cut)
			if got.status != http.StatusPartialContent || !bytes.Equal(got.body, r.film[:100]) {
				t.Errorf("a film request that found Postgres away for a moment: %d %s, want 206 and the film's first 100 bytes", got.status, got.body)
			}
			r.wantMadeAgain("the link check", before)
		})
	}
}

// The same for a segment request: a plan that offers no such stream is answered
// not-offered, which only a link that was checked can be.
func TestASegmentRequestIsAnsweredWhenPostgresBlinksDuringItsLinkCheck(t *testing.T) {
	r := startReplica(t)
	plan := r.filmPlan()
	plan.Delivery = "hls"
	link := r.play(plan)
	before := r.retries()
	cut := r.proxy.SeverOn("FROM playbacks WHERE link_hash")
	got := fetch(t, r.address, link+"p/0.mp4", nil)
	wantCut(t, cut)
	wantRefused(t, "a segment request that found Postgres away for a moment", got, http.StatusNotFound, "not-offered", "ask-operator")
	r.wantMadeAgain("the link check", before)
}

// A segment of a copy is cut on the keyframe index Postgres keeps: a read of it
// that finds Postgres gone for a moment is made again, where it used to have
// the player ask again.
func TestASegmentIsCutWhenPostgresBlinksReadingItsKeyframeIndex(t *testing.T) {
	r := startReplica(t)
	keyframes, end := []int64{0, 40_000_000, 80_000_000}, int64(120_000_000)
	reading := uuid.NewString()
	if _, err := r.direct.Exec(context.Background(), `INSERT INTO readings (id, kind, keyframe_state, keyframes, video_end)
		VALUES ($1::uuid, 'video', 'read', $2, $3)`, reading, keyframes, end); err != nil {
		t.Fatal(err)
	}
	plan := r.filmPlan()
	plan.Delivery = "hls"
	plan.Streams = map[string]playbacks.PlanStream{"p": {ReadingID: reading, IndexDigest: playbacks.IndexDigest(keyframes, end)}}
	link := r.play(plan)
	// A segment past the film's last is not offered, once the index has cut the film.
	const past = "p/99999.mp4"
	wantRefused(t, "a segment past the end, Postgres there", fetch(t, r.address, link+past, nil), http.StatusNotFound, "not-offered", "ask-operator")

	before := r.retries()
	cut := r.proxy.SeverOn("keyframe_state = 'read'")
	got := fetch(t, r.address, link+past, nil)
	wantCut(t, cut)
	wantRefused(t, "a segment past the end, Postgres away for a moment reading the index", got, http.StatusNotFound, "not-offered", "ask-operator")
	r.wantMadeAgain("the keyframe index read", before)
}

// Postgres that stays away is still reported, as before: the request is refused
// unavailable once the short wait for it is over, and is sent again when it is back.
// Postgres is seen away from the first read, so no read is made again for the wait:
// one made when the wait ends would be a read the viewer's player is not waiting for.
func TestAFilmIsRefusedUnavailableWhenPostgresStaysAway(t *testing.T) {
	r := startReplica(t)
	link := r.play(r.filmPlan())
	before := r.retries()
	r.proxy.Away()
	t.Cleanup(r.proxy.Back)
	wantRefused(t, "a film request while Postgres stays away",
		fetch(t, r.address, link+"film.mkv", map[string]string{"Range": "bytes=0-99"}), http.StatusServiceUnavailable, "unavailable", "retry")
	if !db.Of(r.pool).Away() {
		t.Fatal("the replica never saw Postgres away, so it never waited for it")
	}
	if made := r.retries() - before; made != 0 {
		t.Errorf("Postgres was asked again %v times while it stayed away, want none", made)
	}

	r.proxy.Back()
	waiting, cancel := context.WithTimeout(context.Background(), hangBound)
	defer cancel()
	if err := db.Of(r.pool).Wait(waiting); err != nil {
		t.Fatalf("Postgres was not seen back within %v", hangBound)
	}
	if got := fetch(t, r.address, link+"film.mkv", map[string]string{"Range": "bytes=0-99"}); got.status != http.StatusPartialContent {
		t.Errorf("a film request once Postgres is back: %d %s, want 206", got.status, got.body)
	}
}

// What Postgres answers, and a caller that gave up, are not a blink: a link it
// does not know is ended at once, and a canceled check ends canceled.
func TestALinkCheckIsNotMadeAgainForAnAnswerOrACallerThatGaveUp(t *testing.T) {
	r := startReplica(t)
	r.play(r.filmPlan())
	before := r.retries()
	wantRefused(t, "a link no playback was given", fetch(t, r.address, unknownLink(t), nil), http.StatusGone, "playback-ended", "play-again")
	gaveUp, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.service.OpenLink(gaveUp, r.secret); !errors.Is(err, context.Canceled) {
		t.Errorf("a link checked by a caller that gave up: %v, want it canceled", err)
	}
	if made := r.retries() - before; made != 0 {
		t.Errorf("Postgres was asked again %v times, want none", made)
	}
}
