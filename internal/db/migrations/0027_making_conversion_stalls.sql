-- A re-encode made for a device is one worker's work until sharing lands, so
-- no helpers and no two-worker play: the worker that is to hold it must hold
-- it alone. And a stall is remembered against the film at the place it stalled:
-- three at one place, on evidence of the film, refuse it as its own failure.

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 27);

-- A worker's honest starting capacity, beside what it holds now: the log of a
-- refusal tells the operator whether the machines are small or have been
-- learned slow.
ALTER TABLE transcode_nodes ADD COLUMN start_cores numeric NOT NULL DEFAULT 0;

-- Stalls counted against a film: one row per place (the segment's start on the
-- version's clock), for one revision of the file (the copy's id and version
-- token). A stall the machine, the store or the worker's own liveness could
-- have caused is never one of these.
CREATE TABLE conversion_stalls (
    copy_id uuid NOT NULL REFERENCES media_sources (id) ON DELETE CASCADE,
    token text NOT NULL,
    start_ms bigint NOT NULL,
    attempts integer NOT NULL DEFAULT 1,
    stalled_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (copy_id, token, start_ms)
);

-- A playback's device, version and start, ended or not: the failed-re-encode
-- rule reads the device's most recent playback of one version.
CREATE INDEX playbacks_device_version_idx ON playbacks (device_id, version_id, started_at DESC);
