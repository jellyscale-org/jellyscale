-- Pictures are kept in the made location by jobs of their own kind. A picture
-- chosen in place of a kept one waits here until it has been read whole and
-- decoded, and the title has the kept one until then.
--
-- Additive and forward-only: earlier releases name none of this, so
-- minimum_revision is not raised. One of them that scans beside this release
-- gives a title the new picture at once. One that claims a pictures job does not
-- know it, and it is tried again.

-- {"poster": {location, key, version},
--  "wide": {location, key, version, width, height, lettering}}, either or both.
ALTER TABLE items ADD COLUMN next_pictures jsonb;

ALTER TABLE subtitle_jobs DROP CONSTRAINT subtitle_jobs_kind_check,
    ADD CONSTRAINT subtitle_jobs_kind_check CHECK (kind IN ('track', 'fonts', 'sup', 'chapters', 'images', 'pictures'));
