-- An episode its file does not name has no name: the app words it from its
-- number. Earlier releases stored "Episode N", which is cleared here. A file
-- whose own title reads like that gets it back at the next scan, which compares
-- the file's title with the stored one. minimum_revision is raised so that no
-- older worker writes the made-up names again.

UPDATE items SET name = '' WHERE kind = 'episode' AND name = 'Episode ' || episode;

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 11);
