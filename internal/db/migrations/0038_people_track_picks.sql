-- A profile's kept audio and subtitle track choices for a title, one row per
-- profile and title. They are profile facts only: stored as given, never
-- applied automatically to Play, and left intact when a chosen version does
-- not hold the named track. Additive and forward-only: an earlier release
-- reads none of this table, so minimum_revision is not raised.
CREATE TABLE profile_track_picks (
    profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    title_id uuid NOT NULL,
    audio_track_id text,
    subtitle_track_id text,
    PRIMARY KEY (profile_id, title_id)
);
