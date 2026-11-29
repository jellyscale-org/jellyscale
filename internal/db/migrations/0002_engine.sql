-- The tables the video engine reads and writes.

-- Where a collection's films are kept and where what is made from them goes.
-- A store is a URI, which never holds credentials. chapter_images turns on the
-- pictures of the films' chapters.
CREATE TABLE libraries (
    id uuid PRIMARY KEY,
    media_store_uri text NOT NULL,
    asset_store_uri text NOT NULL,
    chapter_images boolean NOT NULL DEFAULT false
);

-- A title, as far as the engine needs one. primary_image_key is the picture of
-- it in the asset store, which the asset sweep keeps.
CREATE TABLE items (
    id uuid PRIMARY KEY,
    library_id uuid NOT NULL REFERENCES libraries ON DELETE CASCADE,
    run_time_ticks bigint,
    primary_image_key text
);

-- A film file and what was read of it.
CREATE TABLE media_sources (
    id uuid PRIMARY KEY,
    item_id uuid NOT NULL REFERENCES items ON DELETE CASCADE,
    store_key text NOT NULL,
    size bigint NOT NULL,
    object_etag text NOT NULL,
    container text NOT NULL,
    -- The file's tracks and attachments, and the subtitle files beside it.
    streams jsonb NOT NULL,
    -- Where the video's keyframes are, in 100 ns ticks, read from the file's own
    -- index (Matroska Cues, MP4 stss). A copied stream is cut on them. NULL: not
    -- looked at, or the read failed. Empty: the file has no usable index, and is
    -- re-encoded. video_end is where the last video frame ends on the same clock,
    -- read with them.
    keyframes bigint[],
    video_end bigint NOT NULL DEFAULT 0,
    -- The keyframe index a job found wrong. The index itself is emptied, so that
    -- the film is no longer offered as a copy; the playlists already cut from it
    -- go on, as the re-encode of the copy (playback.Spec.Recode), and are still
    -- cut from this list.
    dropped_keyframes bigint[] NOT NULL DEFAULT '{}',
    -- The index the next subtitle file of a film will take: one past the highest
    -- ever listed, removed files included, so that an index is never given to a
    -- second file.
    next_index integer NOT NULL DEFAULT 0,
    -- The file's chapters (name and start position). An empty array is a film
    -- with none.
    chapters jsonb,
    -- Where the packets of a Matroska film's image subtitle tracks lie
    -- (library.ImageCues), by stream index, so that a transcode that begins
    -- mid-film can read the packet of the cue showing at its cut. NULL: not read,
    -- or the read failed. {} : read, and the file lists no points for an image
    -- track. A column of its own, because it grows with the film.
    image_cues jsonb
);
CREATE INDEX media_sources_item_idx ON media_sources (item_id);

-- One row per ffmpeg run. A spec can have several active jobs, one per viewer
-- who seeked somewhere the others' jobs don't reach.
CREATE TABLE transcode_jobs (
    id bigserial PRIMARY KEY,
    spec_hash text NOT NULL,
    spec jsonb NOT NULL,
    -- The play session that asked for it. A new job from the same owner
    -- replaces its previous one.
    owner text NOT NULL,
    start_segment integer NOT NULL,
    -- The first segment the job hasn't stored yet.
    next_segment integer NOT NULL,
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'running', 'done', 'failed', 'cancelled')),
    worker text,
    lease_expires_at timestamptz,
    error text,
    -- When it reached done, failed or cancelled; a failure is remembered from then.
    ended_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    -- Film seconds per second of the job's running time, as the worker measures
    -- it, written with its heartbeat. A job paused at its lead limit keeps the
    -- speed it had.
    encode_speed double precision,
    -- A helper encodes a later chunk of a spec that a slower-than-real-time job
    -- is still working towards. It belongs to the spec's viewers as a whole, so
    -- stopping one of several viewers leaves it, and it is bounded by the
    -- furthest segment any of them asked for.
    helper boolean NOT NULL DEFAULT false,
    -- The playback.OutputVersion the job's segments are made by. A worker claims
    -- only jobs of its own version, so an older worker leaves a newer spec queued
    -- for a newer one.
    output_version integer NOT NULL DEFAULT 4,
    -- What the job costs, in cores (playback.Spec.Cost), written when it is
    -- queued. A job with none is costed from its spec wherever it is read.
    cost numeric,
    -- A job that failed for a cause that is not the file's (a store refusing or
    -- cutting a read, ffmpeg killed by a signal) is made again for the request
    -- that waited on it, and does not refuse its spec for a while as a failure
    -- of the file does.
    again boolean NOT NULL DEFAULT false
);
CREATE INDEX transcode_jobs_active_idx ON transcode_jobs (spec_hash) WHERE state IN ('queued', 'running');
CREATE INDEX transcode_jobs_queue_idx ON transcode_jobs (id) WHERE state = 'queued';
-- A request waiting for a segment asks, on every poll, whether any job of its
-- spec recorded the segment, done jobs included.
CREATE INDEX transcode_jobs_spec_idx ON transcode_jobs (spec_hash, start_segment);

