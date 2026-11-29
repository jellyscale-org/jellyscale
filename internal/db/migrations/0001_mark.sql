-- The mark this release uses to decide whether a database is jellyscale's and
-- how far its schema has been brought. Made in the first migration's own
-- transaction, so a stop before the row is written leaves no tables behind.
CREATE TABLE public.jellyscale_schema (
    revision integer NOT NULL,
    minimum_revision integer NOT NULL
);
INSERT INTO public.jellyscale_schema (revision, minimum_revision) VALUES (1, 1);
