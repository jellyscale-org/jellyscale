-- The collection: titles, the files they are made of, and the scans that find
-- them. The libraries table goes: where films are kept is configuration.

ALTER TABLE chapter_images DROP COLUMN library_id;

-- A film, show, season or episode. A show holds its seasons, a season its
-- episodes, and a film or an episode holds the files in media_sources. A title
-- is never deleted by a scan.
ALTER TABLE items
    DROP COLUMN library_id,
    ADD COLUMN kind text NOT NULL DEFAULT 'film' CHECK (kind IN ('film', 'show', 'season', 'episode')),
    ADD COLUMN parent_id uuid REFERENCES items DEFERRABLE INITIALLY DEFERRED,
    ADD COLUMN name text NOT NULL DEFAULT '',
    ADD COLUMN year integer,
    -- What a film's or a show's name is matched by.
    ADD COLUMN name_key text NOT NULL DEFAULT '',
    -- The cut or part of a film, or the numbers of a file of several episodes.
    ADD COLUMN label text NOT NULL DEFAULT '',
    ADD COLUMN tmdb_id text,
    ADD COLUMN imdb_id text,
    ADD COLUMN season integer,
    ADD COLUMN episode integer,
    ADD COLUMN episode_last integer,
    -- The film a cut or part is of.
    ADD COLUMN linked_to uuid REFERENCES items DEFERRABLE INITIALLY DEFERRED,
    -- The title this one was joined into. Its ID resolves there; it is not listed.
    ADD COLUMN merged_into uuid REFERENCES items DEFERRABLE INITIALLY DEFERRED,
    -- Set while the title is in no list: none of its files is there.
    ADD COLUMN hidden_since timestamptz,
    -- The picture kept beside the film or in the show's folder.
    ADD COLUMN picture_location text,
    ADD COLUMN picture_key text,
    ADD COLUMN picture_version text,
    -- The order titles were made in: the older of two keeps a join.
    ADD COLUMN created bigint NOT NULL DEFAULT 0;
DROP TABLE libraries;

-- A stored file of a title: a version, or a copy of one. A disc folder is one
-- file, whose key is the folder. Several rows may share a location and a key:
-- hidden ones and a present one.
ALTER TABLE media_sources
    ADD COLUMN location text NOT NULL DEFAULT '',
    -- The size and samples of the content; empty for a mostly blank file.
    ADD COLUMN content_identity text NOT NULL DEFAULT '',
    -- What the file's name read when it was last listed.
    ADD COLUMN read_key text NOT NULL DEFAULT '',
    ADD COLUMN added_at timestamptz NOT NULL DEFAULT now(),
    -- held: missing, but still listed until it is found or confirmed gone.
    ADD COLUMN state text NOT NULL DEFAULT 'present' CHECK (state IN ('present', 'held', 'hidden')),
    ADD COLUMN hidden_since timestamptz,
    -- Hidden, but its location may only be away: until the file is there again
    -- or believed gone, its title is not renamed or joined.
    ADD COLUMN awaited boolean NOT NULL DEFAULT false,
    -- What the last finished scan left: a scan decides what is lost from this.
    ADD COLUMN finished_state text,
    ADD COLUMN finished_location text,
    -- The scan that last changed the row.
    ADD COLUMN changed_scan bigint NOT NULL DEFAULT 0,
    -- Nothing reads a file's tracks when it is first found.
    ALTER COLUMN container SET DEFAULT '',
    ALTER COLUMN streams SET DEFAULT '[]';

-- A scan: at most one waits and one runs, however many workers there are.
CREATE TABLE scans (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    trigger text NOT NULL CHECK (trigger IN ('start', 'request')),
    state text NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'running', 'finished', 'stopped')),
    requested_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    ended_at timestamptz,
    worker text,
    lease_expires_at timestamptz,
    -- The locations the operator said have really lost their missing files.
    gone text[] NOT NULL DEFAULT '{}',
    cause text,
    counts jsonb
);
CREATE UNIQUE INDEX scans_one_waiting ON scans (state) WHERE state = 'waiting';
CREATE UNIQUE INDEX scans_one_running ON scans (state) WHERE state = 'running';

-- One line of a scan's report.
CREATE TABLE scan_notes (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    scan_id bigint NOT NULL REFERENCES scans ON DELETE CASCADE,
    line text NOT NULL
);
CREATE INDEX scan_notes_scan_idx ON scan_notes (scan_id, id);

-- The fingerprint of the films locations a worker declares: scans wait while
-- running workers differ. store is the fingerprint of the made location.
ALTER TABLE transcode_nodes ADD COLUMN locations text NOT NULL DEFAULT '';