-- Who is watching a spec. A spec's jobs live while a viewer who hasn't been
-- stopped has asked for something recently. stopped marks a viewer that was
-- told to stop, so a request still in flight can't revive it.
CREATE TABLE transcode_viewers (
    play_session_id text NOT NULL,
    spec_hash text NOT NULL,
    user_id uuid NOT NULL,
    device_id text NOT NULL,
    -- The compact item ID, for a stop that names no session: the device and
    -- item stop it.
    item_id text NOT NULL DEFAULT '',
    -- The job this viewer last waited on, so a viewer who seeks replaces their
    -- own earlier job but not one that another viewer joined. 0 before any.
    job_id bigint NOT NULL DEFAULT 0,
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    stopped boolean NOT NULL DEFAULT false,
    -- The segment the viewer asked for last, or -1 if it has asked for none. A
    -- worker stops a job that is its lead ahead of the furthest of its viewers.
    segment integer NOT NULL DEFAULT -1,
    PRIMARY KEY (play_session_id, spec_hash)
);
CREATE INDEX transcode_viewers_spec_idx ON transcode_viewers (spec_hash, last_seen_at);

-- Every process that takes part in transcoding, with the roles it runs and its
-- transcode store, renewed every few seconds. A transcode is refused while the
-- stores of the live rows differ. A worker has slots and cores; other nodes
-- have none.
CREATE TABLE transcode_nodes (
    id text PRIMARY KEY,
    roles text NOT NULL DEFAULT '',
    store text NOT NULL DEFAULT '',
    slots integer NOT NULL DEFAULT 0,
    seen_at timestamptz NOT NULL DEFAULT now(),
    -- Whether the node holds a liveness lock (transcode.Liveness). Only a node
    -- that does can be told dead by its lock being gone.
    locked boolean NOT NULL DEFAULT false,
    output_version integer NOT NULL DEFAULT 4,
    cores numeric NOT NULL DEFAULT 0,
    -- One for every time the row is put back after another process forgot it, so
    -- that a claim sent in an earlier session cannot commit in a later one.
    session text NOT NULL DEFAULT '',
    -- Whether the worker's jobs ask for no helpers, which says whether a play
    -- can be shared between workers.
    no_helpers boolean NOT NULL DEFAULT false
);

-- One worker at a time looks for the dead: the reaper holds this one row until
-- its lease runs out, renewing it every look while it is fit to look, and
-- another worker takes the role when it has lapsed.
CREATE TABLE transcode_reaper (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    holder    text NOT NULL,
    until     timestamptz NOT NULL
);

-- One row per piece of work on a film that isn't a transcode and has been asked
-- for and isn't in the asset store yet, keyed by what it will make, so there is
-- one extraction however many requests and burn-in jobs ask. It has no spec,
-- viewer or owner and does not count against transcode slots.
CREATE TABLE subtitle_jobs (
    key text PRIMARY KEY,
    item_id text NOT NULL,
    source_id text NOT NULL,
    idx integer NOT NULL,
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'running', 'done', 'failed')),
    worker text,
    lease_expires_at timestamptz,
    -- Claims so far. A lease that expires after the third fails the job.
    attempts integer NOT NULL DEFAULT 0,
    error text,
    ended_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    -- What the job makes: one subtitle track, the fonts attached to one film, a
    -- PGS track copied out as it is (.sup), the pictures of one film's chapters,
    -- or every image track of one film.
    kind text NOT NULL DEFAULT 'track' CHECK (kind IN ('track', 'fonts', 'sup', 'chapters', 'images')),
    -- A failed job whose cause is the file's or that has been given up on; any
    -- other failure may pass at the next ask, and waiters are told so.
    permanent boolean NOT NULL DEFAULT false,
    -- The tracks an images job that ended done left out because the film cannot
    -- give them: they are not read for again until the file changes.
    skipped integer[] NOT NULL DEFAULT '{}'
);

-- What a chapter-images job has made for a film file. The pictures are under
-- chapters/{source_id}/ in the library's asset store and are found by that
-- prefix, never by this row; keys (the asset key of each chapter's picture, in
-- chapter order, '' for one that has none) are only for serving, and are
-- written as the job handles each chapter, so a later attempt resumes after
-- them. There is no foreign key to the item or the media source: the row must
-- outlive a removed source, so that the next job can still find the asset store
-- and delete the pictures, and only the job deletes it, after the objects.
-- etag says which file version the row is for. attempts counts the starts of a
-- job for that version.
CREATE TABLE chapter_images (
    source_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    etag text NOT NULL,
    state text NOT NULL CHECK (state IN ('making', 'done')),
    attempts integer NOT NULL DEFAULT 0,
    keys text[] NOT NULL DEFAULT '{}'
);

-- What the workers' sweeps share. One row per kind of sweep: at is when a
-- worker last took the turn, so that however many workers there are the stores
-- are listed once per sweep period; store_bytes is what the last good listing
-- of the transcode store found, which every worker reports as the size metric
-- and which a failed listing leaves as it was (NULL before the first).
CREATE TABLE sweeps (
    name text PRIMARY KEY,
    at timestamptz NOT NULL DEFAULT now(),
    store_bytes bigint
);

-- The specs whose removal from the transcode store has started. A sweep that
-- dies partway leaves a spec in part; the next sweep finishes every spec listed
-- here that nobody wants again.
CREATE TABLE sweep_evictions (
    spec_hash text PRIMARY KEY
);
