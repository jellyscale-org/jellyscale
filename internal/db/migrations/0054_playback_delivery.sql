-- What a playback is actually delivering once a mid-play change (such as a copy
-- fallback after a wrong keyframe index) departs from what Play planned.
--
-- delivery_revision is 0 while delivery matches Play's original plan and
-- increments monotonically (1, 2, ...) on each change.
--
-- delivered_how holds the full current How JSON in Play's schema once a change
-- has occurred; NULL while delivery still matches the original plan (or for
-- rows written by an older build).
--
-- fallback_reason is the fixed reason code for the latest change (for example
-- 'keyframe-index-wrong'), and fallback_lost holds the fixed property codes lost
-- relative to the film's source (for example '{hdr10-plus,resolution}'); NULL
-- when no fallback has occurred.
--
-- Additive and forward-only: older replicas neither read nor write these
-- columns, so minimum_revision is not raised. Until every replica is upgraded,
-- an earlier stream does not disclose a fallback and an earlier api omits the
-- header.
ALTER TABLE playbacks
    ADD COLUMN delivery_revision integer NOT NULL DEFAULT 0,
    ADD COLUMN delivered_how jsonb,
    ADD COLUMN fallback_reason text,
    ADD COLUMN fallback_lost text[];
