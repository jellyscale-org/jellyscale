-- Per-class capacity ratings learned by each worker, and whether a helper holds
-- only its share of its cost. All columns are additive and forward-only.

ALTER TABLE transcode_nodes ADD COLUMN class_cores jsonb NOT NULL DEFAULT '{}';
ALTER TABLE transcode_jobs ADD COLUMN shared boolean NOT NULL DEFAULT false;
