-- Scheduled scans: cluster-wide periodic scans, gradual loss tracking across
-- unrequested scans since the last requested scan, grace window tracking for
-- half-done moves/renames/swaps, and quiet scheduled scan report preservation.
--
-- All additions are backward-compatible and additive with safe defaults so
-- older binaries keep functioning on existing trigger values and columns.
-- Before rolling back to an older release, remove scan.interval from the
-- configuration file (older releases refuse unknown config keys) and ensure no
-- scans row with trigger = 'scheduled' is left in 'waiting' or 'running'.

ALTER TABLE scans DROP CONSTRAINT scans_trigger_check;
ALTER TABLE scans ADD CONSTRAINT scans_trigger_check
    CHECK (trigger IN ('start', 'request', 'check', 'missing', 'scheduled'));

-- changed is true for scans that modified the collection, emitted new notes,
-- or were not scheduled. Quiet scheduled scans set changed = false so the
-- report keeps showing the last meaningful scan alongside a one-line notice.
ALTER TABLE scans
    ADD COLUMN changed boolean NOT NULL DEFAULT true;

-- Tracks files hidden by unrequested scans since the last requested scan so
-- gradual losses across scheduled scans still trip the more-than-half hold.
ALTER TABLE media_sources
    ADD COLUMN lost_since_request boolean NOT NULL DEFAULT false,
    ADD COLUMN lost_location text;

CREATE INDEX media_sources_lost_since_request_idx
    ON media_sources (lost_location)
    WHERE lost_since_request;

-- Tracks when a scheduled scan first observed a pending rename, split, join,
-- or identifier adoption on a title so it waits out the grace window across
-- stateless worker replicas.
CREATE TABLE scan_pending_changes (
    item_id uuid PRIMARY KEY REFERENCES items ON DELETE CASCADE,
    first_seen_at timestamptz NOT NULL,
    -- Set only when a scheduled scan deferred a conflicting-identifier file
    -- that would have replaced or covered the title's missing file. Used so
    -- unrelated pending rename or identifier timers never backdate a loss.
    loss_started_at timestamptz
);
