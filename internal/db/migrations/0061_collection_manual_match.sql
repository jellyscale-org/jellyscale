-- Manual match overrides chosen by an administrator. All columns are additive
-- with safe defaults so older binaries ignore them and rolling upgrades stay
-- compatible without raising minimum_revision.
--
-- chosen_by_hand locks the title to provider_id until returned to automatic.
-- match_revision increments on every manual apply or reset so stale concurrent
-- choices are refused even across ABA transitions.
-- local_name and local_year keep the file-derived name and year while items.name
-- and items.year show the chosen match's name and year.
-- search_name holds the folded chosen name while chosen_by_hand is true so
-- search finds the title immediately without touching items.name_key.
-- clash_info caches the file/folder ID clash details (including the title and
-- year the file/folder ID points to) so getTitleMatch never calls the provider.
ALTER TABLE title_enrichment
    ADD COLUMN chosen_by_hand boolean NOT NULL DEFAULT false,
    ADD COLUMN match_revision bigint NOT NULL DEFAULT 0 CHECK (match_revision >= 0),
    ADD COLUMN local_name text,
    ADD COLUMN local_year integer,
    ADD COLUMN search_name text,
    ADD COLUMN clash_info jsonb CHECK (clash_info IS NULL OR jsonb_typeof(clash_info) = 'object');
