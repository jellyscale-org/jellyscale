-- Where each person stopped in a title: one row, whichever device or version
-- was watched. Place owns this table. It outlives the playbacks that set it and
-- the title, so neither is referenced with a foreign key.
CREATE TABLE places (
    profile_id uuid NOT NULL,
    title_id uuid NOT NULL,
    -- Counted from the title's first moment, not on a file's own clock.
    position_ms bigint NOT NULL,
    PRIMARY KEY (profile_id, title_id)
);
