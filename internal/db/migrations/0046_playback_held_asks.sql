-- Two moments on a playback that tell the operator whether a segment ask was held
-- while a conversion was falling behind, kept on the row because the replica that
-- holds the ask (stream) is not the one that takes the report (api).
--
-- held_at is when an ask of the playback was last seen waiting for its segment,
-- NULL for a playback none waited on. behind_flagged_at is the clock of the report
-- that warned of a fall behind; it is NULL for a playback no warning flagged, once
-- the viewer recovers (the warning's mark goes with it), or once an ask held past
-- it has been counted. Only the operator's figures read either: no playback
-- decision does.
--
-- Additive and forward-only: an earlier release neither reads nor writes the
-- columns, so minimum_revision is not raised. Until every replica is upgraded, an
-- earlier api flags no warning and an earlier stream stamps no ask, so the figures
-- count fewer playbacks and nothing else changes.
ALTER TABLE playbacks
    ADD COLUMN held_at timestamptz,
    ADD COLUMN behind_flagged_at timestamptz;
