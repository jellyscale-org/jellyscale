-- Profile-private personal collections of titles and their ordered membership.
-- Deleting a profile or collection cascades to its collections and items.
-- title_id carries no foreign key to items so hidden, removed, or merged
-- titles do not block reads or cascade-delete a viewer's saved order; reads
-- omit non-listed titles and resolve merges.
-- Additive and forward-only: earlier releases neither read nor write these
-- tables, so minimum_revision is not raised.

CREATE TABLE profile_collections (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    name text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX profile_collections_profile_idx
    ON profile_collections (profile_id, created_at, id);

CREATE TABLE profile_collection_items (
    collection_id uuid NOT NULL REFERENCES profile_collections(id) ON DELETE CASCADE,
    title_id uuid NOT NULL,
    position integer NOT NULL CHECK (position >= 0),
    added_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (collection_id, title_id)
);
CREATE INDEX profile_collection_items_order_idx
    ON profile_collection_items (collection_id, position, added_at, title_id);
