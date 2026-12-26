-- What a playback keeps across replicas to escalate repeatedly starved
-- unlocked playback without oscillating back to a configuration that failed.
--
-- incident_count counts distinct starvation incidents since the last 40 s
-- healthy reset window (individual segment retries inside an open incident do
-- not increment it). A healthy recovery window resets it to 0 alongside the
-- four incident budget columns.
--
-- failed_configs records fixed configuration keys (delivery/spec hashes) that
-- have already failed or starved on this playback so escalation never loops
-- back to a configuration that already failed. Kept for the life of the
-- playback.
--
-- Additive and forward-only: older replicas neither read nor write these
-- columns, so minimum_revision is not raised.
ALTER TABLE playbacks
    ADD COLUMN incident_count integer NOT NULL DEFAULT 0,
    ADD COLUMN failed_configs text[] NOT NULL DEFAULT '{}';
