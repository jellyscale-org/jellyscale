-- Additive draining flag for graceful worker shutdown and handoff.
-- Earlier releases ignore this column, so minimum_revision is not raised.

ALTER TABLE transcode_nodes
    ADD COLUMN draining boolean NOT NULL DEFAULT false;

-- Exclude draining workers from available worker_cores so autoscaling stops
-- counting departing capacity immediately while their liveness heartbeat and
-- running live jobs remain active during drain.
CREATE OR REPLACE VIEW worker_scale_demand AS
WITH worker_cores AS (
  SELECT COALESCE(NULLIF(AVG((CASE WHEN cores > 0 THEN cores ELSE slots END)::float8), 0), 4) AS cores
  FROM transcode_nodes
  WHERE seen_at > now() - interval '10 seconds' AND (slots > 0 OR cores > 0) AND NOT draining
), demand AS (
  SELECT
    -- 4.8 is the highest measured 4K CPU price for legacy rows without stored cost.
    -- Prepared rendition jobs are excluded because they wait for spare room.
    (SELECT COALESCE(SUM(COALESCE(cost::float8, 4.8)), 0) FROM transcode_jobs
      WHERE NOT prepare AND ((state = 'queued' AND created_at > now() - interval '6 seconds')
        OR (state = 'running' AND lease_expires_at > now())))
    + ((SELECT count(*) FROM playbacks p
           WHERE p.ended_at IS NULL AND p.held_at > now() - interval '15 seconds'
             AND p.spent_at >= p.made_at AND p.store_failing_since IS NULL
             AND NOT EXISTS (SELECT 1 FROM transcode_viewers v
               JOIN transcode_jobs j ON j.spec_hash = v.spec_hash AND j.slow_cause = 'store'
                 AND ((j.state = 'running' AND j.lease_expires_at > now())
                   OR j.ended_at > now() - interval '20 seconds')
               WHERE v.play_session_id = p.id::text))
       + (SELECT count(*) FROM spec_generations
           WHERE slow_cause = 'machine' AND slow_at > now() - interval '60 seconds')
       + (SELECT count(*) FROM playback_failures
           WHERE kind = 'refused' AND reason IN ('machines-busy', 'machines-too-slow')
             AND at > now() - interval '60 seconds'))
      * (SELECT cores FROM worker_cores)
  AS cores
)
SELECT 2 + CEIL(demand.cores / (SELECT cores FROM worker_cores)) AS desired_workers
FROM demand;

DO $$ BEGIN
  IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'jellyscale_scaler') THEN
    GRANT SELECT ON worker_scale_demand TO jellyscale_scaler;
  END IF;
END $$;
