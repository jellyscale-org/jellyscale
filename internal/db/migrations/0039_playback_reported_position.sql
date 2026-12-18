-- A playback's latest reported position, kept apart from position_ms (the
-- last position where it moved a place), so a playback switched to another
-- profile keeps tracking progress, conversion fall-behind and starts while its
-- place stays still. Additive: an earlier release ignores the column, its
-- inserts leave it null, and readers fall back to position_ms; minimum_revision
-- is not raised.
ALTER TABLE playbacks ADD COLUMN reported_position_ms bigint;
UPDATE playbacks SET reported_position_ms = COALESCE(position_ms, file_start_ms);
