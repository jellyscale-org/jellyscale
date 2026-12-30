-- Proactive subtitle preparation priority and durable completion watermarks.
-- Earlier releases ignore subtitle_jobs.priority, so an older stream replica
-- would leave queued speculative jobs unpromoted and an older worker would
-- claim speculative NAS jobs onto viewer slots during active playback. Raise
-- minimum_revision so older binaries refuse to run against this schema.

ALTER TABLE subtitle_jobs
    ADD COLUMN priority smallint NOT NULL DEFAULT 0,
    ADD COLUMN location text NOT NULL DEFAULT '';

-- Order queued and reclaimable claims by priority then FIFO without scanning
-- completed or failed rows.
CREATE INDEX subtitle_jobs_claim_idx ON subtitle_jobs (priority, created_at)
    WHERE state IN ('queued', 'running');

-- Durable idempotency watermarks survive the 24-hour subtitle_jobs sweep,
-- worker restarts, and rolling upgrades. Beside-file watermarks record both
-- the side file's checked_token and the parent film's object_etag because
-- side-file asset keys include the film's ETag.
ALTER TABLE media_sources
    ADD COLUMN subtitles_prepared_etag text,
    ADD COLUMN images_prepared_etag text;

ALTER TABLE side_files
    ADD COLUMN prepared_token text,
    ADD COLUMN prepared_etag text;

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 69);
