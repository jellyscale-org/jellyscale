package collection

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// DefaultWatchStatusStaleAfter is how old a persisted active/degraded status
// row may be without a worker heartbeat before scan status reports it stale.
const DefaultWatchStatusStaleAfter = 2 * time.Minute

var (
	watchMissedEventsDesc = prometheus.NewDesc(
		"jellyscale_watch_missed_events_needs_scan",
		"Whether filesystem events may have been missed for a location with no scheduled scan to recover them (1 yes, 0 no). Read from Postgres at scrape time, so every worker reports the same value: take one, not a sum.",
		[]string{"location"}, nil,
	)
	watchLastReconciledDesc = prometheus.NewDesc(
		"jellyscale_watch_last_reconciliation_timestamp_seconds",
		"Unix timestamp of the last successful full reconciliation for a location. Absent until a full scan finishes for that location. Read from Postgres at scrape time, so every worker reports the same value: take one, not a sum.",
		[]string{"location"}, nil,
	)
)

// WatchStatus is the persisted discovery status for one films location.
type WatchStatus struct {
	Location           string
	ConfiguredMode     string
	EffectiveMode      string
	Health             string
	Reason             string
	WatchCount         int
	IsLeader           bool
	MissedEventsAt     *time.Time
	MissedEventsReason string
	LastReconciledAt   *time.Time
	UpdatedAt          time.Time
}

// DiscoveryLocation describes one declared films location from configuration
// for operator discovery status output.
type DiscoveryLocation struct {
	Name  string
	Kind  string // "disk" or "s3"
	Watch string // "auto", "on", or "off"
}

// SaveWatchStatus upserts a worker's view of one location's discovery status
// without modifying missed-event markers or last reconciliation timestamps.
// A non-leader worker never overwrites a fresh active leader's status row.
func SaveWatchStatus(ctx context.Context, pool *pgxpool.Pool, owner string, s WatchStatus) error {
	if pool == nil || s.Location == "" {
		return nil
	}
	configured := s.ConfiguredMode
	if configured == "" {
		configured = "auto"
	}
	_, err := pool.Exec(ctx, `INSERT INTO collection_watch_status (
			location, configured_mode, effective_mode, health, reason, watch_count, owner, is_leader, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, clock_timestamp())
		ON CONFLICT (location) DO UPDATE SET
			configured_mode = excluded.configured_mode,
			effective_mode = excluded.effective_mode,
			health = excluded.health,
			reason = excluded.reason,
			watch_count = excluded.watch_count,
			owner = excluded.owner,
			is_leader = excluded.is_leader,
			updated_at = clock_timestamp()
		WHERE excluded.is_leader
			OR NOT collection_watch_status.is_leader
			OR collection_watch_status.owner = excluded.owner
			OR collection_watch_status.owner = ''
			OR collection_watch_status.configured_mode = ''
			OR collection_watch_status.updated_at < clock_timestamp() - make_interval(secs => $9)`,
		s.Location, configured, s.EffectiveMode, s.Health, s.Reason, s.WatchCount, owner, s.IsLeader, DefaultWatchStatusStaleAfter.Seconds())
	return err
}

// PruneWatchStatus deletes persisted discovery status rows for locations that
// are no longer declared in configuration.
func PruneWatchStatus(ctx context.Context, pool *pgxpool.Pool, keep []string) error {
	if pool == nil {
		return nil
	}
	if len(keep) == 0 {
		_, err := pool.Exec(ctx, "DELETE FROM collection_watch_status")
		return err
	}
	_, err := pool.Exec(ctx, "DELETE FROM collection_watch_status WHERE NOT (location = ANY($1::text[]))", keep)
	return err
}

