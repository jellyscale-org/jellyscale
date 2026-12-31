-- The TMDB and IMDb identifiers in the NFO files beside films and shows. They
-- choose a title's details and, unlike the identifiers in names, never join or
-- split titles, so they are kept apart from items.
--
-- Additive and forward-only: earlier releases name none of this, so
-- minimum_revision is not raised. While one of them still runs beside this one,
-- a refresh it makes of a title that has an NFO identifier may match it by name
-- again; the title then keeps that match until its next refresh here.

-- One NFO that applies to a title, as a scan last read it. An NFO whose version
-- is unchanged is not read again.
CREATE TABLE title_nfos (
    item_id uuid NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    location text NOT NULL,
    key text NOT NULL,
    token text NOT NULL,
    tmdb_id text NOT NULL DEFAULT '',
    imdb_id text NOT NULL DEFAULT '',
    conflicting boolean NOT NULL DEFAULT false, -- it gives two of one kind
    problem text NOT NULL DEFAULT '',           -- why it could not be used
    PRIMARY KEY (item_id, location, key)
);

-- What a title's NFOs say together. state is what enrichment compares with what
-- it last looked a title up with.
CREATE VIEW title_nfo_ids AS
SELECT item_id,
    CASE WHEN conflict THEN '' ELSE coalesce(tmdb, '') END AS tmdb_id,
    CASE WHEN conflict THEN '' ELSE coalesce(imdb, '') END AS imdb_id,
    conflict,
    CASE WHEN conflict THEN 'conflict' ELSE concat_ws(' ', 'tmdb-' || tmdb, 'imdb-' || imdb) END AS state
FROM (
    SELECT item_id,
        max(nullif(tmdb_id, '')) AS tmdb,
        max(nullif(imdb_id, '')) AS imdb,
        bool_or(conflicting)
            OR count(DISTINCT nullif(tmdb_id, '')) > 1
            OR count(DISTINCT nullif(imdb_id, '')) > 1 AS conflict
    FROM title_nfos
    GROUP BY item_id
) AS combined;

ALTER TABLE title_enrichment
    ADD COLUMN nfo_state text NOT NULL DEFAULT '',   -- title_nfo_ids.state at the last lookup
    ADD COLUMN nfo_reason text NOT NULL DEFAULT '';  -- why its identifiers were not used
