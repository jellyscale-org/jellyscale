-- What the role jellyscale_scaler may read: the worker_scale_demand view, and
-- nothing else. Run it in the jellyscale database as its owner or the superuser
-- once the DatabaseRole has made the role. Every statement is idempotent.

BEGIN;

-- CloudNativePG 1.31 revokes CONNECT from PUBLIC on the databases it creates.
DO $$
BEGIN
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO jellyscale_scaler', current_database());
END
$$;
GRANT USAGE ON SCHEMA public TO jellyscale_scaler;

-- Revoke all existing table, view, and column SELECT grants in public (including
-- those from earlier releases, without naming tables future upgrades may rename
-- or drop), then grant SELECT on the view alone in the same transaction.
REVOKE SELECT ON ALL TABLES IN SCHEMA public FROM jellyscale_scaler;
GRANT SELECT ON worker_scale_demand TO jellyscale_scaler;

COMMIT;
