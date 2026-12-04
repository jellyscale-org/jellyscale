-- The sort facts the Films and Shows lists read: the name as people read it, its
-- first-letter group, and the order titles were added in. Collection writes them;
-- the api role fills the names and groups of older rows before it is ready.
-- minimum_revision is raised so that no older worker writes titles without them.

ALTER TABLE items
    ADD COLUMN sort_name text COLLATE "C",
    ADD COLUMN sort_group text,
    ADD COLUMN added_order bigint NOT NULL DEFAULT 0;

-- Before the shows' order is worked out, which looks titles up by their parent.
CREATE INDEX items_parent_idx ON items (parent_id);
-- So the updates below are planned from the data, also where nothing has been analysed.
ANALYZE items;

-- A film is added when first listed; a show with its newest listed episode.
UPDATE items SET added_order = created WHERE kind = 'film';
UPDATE items s SET added_order = COALESCE((SELECT max(e.created) FROM items e
    JOIN items r ON r.id = e.parent_id
    WHERE r.parent_id = s.id AND e.kind = 'episode' AND e.hidden_since IS NULL), 0)
    WHERE s.kind = 'show';

-- One index for each order a list reads, so a page is one range of it. Undated
-- titles come last in both directions: their year reads above every year
-- ascending and below every year descending. A descending list reads its index
-- backward. Only the start of a label orders, which bounds an index entry and a
-- page's cursor.
CREATE INDEX items_name_asc_idx ON items (kind, sort_name, (COALESCE(year, 10000)), (left(label, 40)) COLLATE "C", id)
    WHERE kind IN ('film', 'show') AND hidden_since IS NULL AND merged_into IS NULL;
CREATE INDEX items_name_desc_idx ON items (kind, sort_name, (COALESCE(year, 0)), (left(label, 40)) COLLATE "C", id)
    WHERE kind IN ('film', 'show') AND hidden_since IS NULL AND merged_into IS NULL;
CREATE INDEX items_year_asc_idx ON items (kind, (COALESCE(year, 10000)), sort_name, (left(label, 40)) COLLATE "C", id)
    WHERE kind IN ('film', 'show') AND hidden_since IS NULL AND merged_into IS NULL;
CREATE INDEX items_year_desc_idx ON items (kind, (COALESCE(year, 0)), sort_name, (left(label, 40)) COLLATE "C", id)
    WHERE kind IN ('film', 'show') AND hidden_since IS NULL AND merged_into IS NULL;
CREATE INDEX items_added_idx ON items (kind, added_order, id)
    WHERE kind IN ('film', 'show') AND hidden_since IS NULL AND merged_into IS NULL;
CREATE INDEX items_letter_idx ON items (kind, sort_group, sort_name, id)
    WHERE kind IN ('film', 'show') AND hidden_since IS NULL AND merged_into IS NULL;

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 10);
