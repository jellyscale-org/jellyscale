-- Cached TMDB enrichment for films, shows and episodes: the facts a getTitle
-- answer publishes, and an episode's still kept in the made location. A row is
-- absent until the enricher has tried the title; fetched_at is when a provider
-- answer was last stored (null for a title only tried), and next_refresh_at,
-- retry_at and last_failure bound refresh and backoff. Still columns are set
-- together or not at all.
--
-- New table only: older binaries neither read nor write it, and the made sweep
-- ignores a key shape it does not know, so minimum_revision is not raised.
CREATE TABLE title_enrichment (
    item_id uuid PRIMARY KEY REFERENCES items(id),
    provider text NOT NULL CHECK (provider <> ''),
    provider_id bigint,
    facts jsonb CHECK (facts IS NULL OR jsonb_typeof(facts) = 'object'),
    fetched_at timestamptz,
    next_refresh_at timestamptz,
    failure_count integer NOT NULL DEFAULT 0 CHECK (failure_count >= 0),
    retry_at timestamptz,
    last_failure text,
    still_location text,
    still_key text,
    still_version text,
    still_sha256 text,
    still_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((still_location IS NULL) = (still_key IS NULL)),
    CHECK ((still_key IS NULL) = (still_version IS NULL)),
    CHECK ((still_version IS NULL) = (still_sha256 IS NULL)),
    CHECK ((still_key IS NULL) = (still_at IS NULL))
);
CREATE INDEX title_enrichment_due_idx ON title_enrichment (next_refresh_at) WHERE retry_at IS NULL;
CREATE INDEX title_enrichment_retry_idx ON title_enrichment (retry_at) WHERE retry_at IS NOT NULL;
