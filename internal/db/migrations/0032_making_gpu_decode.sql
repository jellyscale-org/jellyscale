-- A worker publishes the VAAPI decode profiles it found at start, so the api
-- can price a job on the worker that will actually decode it. Additive and
-- forward-only: a worker of an earlier release writes no profiles, which reads
-- as the empty set and keeps the CPU price. minimum_revision is not raised.

ALTER TABLE transcode_nodes ADD COLUMN gpu_decode_profiles text[] NOT NULL DEFAULT '{}';
