-- Where a reading's picture starts on its file's clock, NULL until it is read
-- again: a picture that starts after its file's sound shows by it, a picture
-- without a keyframe index too. Kept apart from the stored tracks, whose shape
-- stays as it was.
ALTER TABLE readings ADD COLUMN picture_start_ms bigint;
