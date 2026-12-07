-- A shared re-encode: how much film a playback has stored ahead of its last
-- reported position, and what the spec last fell behind for. The playback's
-- report keeps the sample on its own row, so every replica answers the same; the
-- spec's record says which workers were too slow (or that the made location was)
-- and refuses the same arrangement at Play until a worker joins or a share frees.

ALTER TABLE playbacks ADD COLUMN made_ms bigint;
ALTER TABLE playbacks ADD COLUMN made_at timestamptz;

ALTER TABLE spec_generations ADD COLUMN slow_workers text[] NOT NULL DEFAULT '{}';
ALTER TABLE spec_generations ADD COLUMN slow_cause text NOT NULL DEFAULT '';
ALTER TABLE spec_generations ADD COLUMN slow_at timestamptz;

-- Why a job that fell behind was slow, as its worker saw it: the machines or the
-- made location. Written while the job runs and with its end.
ALTER TABLE transcode_jobs ADD COLUMN slow_cause text NOT NULL DEFAULT '';
