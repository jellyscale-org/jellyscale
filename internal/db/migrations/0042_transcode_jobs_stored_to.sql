-- How far the run of stored pieces a job stopped at reaches. A job's row says what
-- it made, start_segment up to next_segment, and no two rows claim a piece; the
-- pieces an earlier play left past where the job stopped are in no row, and this
-- says where they end so the fall-behind rule counts them as made. 0 for a job that
-- stopped at none. Additive and forward-only: earlier releases ignore the column and
-- a job they queue leaves the default; minimum_revision is not raised.
ALTER TABLE transcode_jobs ADD COLUMN stored_to integer NOT NULL DEFAULT 0;
