-- Per-location media discovery status for operator tooling and metrics.
-- Persists watcher health, effective discovery mode, fallback/partial reasons,
-- missed-event recovery needs when scheduled scans are off, and the last
-- successful full reconciliation timestamp per location.
--
-- Additive and forward-only: earlier releases ignore this table, so
-- minimum_revision is not raised.

CREATE TABLE collection_watch_status (
    location text PRIMARY KEY,
    configured_mode text NOT NULL,
    effective_mode text NOT NULL CHECK (effective_mode IN ('inotify', 'scheduled-only', 'none')),
    health text NOT NULL CHECK (health IN ('healthy', 'degraded', 'partial', 'unsupported', 'disabled', 'standby')),
    reason text NOT NULL DEFAULT '',
    watch_count integer NOT NULL DEFAULT 0,
    owner text NOT NULL DEFAULT '',
    is_leader boolean NOT NULL DEFAULT false,
    missed_events_at timestamptz,
    missed_events_reason text NOT NULL DEFAULT '',
    last_reconciled_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
