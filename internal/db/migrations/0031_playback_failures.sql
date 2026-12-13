-- One traceable record of a refused Play and of a playback that ended
-- mid-film: what the operator's log line for the event says, kept so the
-- operator can find it by film and moment (the jellyscale playback trace
-- command) instead of by hand. Playback owns this table. It names no
-- viewer, device or link, and the same hourly deletion that removes
-- playback records removes these after the same seven days. Older releases
-- neither write nor delete these rows, so in a rollback they wait until a
-- new pod runs again. Additive and forward-only; minimum_revision is not
-- raised, so older releases keep working against this schema.
CREATE TABLE playback_failures (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind text NOT NULL CHECK (kind IN ('refused', 'ended')),
    title_id uuid NOT NULL,
    version_id uuid,
    reason text NOT NULL,
    cause text NOT NULL,
    fix text NOT NULL DEFAULT '',
    at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX playback_failures_title_at_idx ON playback_failures (title_id, at DESC);
