-- A profile keeps at most a fixed number of kept track choices, evicting the
-- oldest; kept_seq orders writes so concurrent writes cannot exceed the bound.
-- Additive and forward-only: earlier releases ignore the column, its inserts
-- use the sequence default, and minimum_revision is not raised.
ALTER TABLE profile_track_picks
    ADD COLUMN kept_seq bigserial NOT NULL;
CREATE INDEX profile_track_picks_profile_kept_seq_idx
    ON profile_track_picks (profile_id, kept_seq DESC);
