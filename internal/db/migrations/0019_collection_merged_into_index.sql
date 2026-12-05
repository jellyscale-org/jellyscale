-- Every id that resolves to a title after joins is found from the title it was
-- joined into.
CREATE INDEX items_merged_into_idx ON items (merged_into) WHERE merged_into IS NOT NULL;
