-- What the role jellyscale_scaler may read: the columns the query in
-- scaledobject.yaml reads, and nothing else. Run it in the jellyscale database as
-- its owner or the superuser, once the DatabaseRole has made the role, and again
-- after an upgrade that changes the query. Every statement is idempotent.

-- CloudNativePG 1.31 revokes CONNECT from PUBLIC on the databases it creates.
DO $$
BEGIN
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO jellyscale_scaler', current_database());
END
$$;
GRANT USAGE ON SCHEMA public TO jellyscale_scaler;

GRANT SELECT (cores, slots, seen_at) ON transcode_nodes TO jellyscale_scaler;
GRANT SELECT (cost, state, created_at, lease_expires_at, ended_at, prepare, spec_hash, slow_cause) ON transcode_jobs TO jellyscale_scaler;
GRANT SELECT (id, ended_at, made_at, held_at, spent_at, store_failing_since) ON playbacks TO jellyscale_scaler;
GRANT SELECT (spec_hash, play_session_id) ON transcode_viewers TO jellyscale_scaler;
GRANT SELECT (slow_cause, slow_at) ON spec_generations TO jellyscale_scaler;
-- A column earlier releases granted for a warned-playback term the query does
-- not read; revoke it so rerunning this file after an upgrade narrows the role
-- again. Revoking a grant the role does not hold changes nothing.
REVOKE SELECT (behind_warned_at) ON playbacks FROM jellyscale_scaler;
GRANT SELECT (kind, reason, at) ON playback_failures TO jellyscale_scaler;
