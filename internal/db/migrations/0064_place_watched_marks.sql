-- Per-person watched and unwatched marks, plus Mark-decided Continue watching
-- overrides for shows. Place owns both tables, matching places and
-- continue_watching_hidden: title_id, show_id, and episode_id have no foreign
-- keys to items so rows outlive hidden, removed, or joined titles. profile_id
-- cascades on profile delete so a purge run by either this release or an
-- earlier release during rolling upgrade or rollback leaves no rows behind.
--
-- For a film or episode (regular or special), place_watched_marks.title_id is
-- its kept id. marked_at is read from clock_timestamp() on write; a report
-- whose playback last moved at or before marked_at neither restores position
-- nor changes watched state, while a still-open playback moving strictly after
-- marked_at counts as watching (a watched mark keeps watched=true until
-- explicitly marked unwatched).
--
-- place_continue_overrides records the Continue watching entry decided when a
-- mark runs on a show's regular episode(s). episode_id NULL means the show has
-- no Continue watching entry until a regular episode's place moves strictly
-- after marked_at. Reads apply the override while no regular episode place in
-- the show is newer than marked_at, preventing unmarking from adding caught-up
-- or empty shows, preventing undo from dropping entries, and preventing late
-- finishing reports from reviving unmarked shows.
--
-- Additive and forward-only: earlier releases neither read nor write these
-- tables, and places is unchanged, so minimum_revision is not raised.

CREATE TABLE place_watched_marks (
    profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    title_id uuid NOT NULL,
    watched boolean NOT NULL,
    marked_at timestamptz NOT NULL,
    PRIMARY KEY (profile_id, title_id)
);

CREATE TABLE place_continue_overrides (
    profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    show_id uuid NOT NULL,
    episode_id uuid,
    at timestamptz NOT NULL,
    marked_at timestamptz NOT NULL,
    PRIMARY KEY (profile_id, show_id)
);
