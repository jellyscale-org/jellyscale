-- What kind of rendition the job produces. Existing and unmarked rows default
-- to muxed. Additive and forward-only, with no CHECK constraint so a newer
-- release can insert new job kinds while older replicas and workers continue
-- reading and writing the table.

ALTER TABLE transcode_jobs ADD COLUMN kind text NOT NULL DEFAULT 'muxed';
