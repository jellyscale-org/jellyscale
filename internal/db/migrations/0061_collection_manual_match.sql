-- Manual match overrides chosen by an administrator.
--
-- All columns are additive with safe defaults so rolling upgrades do not crash
-- older binaries at query time. During a rolling upgrade or rollback, however,
-- an already-running old worker or scanner does not know chosen_by_hand and can
-- overwrite the items name, year, and sort facts or title_enrichment provider_id and facts;
-- the new worker and scanner detect and self-heal those rows using
-- chosen_provider_id, manual_name, and manual_year. (Raising minimum_revision
-- would stop old binaries from starting, not ones already running.)
--
-- chosen_by_hand locks the title to chosen_provider_id until returned to automatic.
-- match_revision increments on every manual apply or reset so stale concurrent
-- choices and in-flight worker writes are refused even across ABA transitions.
-- chosen_provider_id remembers the locked provider id even if an old worker
-- clears provider_id.
-- manual_name and manual_year remember the chosen displayed name and year so
-- the new scanner repairs the items name, year, sort_name, and sort_group if an old
-- scanner overwrote them.
-- local_name and local_year keep the file-derived name and year while items.name
-- and items.year show the chosen match's name and year.
-- search_name holds the folded chosen name while chosen_by_hand is true so
-- search finds the title immediately without touching items.name_key.
-- clash_info caches what the file/folder-name TMDB/IMDb IDs resolve to
-- (providerId, title, year, resolved) so getTitleMatch never calls the provider
-- and both pre-pick and post-pick fileId answers stay accurate.
ALTER TABLE title_enrichment
    ADD COLUMN chosen_by_hand boolean NOT NULL DEFAULT false,
    ADD COLUMN match_revision bigint NOT NULL DEFAULT 0 CHECK (match_revision >= 0),
    ADD COLUMN chosen_provider_id bigint,
    ADD COLUMN manual_name text,
    ADD COLUMN manual_year integer,
    ADD COLUMN local_name text,
    ADD COLUMN local_year integer,
    ADD COLUMN search_name text,
    ADD COLUMN clash_info jsonb CHECK (clash_info IS NULL OR jsonb_typeof(clash_info) = 'object');
