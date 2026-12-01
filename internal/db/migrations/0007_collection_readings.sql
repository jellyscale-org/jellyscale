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
    failed_limit text, -- The limit that ended the last attempt.
    limits_hit text[] NOT NULL DEFAULT '{}',
    limits_revision bigint NOT NULL DEFAULT 0,
    -- The limit of ours that left a copy without a fingerprint, if one did.
    unfingerprinted_limit text,
    unfingerprinted_revision bigint NOT NULL DEFAULT 0,
    keyframe_state text CHECK (keyframe_state IN ('read', 'none', 'over-limit')),
    cue_state text CHECK (cue_state IN ('read', 'none', 'over-limit')),
    -- The limit an over-limit index passed: its entries, or what a reading takes.
    keyframe_limit text,
    cue_limit text,
    reader bigint NOT NULL DEFAULT 0, -- The reader that last concluded it.
    claimed_reader bigint NOT NULL DEFAULT 0, -- The newest that has tried it.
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
    image_cues jsonb,
    -- Where the reading sorts among those that wait, copied from the film's
    -- added_at when the reading is made.
    queued_at timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX readings_identity_idx
    ON readings (content_identity, fingerprint) WHERE content_identity <> '';
CREATE UNIQUE INDEX readings_copy_idx
    ON readings (kind, media_source_id, token) WHERE content_identity = '';
-- Workers ask for work all the time. Each index below holds only what one way
-- of being due can pick, so that asking a library with nothing to do costs the
-- same however large it is. A reading with a content identity and no
-- fingerprint is only a first read's lease: no copy ever has it, and one that a
-- store ended would otherwise be looked at for ever.
CREATE INDEX readings_waiting_idx ON readings (retry_at, id)
    WHERE state = 'waiting' AND (content_identity = '' OR fingerprint <> '');
CREATE INDEX readings_retry_idx ON readings (retry_at)
    WHERE retry_at IS NOT NULL AND (content_identity = '' OR fingerprint <> '');
-- It holds the ID too, to be read alone: otherwise the planner walks every
-- reading that waits by readings_retry_idx instead.
CREATE INDEX readings_retry_reader_idx ON readings (claimed_reader, id)
    WHERE retry_at IS NOT NULL AND (content_identity = '' OR fingerprint <> '');
-- What was read and waits to be read again, which a store's fault leaves with a retry time.
CREATE INDEX readings_reread_idx ON readings (retry_at) WHERE state = 'read' AND retry_at IS NOT NULL;
CREATE INDEX readings_concluded_idx ON readings (reader) WHERE state IN ('read', 'failed') AND retry_at IS NULL;
CREATE INDEX readings_limited_idx ON readings (limits_revision)
    WHERE limits_hit <> '{}' OR failed_limit IS NOT NULL;
CREATE INDEX readings_unfingerprinted_idx ON readings (unfingerprinted_revision)
    WHERE unfingerprinted_limit IS NOT NULL AND content_identity = '';
CREATE INDEX readings_leased_idx ON readings (lease_expires_at) WHERE worker IS NOT NULL;
-- The order readers claim a reading in, one index for films and one for what
-- is beside them: a claim walks one and stops at the first it can take.
CREATE INDEX readings_queue_idx ON readings (attempts, queued_at DESC, id)
    WHERE kind = 'video' AND (state = 'waiting' OR state = 'failed' AND retry_at IS NOT NULL)
        AND (content_identity = '' OR fingerprint <> '');
CREATE INDEX readings_beside_queue_idx ON readings (attempts, queued_at DESC, id)
    WHERE kind <> 'video' AND (state = 'waiting' OR state = 'failed' AND retry_at IS NOT NULL)
        AND (content_identity = '' OR fingerprint <> '');

