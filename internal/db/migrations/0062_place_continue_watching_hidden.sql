-- Per-person removals from Continue watching. Place owns this table, matching
-- places: title_id has no foreign key to items so removals outlive hidden,
-- removed, or joined titles, and profile rows are deleted only with their
-- person inside the operator's purge transaction.
--
-- For a film or a special episode, title_id is its kept id. For a show,
-- title_id is the kept show id so removing either a part-way regular episode
-- or a next-episode entry hides the whole show without hiding part-way
-- specials. hidden_at is read from clock_timestamp() on write; only a move
-- strictly after hidden_at brings the entry back.
--
-- Additive and forward-only: earlier releases neither read nor write this
-- table, and places is unchanged, so minimum_revision is not raised.

CREATE TABLE continue_watching_hidden (
    profile_id uuid NOT NULL,
    title_id uuid NOT NULL,
    hidden_at timestamptz NOT NULL,
    PRIMARY KEY (profile_id, title_id)
);
