-- Additive columns for remote watcher discovery hints, status heartbeats, and
-- cross-replica catch-up cooldown tracking.
-- Earlier releases ignore these columns, so minimum_revision is not raised.

ALTER TABLE scan_hints
    ADD COLUMN external boolean NOT NULL DEFAULT false;

ALTER TABLE collection_watch_status
    ADD COLUMN remote_health text CHECK (remote_health IS NULL OR remote_health IN ('healthy', 'degraded', 'partial', 'unsupported')),
    ADD COLUMN remote_reason text NOT NULL DEFAULT '',
    ADD COLUMN remote_watch_count integer NOT NULL DEFAULT 0 CHECK (remote_watch_count >= 0),
    ADD COLUMN remote_updated_at timestamptz,
    ADD COLUMN remote_last_catch_up_at timestamptz;