ALTER TABLE media_sources
    ADD COLUMN reading_id uuid REFERENCES readings,
    ADD COLUMN checked_token text,
    ADD COLUMN changes bigint NOT NULL DEFAULT 0,
    ADD COLUMN seen_token text,
    ADD COLUMN scan_token text,
    -- A check found no file here and queued a scan; cleared when a check finds it.
    ADD COLUMN missing boolean NOT NULL DEFAULT false,
    ADD COLUMN reason text,
    ADD COLUMN attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN retry_at timestamptz,
    ADD COLUMN worker text,
    ADD COLUMN lease_expires_at timestamptz,
    ADD COLUMN claimed_reader bigint NOT NULL DEFAULT 0, -- The newest that has tried to check it.
    -- The copy's content has a reading with a fingerprint, so its check is of
    -- the first class. It only orders: a check decides from the readings there are.
    ADD COLUMN seen boolean NOT NULL DEFAULT false,
    DROP COLUMN container,
    DROP COLUMN streams,
    DROP COLUMN keyframes,
    DROP COLUMN video_end,
    DROP COLUMN dropped_keyframes,
    DROP COLUMN chapters,
    DROP COLUMN image_cues;

-- Stored, so that the planner knows how few copies are unchecked. From the two
-- columns it would take nearly every copy for one, and read them all.
ALTER TABLE media_sources
    ADD COLUMN unchecked boolean NOT NULL GENERATED ALWAYS AS (checked_token IS DISTINCT FROM object_etag) STORED;

CREATE INDEX media_sources_reading_idx ON media_sources (reading_id);
CREATE INDEX media_sources_unchecked_idx ON media_sources (retry_at) WHERE unchecked AND state = 'present';
CREATE INDEX media_sources_unchecked_reader_idx ON media_sources (claimed_reader, id) WHERE unchecked AND state = 'present';
CREATE INDEX media_sources_leased_idx ON media_sources (lease_expires_at) WHERE worker IS NOT NULL;
-- The order readers claim a check in: seen content first, then the fewest
-- attempts, then the newest.
CREATE INDEX media_sources_claim_idx ON media_sources (seen, attempts, added_at DESC, id) WHERE unchecked AND state = 'present';
-- The copies of content that a first fingerprinted reading makes seen.
CREATE INDEX media_sources_unseen_idx ON media_sources (content_identity) WHERE NOT seen AND content_identity <> '';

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
    -- Where the file sorts among those to check: its film's added_at, copied
    -- when the row is made.
    queued_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (media_source_id, key)
);
CREATE INDEX side_files_reading_idx ON side_files (reading_id);
-- One range holds what is due, a file never tried included.
CREATE INDEX side_files_unchecked_idx ON side_files ((COALESCE(retry_at, '-infinity'))) WHERE checked_token IS NULL;
-- The order readers claim a check in: the fewest attempts, then the newest.
CREATE INDEX side_files_claim_idx ON side_files (attempts, queued_at DESC, media_source_id, key) WHERE checked_token IS NULL;
CREATE INDEX side_files_leased_idx ON side_files (lease_expires_at) WHERE worker IS NOT NULL;

-- Every file already held is unchecked, so a worker checks and reads each after
-- an upgrade whether or not the next scan lists it. A disc image or folder is of
-- a kind that can't be read yet, and gets its reading here.
UPDATE media_sources SET seen_token = object_etag;

INSERT INTO readings (id, kind, media_source_id, token, state)
SELECT gen_random_uuid(), 'video', id, object_etag, 'unsupported'
FROM media_sources
WHERE lower(store_key) !~ '\.(mkv|mp4|m4v|mov|avi|wmv|webm|mpg|mpeg|ts|m2ts|vob)$';

UPDATE media_sources m SET reading_id = r.id, checked_token = m.object_etag
FROM readings r
WHERE r.media_source_id = m.id;

-- The one gate for facts: a copy contributes a reading only while it is checked
-- and holds the content that was read.
CREATE VIEW checked_sources AS
SELECT m.*, r.kind AS reading_kind, r.state AS reading_state, r.reason AS reading_reason,
    r.track_list_id, r.container, r.length_ms, r.start_ms, r.tracks, r.tracks AS streams,
    r.chapters, r.keyframes, r.video_end, r.dropped_keyframes, r.image_cues
FROM media_sources m
JOIN readings r ON r.id = m.reading_id
WHERE m.checked_token = m.object_etag
    AND CASE WHEN r.content_identity <> '' THEN m.content_identity = r.content_identity
        ELSE r.media_source_id = m.id AND r.token = m.object_etag END;

ALTER TABLE scans DROP CONSTRAINT scans_trigger_check;
ALTER TABLE scans ADD CONSTRAINT scans_trigger_check CHECK (trigger IN ('start', 'request', 'check', 'missing'));

ALTER TABLE items DROP COLUMN run_time_ticks;
