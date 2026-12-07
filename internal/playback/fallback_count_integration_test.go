//go:build integration

package playback

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/metrics"
	"jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

// A stream whose index proved wrong is counted once on the metrics page when its first segment is asked for after
// the change, however many more it asks for, and each stream so is counted. The copy's segment is stored, so the
// stream sends it and no worker is needed.
func TestEachStreamThatGoesOnAsAnEncodeIsCountedOnce(t *testing.T) {
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	settings, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	settings.ConnConfig.Database = database.Name
	pool, err := dbtest.OpenDSN(ctx, settings.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	segments := store.NewPosix(t.TempDir())
	stream := PlanStream{Hash: strings.Repeat("c", 32), Fallback: &PlanFallback{Spec: spec.Spec{Recode: "h264"}, Hash: strings.Repeat("f", 32)}}
	for _, key := range []string{"segments/" + stream.Hash + "/init.mp4", "segments/" + stream.Hash + "/3.mp4"} {
		if err := segments.Put(ctx, key, strings.NewReader("stored")); err != nil {
			t.Fatal(err)
		}
	}
	service := &Service{Pool: pool, Making: &transcode.Jobs{Pool: pool, Segments: segments}}
	send := func(viewer transcode.Viewer) {
		t.Helper()
		found, err := service.made(ctx, stream, true, viewer, 3, 0)
		if err != nil {
			t.Fatal(err)
		}
		found.Close()
	}

	before := fallbacksCounted(t)
	first := transcode.Viewer{PlaySessionID: uuid.NewString(), UserID: uuid.NewString(), DeviceID: "tv"}
	send(first)
	send(first)
	if got := fallbacksCounted(t); got != before+1 {
		t.Errorf("one stream that asked twice after the change was counted %v times, want once", got-before)
	}
	send(transcode.Viewer{PlaySessionID: uuid.NewString(), UserID: uuid.NewString(), DeviceID: "phone"})
	if got := fallbacksCounted(t); got != before+2 {
		t.Errorf("two streams were counted %v times, want twice", got-before)
	}
}

// fallbacksCounted is jellyscale_copy_fallbacks_total as the metrics page says it.
func fallbacksCounted(t *testing.T) float64 {
	t.Helper()
	recorder := httptest.NewRecorder()
	metrics.Handler(transcode.Collectors()...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if value, ok := strings.CutPrefix(line, "jellyscale_copy_fallbacks_total "); ok {
			counted, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatal(err)
			}
			return counted
		}
	}
	t.Fatal("the metrics page has no jellyscale_copy_fallbacks_total")
	return 0
}
