-- Readers of version 2 tell WebM from Matroska and QuickTime from MP4, so every
-- film and every file beside one is read again once. A reading stays read while
-- it waits, so its film still plays.
--
-- An older replica would refuse a webm or mov film to a device that plays it,
-- and an older worker would store a reading back as reader 1. Upgrade stops
-- every replica before starting the new version, and minimum_revision is raised
-- so no older binary starts against the database.
UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 20);

-- The order readers claim a reread in, one index for films and one for what is
-- beside them: readings an older reader concluded, the oldest reader first, so
-- a claim walks one range and stops at the first it can take.
CREATE INDEX readings_reread_queue_idx ON readings (reader, attempts, queued_at DESC, id)
    WHERE kind = 'video' AND state IN ('read', 'failed');
CREATE INDEX readings_beside_reread_queue_idx ON readings (reader, attempts, queued_at DESC, id)
    WHERE kind <> 'video' AND state IN ('read', 'failed');
