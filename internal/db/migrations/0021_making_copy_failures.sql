-- A copy whose job failed for the film's own reason, at the version of the
-- file it failed on. Play converts no copy that has failed so often enough and
-- lately enough (attempts, added after); a new version of the file is a new
-- revision and is tried again. Making owns this table.
CREATE TABLE copy_failures (
    copy_id uuid NOT NULL REFERENCES media_sources ON DELETE CASCADE,
    token text NOT NULL,
    failure text NOT NULL,
    failed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (copy_id, token)
);
