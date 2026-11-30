-- What one content and description of a file holds. A copy without a
-- fingerprint has one reading for its own version token.

CREATE TABLE readings (
    id uuid PRIMARY KEY,
    kind text NOT NULL CHECK (kind IN ('video', 'subtitle', 'audio')),
    content_identity text NOT NULL DEFAULT '',
    fingerprint text NOT NULL DEFAULT '',
    media_source_id uuid,
    token text NOT NULL DEFAULT '',
    track_list_id uuid,
    state text NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'read', 'failed', 'unsupported')),
    reason text,
    limits_hit text[] NOT NULL DEFAULT '{}',
    limits_revision bigint NOT NULL DEFAULT 0,
    keyframe_state text CHECK (keyframe_state IN ('read', 'none', 'over-limit')),
    cue_state text CHECK (cue_state IN ('read', 'none', 'over-limit')),
    reader bigint NOT NULL DEFAULT 1,
    attempts integer NOT NULL DEFAULT 0,
    retry_at timestamptz,
    worker text,
    lease_expires_at timestamptz,
    container text,
    length_ms bigint,
    start_ms bigint,
    tracks jsonb,
    chapters jsonb,
    keyframes bigint[],
    video_end bigint,
    dropped_keyframes bigint[] NOT NULL DEFAULT '{}',
    image_cues jsonb
);

CREATE UNIQUE INDEX readings_identity_idx
    ON readings (content_identity, fingerprint) WHERE content_identity <> '';
CREATE UNIQUE INDEX readings_copy_idx
    ON readings (kind, media_source_id, token) WHERE content_identity = '';
CREATE INDEX readings_waiting_idx ON readings (retry_at, id) WHERE state = 'waiting';

ALTER TABLE media_sources
    ADD COLUMN reading_id uuid REFERENCES readings,
    ADD COLUMN checked_token text,
    ADD COLUMN changes bigint NOT NULL DEFAULT 0,
    ADD COLUMN seen_token text,
    ADD COLUMN scan_token text,
    ADD COLUMN reason text,
    ADD COLUMN attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN retry_at timestamptz,
    ADD COLUMN worker text,
    ADD COLUMN lease_expires_at timestamptz,
    DROP COLUMN container,
    DROP COLUMN streams,
    DROP COLUMN keyframes,
    DROP COLUMN video_end,
    DROP COLUMN dropped_keyframes,
    DROP COLUMN chapters,
    DROP COLUMN image_cues;

ALTER TABLE readings
    ADD CONSTRAINT readings_media_source_fk FOREIGN KEY (media_source_id) REFERENCES media_sources (id);
CREATE INDEX media_sources_reading_idx ON media_sources (reading_id);

-- Side files have their own readings, so changing one never rereads the film.
CREATE TABLE side_files (
    media_source_id uuid NOT NULL REFERENCES media_sources (id) ON DELETE CASCADE,
    key text NOT NULL,
    partner_key text NOT NULL DEFAULT '',
    reading_id uuid REFERENCES readings,
    checked_token text,
    changes bigint NOT NULL DEFAULT 0,
    seen_token text,
    scan_token text,
    reason text,
    attempts integer NOT NULL DEFAULT 0,
    retry_at timestamptz,
    worker text,
    lease_expires_at timestamptz,
    numbers integer[] NOT NULL DEFAULT '{}',
    PRIMARY KEY (media_source_id, key)
);
CREATE INDEX side_files_reading_idx ON side_files (reading_id);

-- The one gate for facts: an unchecked copy contributes no reading.
CREATE VIEW checked_sources AS
SELECT m.*, r.kind AS reading_kind, r.state AS reading_state, r.reason AS reading_reason,
    r.track_list_id, r.container, r.length_ms, r.start_ms, r.tracks, r.tracks AS streams,
    r.chapters, r.keyframes, r.video_end, r.dropped_keyframes, r.image_cues
FROM media_sources m
JOIN readings r ON r.id = m.reading_id
WHERE m.checked_token = m.object_etag;

ALTER TABLE scans DROP CONSTRAINT scans_trigger_check;
ALTER TABLE scans ADD CONSTRAINT scans_trigger_check CHECK (trigger IN ('start', 'request', 'check'));

ALTER TABLE items DROP COLUMN run_time_ticks;
