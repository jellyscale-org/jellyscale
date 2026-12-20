-- What a playback's refused asks have spent of its recovery budget, kept on the
-- row because the replica that refuses an ask (stream) is not the one that takes
-- the report (api).
--
-- incident_used_ms is the time the viewer has waited on refusals since the
-- playback last played on healthily; NULL for none.
--
-- incident_at is the clock of the latest refusal charged. A report finds the
-- incident open while it is recent, and spares the playback the end a fall behind
-- would give it meanwhile. NULL for a playback no refusal charged, and once the
-- playback has played on healthily for a recovery window.
--
-- healthy_since is the clock of the first healthy report after the latest
-- refusal: the viewer played on at real time, with no pause, seek or rebuffer in
-- the interval. A refusal or a report that is not healthy clears it, and a
-- healthy report a recovery window after it forgives the incident, clearing all
-- three columns.
--
-- Additive and forward-only: an earlier release neither reads nor writes the
-- columns, so minimum_revision is not raised. Until every replica is upgraded, an
-- earlier stream ends a playback at a refused ask as it always has, and an
-- earlier api keeps no incident open.
ALTER TABLE playbacks
    ADD COLUMN incident_used_ms bigint,
    ADD COLUMN incident_at timestamptz,
    ADD COLUMN healthy_since timestamptz;
