-- Per-person watched and unwatched marks. Place owns this table, matching
-- places and continue_watching_hidden: title_id has no foreign key to items so
-- marks outlive hidden, removed, or joined titles. profile_id cascades on
-- profile delete so a purge run by either this release or an earlier release
-- during rolling upgrade or rollback leaves no mark rows behind.
--
-- For a film or episode (regular or special), title_id is its kept id. When a
-- whole show is marked unwatched, the kept show id is also recorded with
-- watched = false so the show leaves Continue watching instead of moving back
-- to its last finished episode. marked_at is read from clock_timestamp() on
-- write; a report whose playback last moved at or before marked_at neither
-- restores position nor changes watched state, while a still-open playback
-- moving strictly after marked_at counts as watching and may overwrite the mark.
--
-- Additive and forward-only: earlier releases neither read nor write this
-- table, and places is unchanged, so minimum_revision is not raised.

CREATE TABLE place_watched_marks (
    profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    title_id uuid NOT NULL,
    watched boolean NOT NULL,
    marked_at timestamptz NOT NULL,
    -- When the title was last marked unwatched; lets a subsequent watched mark
    -- know it covered a finish that had been moved back into Continue watching.
    unmarked_at timestamptz,
    PRIMARY KEY (profile_id, title_id)
);
