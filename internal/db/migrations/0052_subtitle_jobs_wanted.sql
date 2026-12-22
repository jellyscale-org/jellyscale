-- The windows of a picture subtitle track that a viewer asked for and its job has not
-- yet stored, the one asked for last at the end: the job reads that window next;
-- none for a job that reads no track by windows. Additive and forward-only:
-- earlier releases ignore the column and a job they queue leaves the default;
-- minimum_revision is not raised.
ALTER TABLE subtitle_jobs ADD COLUMN wanted integer[] NOT NULL DEFAULT '{}';
