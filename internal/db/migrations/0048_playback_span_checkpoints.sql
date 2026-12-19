-- Two more checkpoints on a playback, beside the span anchor (made_ms, made_at)
-- that each report of a re-encode is judged against. Each is a made frontier and
-- the clock of the report that read it.
--
-- recovery_ms and recovery_at are where the current recovery window began. A
-- window of 40 s or more over which the conversion lost under one piece against
-- real time starts the span afresh at the window's beginning, so a dip it has
-- recovered from stops counting against the viewer; one that lost more is not
-- forgiven, and the next window begins where it ended. NULL means the window
-- began with the span.
--
-- spent_ms and spent_at are where a report first found the film made ahead of
-- the viewer spent. A viewer is ended only once a whole piece has been lost
-- since, so a dip the film ahead covered, which recovered, ends nobody. NULL
-- means no report found the film spent.
--
-- Only the report that judges a playback reads or writes them.
--
-- Additive and forward-only: an earlier release neither reads nor writes the
-- columns, so minimum_revision is not raised. Until every api replica is
-- upgraded, an earlier one judges a playback by the span anchor alone, as it
-- always has. A checkpoint older than the span anchor, left before an earlier
-- replica moved the anchor, is ignored.
ALTER TABLE playbacks
    ADD COLUMN recovery_ms bigint,
    ADD COLUMN recovery_at timestamptz,
    ADD COLUMN spent_ms bigint,
    ADD COLUMN spent_at timestamptz;
