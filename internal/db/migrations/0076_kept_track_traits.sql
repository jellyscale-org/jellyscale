-- Additive: an earlier release ignores these columns, so minimum_revision is
-- not raised. Its writes leave them behind, so a description is believed only
-- while it names the row's own track id, and a subtitle id wins over Off.
--
-- A kept choice is Off, or the picked tracks with the language and purpose they
-- had, which find their like on another version or a show's next episode.
ALTER TABLE profile_track_picks ADD COLUMN subtitles_off boolean NOT NULL DEFAULT false,
    ADD COLUMN audio_track jsonb,
    ADD COLUMN subtitle_track jsonb;
