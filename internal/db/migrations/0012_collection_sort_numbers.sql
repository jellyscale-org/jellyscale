-- A run of digits in a name now sorts by its value, so the stored sort names are
-- emptied; the api role fills them again before it is ready. minimum_revision is
-- raised so that no older worker writes sort names by the old rule.

UPDATE items SET sort_name = NULL, sort_group = NULL WHERE sort_group IS NOT NULL;

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 12);
