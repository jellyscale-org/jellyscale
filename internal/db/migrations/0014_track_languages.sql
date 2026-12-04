-- Track languages are stored in one form: ISO 639-3, with any script and region.
-- The server converts what is already stored, with the code that reads files, in
-- place so every track keeps its identity: each api and worker does it before it
-- is ready (collection.FillTrackLanguages). languages_due marks what is left.
--
-- Upgrade stops every replica before starting the new version, and
-- minimum_revision is raised so no older binary writes the old form again.
ALTER TABLE readings ADD COLUMN languages_due boolean NOT NULL DEFAULT false;
UPDATE readings SET languages_due = true WHERE tracks IS NOT NULL;
CREATE INDEX readings_languages_due_idx ON readings (id) WHERE languages_due;

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 14);