// RecordWatchMissedEvents marks a location as having possibly missed events
// that no scheduled scan will recover until a full reconciliation finishes.
func RecordWatchMissedEvents(ctx context.Context, pool *pgxpool.Pool, location, reason string) error {
	if pool == nil || location == "" {
		return nil
	}
	_, err := pool.Exec(ctx, `INSERT INTO collection_watch_status (
			location, configured_mode, effective_mode, health, missed_events_at, missed_events_reason, updated_at
		) VALUES ($1, '', 'none', 'standby', clock_timestamp(), $2, clock_timestamp())
		ON CONFLICT (location) DO UPDATE SET
			missed_events_at = clock_timestamp(),
			missed_events_reason = excluded.missed_events_reason,
			updated_at = clock_timestamp()`,
		location, reason)
	return err
}

// recordLocationReconciledTx updates last_reconciled_at for every location that
// answered during a finished full scan and clears missed-event markers recorded
// strictly before that scan started.
func recordLocationReconciledTx(ctx context.Context, tx pgx.Tx, scanID int64, answered []string) error {
	if len(answered) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO collection_watch_status (
			location, configured_mode, effective_mode, health, last_reconciled_at, updated_at
		)
		SELECT loc, '', 'scheduled-only', 'standby', now(), clock_timestamp()
		FROM unnest($2::text[]) AS t(loc)
		ON CONFLICT (location) DO UPDATE SET
			last_reconciled_at = excluded.last_reconciled_at,
			missed_events_at = CASE
				WHEN collection_watch_status.missed_events_at < (SELECT started_at FROM scans WHERE id = $1) THEN NULL
				ELSE collection_watch_status.missed_events_at
			END,
			missed_events_reason = CASE
				WHEN collection_watch_status.missed_events_at < (SELECT started_at FROM scans WHERE id = $1) THEN ''
				ELSE collection_watch_status.missed_events_reason
			END,
			updated_at = clock_timestamp()`,
		scanID, answered)
	return err
}

// ListWatchStatus returns all persisted per-location discovery status rows
// ordered by location name.
func ListWatchStatus(ctx context.Context, pool *pgxpool.Pool) ([]WatchStatus, error) {
	rows, err := pool.Query(ctx, `SELECT location, configured_mode, effective_mode, health, reason, watch_count,
			is_leader, missed_events_at, missed_events_reason, last_reconciled_at, updated_at
		FROM collection_watch_status
		ORDER BY location`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatchStatus
	for rows.Next() {
		var s WatchStatus
		if err := rows.Scan(
			&s.Location, &s.ConfiguredMode, &s.EffectiveMode, &s.Health, &s.Reason, &s.WatchCount,
			&s.IsLeader, &s.MissedEventsAt, &s.MissedEventsReason, &s.LastReconciledAt, &s.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// WatchStatusCollector exposes cluster-wide per-location discovery status
// metrics read from Postgres at scrape time. Labels contain only declared
// location names—never film titles, file paths, or reason text.
type WatchStatusCollector struct {
	Pool      *pgxpool.Pool
	Locations []string // Optional filter to currently declared films locations.
	Log       *slog.Logger
}

func (c WatchStatusCollector) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// Describe implements prometheus.Collector.
func (c WatchStatusCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- watchMissedEventsDesc
	ch <- watchLastReconciledDesc
}

// Collect implements prometheus.Collector.
func (c WatchStatusCollector) Collect(ch chan<- prometheus.Metric) {
	if c.Pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var (
		rows pgx.Rows
		err  error
	)
	if len(c.Locations) > 0 {
		rows, err = c.Pool.Query(ctx, `SELECT location, missed_events_at IS NOT NULL, last_reconciled_at
			FROM collection_watch_status
			WHERE location = ANY($1::text[])
			ORDER BY location`, c.Locations)
	} else {
		rows, err = c.Pool.Query(ctx, `SELECT location, missed_events_at IS NOT NULL, last_reconciled_at
			FROM collection_watch_status
			ORDER BY location`)
	}
	if err != nil {
		c.log().Warn("reading watch discovery status metrics failed", "error", err)
		ch <- prometheus.NewInvalidMetric(watchMissedEventsDesc, err)
		ch <- prometheus.NewInvalidMetric(watchLastReconciledDesc, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var location string
		var missed bool
		var lastReconciled *time.Time
		if err := rows.Scan(&location, &missed, &lastReconciled); err != nil {
			c.log().Warn("scanning watch discovery status metric row failed", "error", err)
			ch <- prometheus.NewInvalidMetric(watchMissedEventsDesc, err)
			ch <- prometheus.NewInvalidMetric(watchLastReconciledDesc, err)
			return
		}
		val := 0.0
		if missed {
			val = 1
		}
		ch <- prometheus.MustNewConstMetric(watchMissedEventsDesc, prometheus.GaugeValue, val, location)
		if lastReconciled != nil {
			ch <- prometheus.MustNewConstMetric(watchLastReconciledDesc, prometheus.GaugeValue, float64(lastReconciled.Unix()), location)
		}
	}
	if err := rows.Err(); err != nil {
		c.log().Warn("iterating watch discovery status metrics failed", "error", err)
		ch <- prometheus.NewInvalidMetric(watchMissedEventsDesc, err)
		ch <- prometheus.NewInvalidMetric(watchLastReconciledDesc, err)
	}
}

// PrintDiscoveryStatus writes the per-location discovery status report for all
// declared films locations to out.
func PrintDiscoveryStatus(ctx context.Context, pool *pgxpool.Pool, locations []DiscoveryLocation, scheduledScans bool, out io.Writer) error {
	return printDiscoveryStatus(ctx, pool, locations, scheduledScans, time.Now(), DefaultWatchStatusStaleAfter, out)
}

func printDiscoveryStatus(ctx context.Context, pool *pgxpool.Pool, locations []DiscoveryLocation, scheduledScans bool, now time.Time, staleAfter time.Duration, out io.Writer) error {
	var buf bytes.Buffer
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT location, configured_mode, effective_mode, health, reason, watch_count,
				is_leader, missed_events_at, missed_events_reason, last_reconciled_at, updated_at
			FROM collection_watch_status
			ORDER BY location`)
		if err != nil {
			return err
		}
		byLoc := map[string]WatchStatus{}
		for rows.Next() {
			var s WatchStatus
			if err := rows.Scan(
				&s.Location, &s.ConfiguredMode, &s.EffectiveMode, &s.Health, &s.Reason, &s.WatchCount,
				&s.IsLeader, &s.MissedEventsAt, &s.MissedEventsReason, &s.LastReconciledAt, &s.UpdatedAt,
			); err != nil {
				rows.Close()
				return err
			}
			byLoc[s.Location] = s
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		sorted := slices.Clone(locations)
		slices.SortFunc(sorted, func(a, b DiscoveryLocation) int {
			return strings.Compare(a.Name, b.Name)
		})
		if len(sorted) == 0 {
			_, err := fmt.Fprintln(&buf, "No films locations are declared.")
			return err
		}
		for i, loc := range sorted {
			if i > 0 {
				fmt.Fprintln(&buf)
			}
			configured := loc.Watch
			if configured == "" {
				configured = "auto"
			}
			s, hasRow := byLoc[loc.Name]
			hasWorkerRow := hasRow && s.ConfiguredMode != ""
			if !hasWorkerRow {
				s.Location = loc.Name
				s.ConfiguredMode = configured
				if scheduledScans {
					s.EffectiveMode = "scheduled-only"
				} else {
					s.EffectiveMode = "none"
				}
				switch {
				case loc.Kind == "s3":
					s.Health = "unsupported"
					s.Reason = "object storage location cannot be watched locally"
				case configured == "off":
					s.Health = "disabled"
					s.Reason = "disabled by configuration"
				default:
					s.Health = "standby"
					s.Reason = "no worker has reported status yet"
				}
			}
			formatDiscoveryLocation(&buf, loc, s, scheduledScans, hasWorkerRow, now, staleAfter)
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = buf.WriteTo(out)
	return err
}

func formatDiscoveryLocation(out io.Writer, loc DiscoveryLocation, s WatchStatus, scheduledScans, hasWorkerRow bool, now time.Time, staleAfter time.Duration) {
	configured := loc.Watch
	if configured == "" {
		configured = "auto"
	}
	fmt.Fprintf(out, "Location %s (%s, watch = %s):\n", loc.Name, loc.Kind, configured)
	fmt.Fprintf(out, "  Discovery mode: %s\n", discoveryModeLabel(s.EffectiveMode))
	if s.EffectiveMode == "inotify" && (s.Health == "healthy" || s.Health == "partial") {
		fmt.Fprintf(out, "  Watcher health: %s (%d directories watched)\n", s.Health, s.WatchCount)
	} else {
		fmt.Fprintf(out, "  Watcher health: %s\n", s.Health)
	}
	if s.Reason != "" {
		fmt.Fprintf(out, "  Reason: %s\n", s.Reason)
	}
	if hasWorkerRow && staleAfter > 0 && (s.Health == "healthy" || s.Health == "partial" || s.Health == "degraded") && !s.UpdatedAt.IsZero() && now.Sub(s.UpdatedAt) > staleAfter {
		fmt.Fprintf(out, "  Status freshness: stale (last reported %s; worker may have stopped unexpectedly)\n", s.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if s.MissedEventsAt != nil {
		when := s.MissedEventsAt.UTC().Format(time.RFC3339)
		why := s.MissedEventsReason
		if why == "" {
			why = "unknown cause"
		}
		if !scheduledScans {
			fmt.Fprintf(out, "  Missed events: events may have been missed (%s) since %s; scheduled scans are off, request a scan with: jellyscale scan request --config <file>\n", why, when)
		} else {
			fmt.Fprintf(out, "  Missed events: events may have been missed (%s) since %s; waiting for a scheduled scan to recover them.\n", why, when)
		}
	}
	switch {
	case s.Health == "degraded":
		if scheduledScans {
			fmt.Fprintln(out, "  Action: check the reason above; scheduled scans cover this location until watching recovers.")
		} else if s.MissedEventsAt != nil {
			fmt.Fprintln(out, "  Action: fix the cause above; watching will retry automatically.")
		} else {
			fmt.Fprintln(out, "  Action: fix the cause above and run jellyscale scan request --config <file> once resolved; watching will retry automatically.")
		}
	case s.Health == "partial":
		if scheduledScans {
			fmt.Fprintln(out, "  Action: fix the skipped subdirectory or nested mount so watching covers the whole location; scheduled scans cover missed folders when enabled.")
		} else if s.MissedEventsAt != nil {
			fmt.Fprintln(out, "  Action: fix the skipped subdirectory or nested mount so watching covers the whole location.")
		} else {
			fmt.Fprintln(out, "  Action: fix the skipped subdirectory or nested mount so watching covers the whole location; scheduled scans are off, so run jellyscale scan request --config <file> to pick up changes there.")
		}
	case s.EffectiveMode == "none" && s.MissedEventsAt == nil:
		fmt.Fprintln(out, "  Action: no automatic discovery; run jellyscale scan request --config <file> to discover new files.")
	}
	if s.LastReconciledAt != nil {
		fmt.Fprintf(out, "  Last full reconciliation: %s\n", s.LastReconciledAt.UTC().Format(time.RFC3339))
	} else {
		fmt.Fprintln(out, "  Last full reconciliation: never")
	}
}

func discoveryModeLabel(mode string) string {
	switch mode {
	case "inotify":
		return "watching (inotify)"
	case "scheduled-only":
		return "scheduled only"
	case "none":
		return "none until a requested scan"
	default:
		return mode
	}
}
