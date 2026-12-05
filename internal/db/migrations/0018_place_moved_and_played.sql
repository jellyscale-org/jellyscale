-- One place and one played mark per person and title. A place keeps when it
-- last moved, on the database's clock, so the newest move wins whichever device
-- made it, and when the title was marked played. A playback keeps the length of
-- its version, by which Place tells a film watched to its end, and when it last
-- moved the place, which a report sent after it ended carries. A playback's
-- position_ms is from now on where it last moved the place.
--
-- Defaults of now() keep a replica still on the older code writing rows; the
-- existing rows count as moved now, and none is marked played. minimum_revision
-- is raised so that no older binary starts against the database.

ALTER TABLE places
    ADD COLUMN moved_at timestamptz NOT NULL DEFAULT now(),
    -- Set by a finish; a place whose played_at equals its moved_at is a finish.
    ADD COLUMN played_at timestamptz;

ALTER TABLE playbacks
    -- NULL when the version's length isn't known.
    ADD COLUMN length_ms bigint,
    ADD COLUMN moved_at timestamptz NOT NULL DEFAULT now();

UPDATE playbacks SET moved_at = reported_at;
UPDATE playbacks p SET length_ms = r.length_ms FROM readings r WHERE r.id = p.version_id;

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 18);
