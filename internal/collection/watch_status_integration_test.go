//go:build integration

package collection

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

func gatherMetricFamilies(t *testing.T, collector prometheus.Collector) []*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(collector)
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() failed: %v", err)
	}
	return fams
}

func metricGauge(t *testing.T, fams []*dto.MetricFamily, name, location string) (float64, bool) {
	t.Helper()
	for _, fam := range fams {
		if fam.GetName() != name {
			continue
		}
		for _, m := range fam.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "location" && lp.GetValue() == location {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

func writeWatchStatusFilm(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), nonBlankTestBytes(42, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWatchStatusPersistenceAndStandbyProtection(t *testing.T) {
	ctx := context.Background()
	pool := openWhiteboxPool(t, servertest.NewDatabase(t))

	// Worker A actively watches films.
	if err := SaveWatchStatus(ctx, pool, "worker-a", WatchStatus{
		Location:       "films",
		ConfiguredMode: "auto",
		EffectiveMode:  "inotify",
		Health:         "healthy",
		WatchCount:     7,
		IsLeader:       true,
	}); err != nil {
		t.Fatal(err)
	}

	// Standby Worker B must NOT overwrite Worker A's healthy status.
	if err := SaveWatchStatus(ctx, pool, "worker-b", WatchStatus{
		Location:       "films",
		ConfiguredMode: "auto",
		EffectiveMode:  "scheduled-only",
		Health:         "standby",
		Reason:         "watched by another worker",
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Health != "healthy" || rows[0].WatchCount != 7 {
		t.Fatalf("standby worker overwrote healthy status: %+v", rows)
	}

	// Non-leader Worker C with local degraded/unsupported/disabled status must
	// NOT overwrite Worker A's fresh active leader row either.
	for _, attempt := range []WatchStatus{
		{Location: "films", ConfiguredMode: "auto", EffectiveMode: "scheduled-only", Health: "degraded", Reason: "statfs failed"},
		{Location: "films", ConfiguredMode: "auto", EffectiveMode: "scheduled-only", Health: "unsupported", Reason: "nfs mount detected via statfs"},
		{Location: "films", ConfiguredMode: "off", EffectiveMode: "scheduled-only", Health: "disabled", Reason: "disabled by configuration"},
	} {
		if err := SaveWatchStatus(ctx, pool, "worker-c", attempt); err != nil {
			t.Fatal(err)
		}
	}
	rows, err = ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Health != "healthy" || !rows[0].IsLeader {
		t.Fatalf("non-leader worker overwrote leader status: %+v", rows)
	}

	// Worker B taking over as leader (partial) DOES overwrite Worker A's row.
	if err := SaveWatchStatus(ctx, pool, "worker-b", WatchStatus{
		Location:       "films",
		ConfiguredMode: "auto",
		EffectiveMode:  "inotify",
		Health:         "partial",
		Reason:         "unreadable subdirectory skipped",
		WatchCount:     6,
		IsLeader:       true,
	}); err != nil {
		t.Fatal(err)
	}
	rows, err = ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Health != "partial" || rows[0].Reason != "unreadable subdirectory skipped" {
		t.Fatalf("new leader did not update status: %+v", rows)
	}

	// Delayed stop from Worker A must NOT overwrite Worker B's active row.
	if err := SaveWatchStatus(ctx, pool, "worker-a", WatchStatus{
		Location:       "films",
		ConfiguredMode: "auto",
		EffectiveMode:  "none",
		Health:         "standby",
		Reason:         "worker stopped",
	}); err != nil {
		t.Fatal(err)
	}
	rows, err = ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Health != "partial" {
		t.Fatalf("old leader stop overwrote new leader status: %+v", rows)
	}
}

func TestWatchStatusMissedEventsReconciliationAndMetrics(t *testing.T) {
	ctx := context.Background()
	pool := openWhiteboxPool(t, servertest.NewDatabase(t))
	root := t.TempDir()
	filmDir := filepath.Join(root, "Cobalt Lantern (2024)")
	writeWatchStatusFilm(t, filmDir, "Cobalt Lantern (2024).mkv")
	disk := store.NewPosix(root)
	disk.Name = "films"
	scanner := &Scanner{
		Pool:      pool,
		Locations: []Location{{Name: "films", Files: disk}},
		Worker:    "worker-1",
		Out:       &bytes.Buffer{},
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
	}

	// Save initial status and record missed events with a title/path inside the
	// reason to verify metrics never expose it.
	if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
		Location:       "films",
		ConfiguredMode: "auto",
		EffectiveMode:  "inotify",
		Health:         "healthy",
		WatchCount:     2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordWatchMissedEvents(ctx, pool, "films", "inotify queue overflow near Cobalt Lantern (2024)/file.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
		Location:       "archive",
		ConfiguredMode: "auto",
		EffectiveMode:  "none",
		Health:         "unsupported",
		Reason:         "nfs mount detected via statfs",
	}); err != nil {
		t.Fatal(err)
	}
	if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
		Location:       "broken",
		ConfiguredMode: "auto",
		EffectiveMode:  "none",
		Health:         "degraded",
		Reason:         "inotify watch limit exhausted (ENOSPC); raise fs.inotify.max_user_watches",
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordWatchMissedEvents(ctx, pool, "broken", "inotify watch limit exhausted (ENOSPC)"); err != nil {
		t.Fatal(err)
	}

	collector := WatchStatusCollector{Pool: pool}
	fams := gatherMetricFamilies(t, collector)
	if v, ok := metricGauge(t, fams, "jellyscale_watch_missed_events_needs_scan", "films"); !ok || v != 1 {
		t.Fatalf("films missed_events_needs_scan = (%v, %v), want (1, true)", v, ok)
	}
	if _, ok := metricGauge(t, fams, "jellyscale_watch_last_reconciliation_timestamp_seconds", "films"); ok {
		t.Fatal("films last_reconciliation_timestamp_seconds should be absent before first full scan")
	}
	for _, fam := range fams {
		for _, m := range fam.GetMetric() {
			for _, lp := range m.GetLabel() {
				if strings.Contains(lp.GetValue(), "Cobalt") || strings.Contains(lp.GetValue(), ".mkv") || strings.Contains(lp.GetValue(), "overflow") {
					t.Fatalf("metric %s label %s=%q leaked sensitive text", fam.GetName(), lp.GetName(), lp.GetValue())
				}
			}
		}
	}

	// Targeted folder discovery must NOT clear missed_events_at or set last_reconciled_at.
	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: "Cobalt Lantern (2024)", Kind: HintFolder}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if didWork, _, err := scanner.runHints(ctx); err != nil || !didWork {
		t.Fatalf("runHints() = (%v, %v), want (true, nil)", didWork, err)
	}
	fams = gatherMetricFamilies(t, collector)
	if v, ok := metricGauge(t, fams, "jellyscale_watch_missed_events_needs_scan", "films"); !ok || v != 1 {
		t.Fatalf("targeted discovery cleared missed_events_needs_scan: (%v, %v)", v, ok)
	}
	if _, ok := metricGauge(t, fams, "jellyscale_watch_last_reconciliation_timestamp_seconds", "films"); ok {
		t.Fatal("targeted discovery set last_reconciliation_timestamp_seconds")
	}

	// Run a real full scan on films (archive/broken are not in scanner.Locations so stay untouched).
	if _, err := Request(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	claimed, err := scanner.claim(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("claim() = (%v, %v)", claimed, err)
	}
	beforeScan := time.Now().Add(-time.Second)
	scanner.run(ctx, *claimed)

	fams = gatherMetricFamilies(t, collector)
	if v, ok := metricGauge(t, fams, "jellyscale_watch_missed_events_needs_scan", "films"); !ok || v != 0 {
		t.Fatalf("films missed_events_needs_scan after full scan = (%v, %v), want (0, true)", v, ok)
	}
	ts, ok := metricGauge(t, fams, "jellyscale_watch_last_reconciliation_timestamp_seconds", "films")
	if !ok || ts < float64(beforeScan.Unix()) {
		t.Fatalf("films last_reconciliation_timestamp_seconds = (%v, %v), want >= %d", ts, ok, beforeScan.Unix())
	}
	if v, ok := metricGauge(t, fams, "jellyscale_watch_missed_events_needs_scan", "broken"); !ok || v != 1 {
		t.Fatalf("broken missed_events_needs_scan should stay 1 (not scanned): (%v, %v)", v, ok)
	}
	if _, ok := metricGauge(t, fams, "jellyscale_watch_last_reconciliation_timestamp_seconds", "broken"); ok {
		t.Fatal("broken should still have no last_reconciliation_timestamp_seconds")
	}

	// Verify PrintDiscoveryStatus covers healthy, partial, degraded, unsupported, disabled, and standby.
	if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
		Location:       "partial_loc",
		ConfiguredMode: "auto",
		EffectiveMode:  "inotify",
		Health:         "partial",
		Reason:         "nested non-watchable mount skipped",
		WatchCount:     3,
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	locs := []DiscoveryLocation{
		{Name: "films", Kind: "disk", Watch: "auto"},
		{Name: "partial_loc", Kind: "disk", Watch: "auto"},
		{Name: "broken", Kind: "disk", Watch: "auto"},
		{Name: "archive", Kind: "disk", Watch: "auto"},
		{Name: "manual", Kind: "disk", Watch: "off"},
		{Name: "pending", Kind: "disk", Watch: "auto"},
	}
	if err := PrintDiscoveryStatus(ctx, pool, locs, false, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"Location films (disk, watch = auto):",
		"Discovery mode: watching (inotify)",
		"Watcher health: healthy (2 directories watched)",
		"Location partial_loc (disk, watch = auto):",
		"Watcher health: partial (3 directories watched)",
		"Reason: nested non-watchable mount skipped",
		"Location broken (disk, watch = auto):",
		"Watcher health: degraded",
		"Reason: inotify watch limit exhausted (ENOSPC)",
		"events may have been missed",
		"jellyscale scan request --config <file>",
		"Location archive (disk, watch = auto):",
		"Discovery mode: none until a requested scan",
		"Watcher health: unsupported",
		"Reason: nfs mount detected via statfs",
		"Location manual (disk, watch = off):",
		"Watcher health: disabled",
		"Reason: disabled by configuration",
		"Location pending (disk, watch = auto):",
		"Watcher health: standby",
		"Last full reconciliation: never",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("PrintDiscoveryStatus missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "events may have been missed (inotify queue overflow") {
		t.Errorf("films missed-events warning should be cleared after full scan:\n%s", text)
	}
}

func TestRecordLocationReconciledPreservesNewerMissedEvents(t *testing.T) {
	ctx := context.Background()
	pool := openWhiteboxPool(t, servertest.NewDatabase(t))

	var scanID int64
	if err := pool.QueryRow(ctx, `INSERT INTO scans (trigger, state, started_at)
		VALUES ('request', 'running', clock_timestamp() - interval '10 seconds') RETURNING id`).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	// Missed event arrived AFTER the scan started.
	if err := RecordWatchMissedEvents(ctx, pool, "films", "inotify queue overflow"); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return recordLocationReconciledTx(ctx, tx, scanID, []string{"films"})
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].MissedEventsAt == nil {
		t.Fatalf("in-flight missed event was wrongly cleared: %+v", rows)
	}
	if rows[0].LastReconciledAt == nil {
		t.Fatalf("last_reconciled_at was not recorded: %+v", rows)
	}
}

func TestPrintDiscoveryStatusStaleRowAndDegradedAction(t *testing.T) {
	ctx := context.Background()
	pool := openWhiteboxPool(t, servertest.NewDatabase(t))

	if err := SaveWatchStatus(ctx, pool, "dead-worker", WatchStatus{
		Location:       "films",
		ConfiguredMode: "auto",
		EffectiveMode:  "inotify",
		Health:         "healthy",
		WatchCount:     5,
		IsLeader:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE collection_watch_status SET updated_at = clock_timestamp() - interval '5 minutes' WHERE location = 'films'"); err != nil {
		t.Fatal(err)
	}
	if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
		Location:       "broken",
		ConfiguredMode: "auto",
		EffectiveMode:  "none",
		Health:         "degraded",
		Reason:         "inotify watch limit exhausted (ENOSPC)",
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordWatchMissedEvents(ctx, pool, "broken", "inotify watch limit exhausted (ENOSPC)"); err != nil {
		t.Fatal(err)
	}
	if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
		Location:       "partial_loc",
		ConfiguredMode: "auto",
		EffectiveMode:  "inotify",
		Health:         "partial",
		Reason:         "unreadable subdirectory skipped",
		WatchCount:     2,
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	locs := []DiscoveryLocation{
		{Name: "films", Kind: "disk", Watch: "auto"},
		{Name: "broken", Kind: "disk", Watch: "auto"},
		{Name: "partial_loc", Kind: "disk", Watch: "auto"},
	}
	if err := printDiscoveryStatus(ctx, pool, locs, false, time.Now(), DefaultWatchStatusStaleAfter, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"Status freshness: stale",
		"Action: fix the cause above; watching will retry automatically.",
		"scheduled scans are off, so run jellyscale scan request --config <file> to pick up changes there.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

func TestWatchStatusCollectorFiltersPrunesAndSurfacesErrors(t *testing.T) {
	ctx := context.Background()
	pool := openWhiteboxPool(t, servertest.NewDatabase(t))

	for _, loc := range []string{"kept", "removed"} {
		if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
			Location:       loc,
			ConfiguredMode: "auto",
			EffectiveMode:  "inotify",
			Health:         "healthy",
			IsLeader:       true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Filtering to declared locations hides removed rows before pruning.
	fams := gatherMetricFamilies(t, WatchStatusCollector{Pool: pool, Locations: []string{"kept"}})
	if _, ok := metricGauge(t, fams, "jellyscale_watch_missed_events_needs_scan", "kept"); !ok {
		t.Fatal("expected kept metric")
	}
	if _, ok := metricGauge(t, fams, "jellyscale_watch_missed_events_needs_scan", "removed"); ok {
		t.Fatal("undeclared removed location leaked into filtered collector")
	}

	// PruneWatchStatus deletes undeclared rows from Postgres.
	if err := PruneWatchStatus(ctx, pool, []string{"kept"}); err != nil {
		t.Fatal(err)
	}
	rows, err := ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Location != "kept" {
		t.Fatalf("PruneWatchStatus left unexpected rows: %+v", rows)
	}

	// Query errors surface as invalid metrics instead of silent zeros.
	pool.Close()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(WatchStatusCollector{Pool: pool, Locations: []string{"kept"}})
	if _, err := reg.Gather(); err == nil {
		t.Fatal("Gather() on closed pool returned nil error, want scrape error")
	}
}

func TestRemoteWatchStatusDisplayAndStaleDetection(t *testing.T) {
	ctx := context.Background()
	pool := openWhiteboxPool(t, servertest.NewDatabase(t))

	// Active remote watcher with no local worker row (scheduled scans off).
	if err := SaveRemoteWatchStatus(ctx, pool, "remote_ok", "healthy", "", 24); err != nil {
		t.Fatal(err)
	}
	// Stale remote watcher (quiet beyond DefaultWatchStatusStaleAfter).
	if err := SaveRemoteWatchStatus(ctx, pool, "remote_quiet", "healthy", "", 15); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE collection_watch_status
		SET remote_updated_at = clock_timestamp() - interval '5 minutes'
		WHERE location = 'remote_quiet'`); err != nil {
		t.Fatal(err)
	}
	// Local worker row coexisting with a degraded remote watcher.
	if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
		Location:       "hybrid",
		ConfiguredMode: "auto",
		EffectiveMode:  "scheduled-only",
		Health:         "unsupported",
		Reason:         "nfs mount",
	}); err != nil {
		t.Fatal(err)
	}
	if err := SaveRemoteWatchStatus(ctx, pool, "hybrid", "degraded", "ENOSPC on remote host", 0); err != nil {
		t.Fatal(err)
	}

	// Saving local worker status must NOT clobber remote status fields.
	if err := SaveWatchStatus(ctx, pool, "worker-1", WatchStatus{
		Location:       "hybrid",
		ConfiguredMode: "auto",
		EffectiveMode:  "scheduled-only",
		Health:         "unsupported",
		Reason:         "nfs mount refreshed",
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	locs := []DiscoveryLocation{
		{Name: "remote_ok", Kind: "disk", Watch: "auto"},
		{Name: "remote_quiet", Kind: "disk", Watch: "auto"},
		{Name: "hybrid", Kind: "disk", Watch: "auto"},
	}
	if err := printDiscoveryStatus(ctx, pool, locs, false, time.Now(), DefaultWatchStatusStaleAfter, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"Remote watcher: healthy (24 directories watched, last heard ",
		"Remote watcher: healthy (15 directories watched, last heard ",
		"Remote freshness: stale (quiet since ",
		"Action: remote watcher has gone quiet; check the remote host",
		"Remote watcher: degraded (last heard ",
		"Remote reason: ENOSPC on remote host",
		"Reason: nfs mount refreshed",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "no automatic discovery") {
		t.Errorf("should not report 'no automatic discovery' when remote watcher is healthy or degraded/stale:\n%s", text)
	}
}

func TestRequestRemoteCatchUpPreservesStaleLocalWorkerUpdatedAt(t *testing.T) {
	ctx := context.Background()
	pool := openWhiteboxPool(t, servertest.NewDatabase(t))

	if err := SaveWatchStatus(ctx, pool, "worker-dead", WatchStatus{
		Location:       "films",
		ConfiguredMode: "auto",
		EffectiveMode:  "inotify",
		Health:         "healthy",
		WatchCount:     5,
		IsLeader:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE collection_watch_status
		SET updated_at = clock_timestamp() - interval '5 minutes'
		WHERE location = 'films'`); err != nil {
		t.Fatal(err)
	}
	var beforeUpdated time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at FROM collection_watch_status WHERE location = 'films'`).Scan(&beforeUpdated); err != nil {
		t.Fatal(err)
	}

	outcome, err := RequestRemoteCatchUp(ctx, pool, "films", "remote overflow", 0, false, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.MissedEvents || outcome.ScanQueued {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}

	var afterUpdated time.Time
	var missedAt *time.Time
	var missedReason string
	if err := pool.QueryRow(ctx, `SELECT updated_at, missed_events_at, missed_events_reason FROM collection_watch_status WHERE location = 'films'`).Scan(&afterUpdated, &missedAt, &missedReason); err != nil {
		t.Fatal(err)
	}
	if !afterUpdated.Equal(beforeUpdated) {
		t.Fatalf("updated_at changed from %s to %s; stale local worker must stay visibly stale", beforeUpdated, afterUpdated)
	}
	if missedAt == nil || missedReason != "remote overflow" {
		t.Fatalf("missed events not recorded: at=%v reason=%q", missedAt, missedReason)
	}

	var out bytes.Buffer
	if err := printDiscoveryStatus(ctx, pool, []DiscoveryLocation{{Name: "films", Kind: "disk", Watch: "auto"}}, false, time.Now(), DefaultWatchStatusStaleAfter, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Status freshness: stale") {
		t.Fatalf("expected stale local worker freshness line:\n%s", out.String())
	}
}
