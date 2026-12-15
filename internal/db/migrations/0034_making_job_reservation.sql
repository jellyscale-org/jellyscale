-- A Play that admits a conversion reserves its capacity with a queued
-- transcode_jobs row marked reserved until the playback's first media request
-- promotes it for workers to claim. Additive and forward-only: rows inserted
-- without the column default to false (immediately claimable), and an older
-- worker ignores the column and claims it immediately, so minimum_revision is
-- not raised.

ALTER TABLE transcode_jobs ADD COLUMN reserved boolean NOT NULL DEFAULT false;
