-- Static budgets: each worker publishes the memory and scratch space its jobs
-- may hold, beside its cores, and each job carries what it holds of both, so
-- admission checks all three. A budget of 0, which is what a release before
-- this one writes, holds nothing.

ALTER TABLE transcode_nodes ADD COLUMN memory_budget bigint NOT NULL DEFAULT 0;
ALTER TABLE transcode_nodes ADD COLUMN scratch_budget bigint NOT NULL DEFAULT 0;

ALTER TABLE transcode_jobs ADD COLUMN memory bigint NOT NULL DEFAULT 0;
ALTER TABLE transcode_jobs ADD COLUMN scratch bigint NOT NULL DEFAULT 0;

-- An older worker knows no budget and would claim jobs past one, so no older
-- binary starts against the database.
UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 29);
