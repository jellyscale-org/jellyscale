-- A spec's pieces are kept under a generation, part of their keys. A removal
-- moves the spec on to the next generation under the spec's lock and deletes the
-- generation before with no lock held: nothing sent or made from then on is in
-- the generation it deletes. A spec with no row is at generation 0, whose keys
-- are those pieces had before generations.
--
-- An older stream replica would read generation 0 after a removal had moved the
-- spec on, and send a viewer a piece being deleted or none; an older worker would
-- write its pieces where the next removal deletes them. minimum_revision is raised
-- so no older binary starts against the database.
UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 26);

CREATE TABLE spec_generations (
    spec_hash text PRIMARY KEY,
    generation integer NOT NULL
);

-- The generation a job writes into, the spec's when the job was made.
ALTER TABLE transcode_jobs ADD COLUMN generation integer NOT NULL DEFAULT 0;

-- The generation whose removal began: the spec has moved past it.
ALTER TABLE sweep_evictions ADD COLUMN generation integer NOT NULL DEFAULT 0;
ALTER TABLE sweep_evictions DROP CONSTRAINT sweep_evictions_pkey;
ALTER TABLE sweep_evictions ADD PRIMARY KEY (spec_hash, generation);
