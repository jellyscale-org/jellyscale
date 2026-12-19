-- What Play counted when it refused a conversion as machines-too-slow, kept in
-- that failure's record as JSON: the workers and the cores each held, the spec
-- asked for and its cost. The operator reads it with the playback trace to tell
-- a machine that is too slow from a worker that was not counted. NULL for every
-- other failure. It names no film, file, place, viewer or device. Additive and
-- forward-only: earlier releases ignore the column and write rows without it;
-- minimum_revision is not raised.
ALTER TABLE playback_failures ADD COLUMN inputs jsonb;
