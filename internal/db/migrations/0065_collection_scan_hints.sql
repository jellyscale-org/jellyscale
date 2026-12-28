-- Authoritative, coalescing queue of folder hints for targeted media discovery.
-- Hints are untrusted and lossy: workers always inspect authoritative storage
-- before mutating the catalogue. LISTEN/NOTIFY on jellyscale_collection
-- accelerates wakeup without replacing polling fallback.
--
-- Additive and forward-only: earlier releases ignore this table, so
-- minimum_revision is not raised.

CREATE TABLE scan_hints (
    location text NOT NULL,
    folder text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('folder', 'reconcile')),
    needs_stability boolean NOT NULL DEFAULT false,
    attempts integer NOT NULL DEFAULT 0,
    observed jsonb,
    worker text,
    lease_expires_at timestamptz,
    first_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    settle_after timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (location, folder, kind)
);

CREATE INDEX scan_hints_settle_idx ON scan_hints (settle_after);
