-- Shared re-encodes: a playback's delivery sample on its own row so every
-- replica agrees, the spec's record of a slow end (which workers or the made
-- location could not keep up), and a job's own cause written by its worker's
-- heartbeat and end write. All columns are additive and forward-only.

ALTER TABLE playbacks ADD COLUMN made_ms bigint;
ALTER TABLE playbacks ADD COLUMN made_at timestamptz;

ALTER TABLE spec_generations ADD COLUMN slow_workers text[] NOT NULL DEFAULT '{}';
ALTER TABLE spec_generations ADD COLUMN slow_cause text NOT NULL DEFAULT '';
ALTER TABLE spec_generations ADD COLUMN slow_at timestamptz;

ALTER TABLE transcode_jobs ADD COLUMN slow_cause text NOT NULL DEFAULT '';
