-- Capacity baseline and replaced play session carried by a job admitted as a
-- replacement of a live playback on the same viewer's device, so unchanged
-- workers can claim and help it and a replaced playback's room can be consumed
-- at most once. Additive and forward-only.

ALTER TABLE transcode_jobs ADD COLUMN admitted jsonb;
ALTER TABLE transcode_jobs ADD COLUMN replaces text NOT NULL DEFAULT '';
