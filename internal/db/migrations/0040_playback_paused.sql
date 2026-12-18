-- Whether a playback's most recent live report said it was paused, for the
-- operator's active-playback gauge. Additive and forward-only; older releases
-- ignore it and a report after an upgrade sets it.
ALTER TABLE playbacks ADD COLUMN paused boolean NOT NULL DEFAULT false;
