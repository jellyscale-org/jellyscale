-- Language preferences belong to a profile, so every device signed in as that
-- person reads the same facts. A null language names no preferred language.
-- Additive and forward-only: a server of an earlier release reads none of
-- these columns, so minimum_revision is not raised.

ALTER TABLE profiles
    ADD COLUMN audio_mode text NOT NULL DEFAULT 'original' CHECK (audio_mode IN ('original', 'preferred')),
    ADD COLUMN preferred_audio_language text,
    ADD COLUMN subtitle_mode text NOT NULL DEFAULT 'off' CHECK (subtitle_mode IN ('off', 'when-needed', 'always')),
    ADD COLUMN preferred_subtitle_language text;
