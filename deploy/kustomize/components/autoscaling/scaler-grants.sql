-- What the role jellyscale_scaler may read: the worker_scale_demand view, and
-- nothing else. Run it in the jellyscale database as its owner or the superuser
-- once the DatabaseRole has made the role. Every statement is idempotent.

-- CloudNativePG 1.31 revokes CONNECT from PUBLIC on the databases it creates.
DO $$
BEGIN
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO jellyscale_scaler', current_database());
END
$$;
GRANT USAGE ON SCHEMA public TO jellyscale_scaler;

GRANT SELECT ON worker_scale_demand TO jellyscale_scaler;

-- Revoke direct table and column grants from earlier manifests so rerunning
-- this file after an upgrade narrows the role to the view alone. Revoking a
-- grant the role does not hold changes nothing.
REVOKE SELECT ON transcode_nodes, transcode_jobs, playbacks, transcode_viewers, spec_generations, playback_failures FROM jellyscale_scaler;
