-- Partial index so idle background Dolby Vision Profile 7 backfill checks
-- cost O(1) independent of library size instead of scanning all readings.
--
-- Additive and forward-only: earlier releases ignore this index, so
-- minimum_revision is not raised.
CREATE INDEX readings_dv_p7_backfill_idx
    ON readings (queued_at DESC, id)
    WHERE kind = 'video'
      AND state = 'read'
      AND worker IS NULL
      AND jsonb_typeof(tracks -> 'picture' -> 'dolbyVision') = 'object'
      AND tracks -> 'picture' -> 'dolbyVision' -> 'profile' = '7'::jsonb
      AND COALESCE(tracks -> 'picture' -> 'dolbyVision' ->> 'enhancementLayer', '') = '';
