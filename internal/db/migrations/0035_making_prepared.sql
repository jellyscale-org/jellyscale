-- Prepared renditions: a 1080p SDR re-encode of a 4K or HDR version, made ahead
-- of any viewer for a films location the operator asked it of, and kept apart
-- from the 24 h retention of what viewers made.
--
-- A prepare job is a helper job (helper = true) that belongs to no viewer: it is
-- claimed after every viewer's job, gives way to a viewer's as a helper does,
-- and runs to the end of the film without a viewer to bound it.
ALTER TABLE transcode_jobs
    ADD COLUMN prepare boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT transcode_jobs_prepare_helper CHECK (NOT prepare OR helper);

-- One row per rendition, by the spec hash of its segments. made counts the
-- segments stored from the first without a gap, in generation; ready_at is
-- when the last was. kept_at starts the 30-day clock and moves when Play
-- selects it. When the sweep removes a rendition for 30-day expiry or budget
-- eviction, evicted_at records the tombstone so the preparer does not
-- immediately re-encode an unwatched film; genuine Play demand clears
-- evicted_at, and a changed file gets a new spec_hash while the old version's
-- row is deleted. attempts counts the prepare jobs of it that failed.
CREATE TABLE prepared_renditions (
    spec_hash text PRIMARY KEY,
    source_id text NOT NULL,
    generation integer NOT NULL CHECK (generation >= 0),
    segments integer NOT NULL CHECK (segments > 0),
    made integer NOT NULL DEFAULT 0 CHECK (made >= 0),
    ready_at timestamptz,
    kept_at timestamptz NOT NULL DEFAULT now(),
    evicted_at timestamptz,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    error text,
    CHECK (ready_at IS NULL OR made >= segments),
    CHECK (evicted_at IS NULL OR ready_at IS NULL)
);
CREATE INDEX prepared_renditions_source_idx ON prepared_renditions (source_id);

-- An older worker would claim a prepare job as a viewer's job, find no viewer and
-- end it, or store a live re-encode's picture under the prepared hash; an older
-- sweep would remove a kept rendition after a day. No older binary starts against
-- the database.
UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 35);
