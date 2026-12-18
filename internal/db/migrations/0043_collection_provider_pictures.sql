-- The poster and wide picture the provider names for a film or show, kept in
-- the made location and never beside the media. A title shows them only where
-- it has no picture of its own. sha256 is the content digest, which is the
-- picture's version, and key names the object under metadata/posters or
-- metadata/backdrops. fetched_at is when the bytes were last downloaded: the
-- provider's terms bound how long they may be kept, so readers ignore a row
-- past that age and the made sweep removes its object, while a refresh renews
-- it well before.
--
-- New table only: older binaries neither read nor write it, and their made
-- sweep leaves the keys it does not know, so minimum_revision is not raised.
-- Titles enriched before this revision gain their pictures at their next refresh.
CREATE TABLE title_provider_pictures (
    item_id uuid NOT NULL REFERENCES items(id),
    kind text NOT NULL CHECK (kind IN ('poster', 'wide')),
    provider_path text NOT NULL CHECK (provider_path <> ''),
    location text NOT NULL CHECK (location <> ''),
    key text NOT NULL CHECK (key <> ''),
    sha256 text NOT NULL CHECK (sha256 <> ''),
    width integer NOT NULL CHECK (width > 0),
    height integer NOT NULL CHECK (height > 0),
    fetched_at timestamptz NOT NULL,
    PRIMARY KEY (item_id, kind)
);
