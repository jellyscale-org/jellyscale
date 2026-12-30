-- Proactive subtitle preparation priority and durable completion watermarks.
-- Earlier releases ignore these columns and default priority to 0
-- (viewer-requested), so minimum_revision is not raised.

ALTER TABLE subtitle_jobs
    ADD COLUMN priority smallint NOT NULL DEFAULT 0,
    ADD COLUMN location text NOT NULL DEFAULT '';

-- Order queued and reclaimable claims by priority then FIFO without scanning
-- completed or failed rows.
CREATE INDEX subtitle_jobs_claim_idx ON subtitle_jobs (priority, created_at)
    WHERE state IN ('queued', 'running');

-- Durable idempotency watermarks survive the 24-hour subtitle_jobs sweep,
-- worker restarts, and rolling upgrades.
ALTER TABLE media_sources
    ADD COLUMN subtitles_prepared_etag text,
    ADD COLUMN images_prepared_etag text;

ALTER TABLE side_files
    ADD COLUMN prepared_token text;
