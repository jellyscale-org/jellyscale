//go:build integration

package playback

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"jellyscale/internal/testenv/servertest"
)

// Every api replica looks for playbacks that fell silent. Two that look at once
// write one line between them.
func TestASilentPlaybackIsLoggedByOneReplica(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	device, playbackID := signedInDevice(t, pool, "android-tv"), uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_at)
		VALUES ($1::uuid, $2, $3::uuid, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}', 0, 5000, now() - interval '10 minutes')`,
		playbackID, []byte(uuid.NewString()), device); err != nil {
		t.Fatal(err)
	}
	// The row is held, so both replicas are inside their statements at once.
	holding, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holding.Rollback(ctx) }()
	if _, err := holding.Exec(ctx, `SELECT 1 FROM playbacks WHERE id = $1::uuid FOR UPDATE`, playbackID); err != nil {
		t.Fatal(err)
	}
	var written bytes.Buffer
	log := slog.New(slog.NewTextHandler(&written, nil))
	looked := make(chan error, 2)
	for range 2 {
		replica := &Service{Pool: pool, Silence: Silence, Log: log}
		go func() { looked <- replica.EndSilent(ctx) }()
	}
	servertest.WaitUntil(t, "both replicas to reach the silent playback", func() bool {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'UPDATE playbacks SET%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting == 2
	})
	if err := holding.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-looked; err != nil {
			t.Fatal(err)
		}
	}
	want := "playback=" + playbackID + " device=" + device + " app=android-tv "
	if got := written.String(); strings.Count(got, "a playback ended") != 1 || !strings.Contains(got, want) ||
		!strings.Contains(got, "reason=silent position_ms=5000") {
		t.Errorf("two replicas wrote %q, want one end line of the silent playback", got)
	}
}
