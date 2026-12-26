-- Record the active audio track and HLS rendition reported by clients using
-- separate video and audio delivery so getPlaybackDelivery and fall-behind
-- detection follow in-session switches without altering delivered_how's schema.
--
-- Additive and forward-only; minimum_revision is not raised. Older replicas
-- ignore these nullable columns.
ALTER TABLE playbacks
    ADD COLUMN IF NOT EXISTS delivered_audio_track_id text,
    ADD COLUMN IF NOT EXISTS delivered_hls_rendition_id text;
