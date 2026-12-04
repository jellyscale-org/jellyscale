-- One viewing on one device, from Play to its end. Playback owns this table.
-- A playback is live while it has no end and its last report is newer than the
-- silence limit (internal/playback); no column says "live".
CREATE TABLE playbacks (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- SHA-256 of the link secret. The secret itself is never stored.
    link_hash bytea NOT NULL UNIQUE,
    -- People's device and profile, by id: their tables are never read here.
    device_id uuid NOT NULL,
    profile_id uuid NOT NULL,
    title_id uuid NOT NULL,
    version_id uuid NOT NULL,
    -- What the link may send: the copy's location, key, version token, size,
    -- extension and type.
    plan jsonb NOT NULL,
    file_start_ms bigint NOT NULL,
    position_ms bigint,
    started_at timestamptz NOT NULL DEFAULT now(),
    reported_at timestamptz NOT NULL DEFAULT now(),
    ended_at timestamptz,
    -- ended, silent, film-changed or film-gone.
    ended_because text
);
