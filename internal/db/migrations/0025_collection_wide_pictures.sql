-- A film's and a show's wide picture: where it is kept, the version it was
-- chosen at, its size as shown, and whether its name says it carries lettering.
ALTER TABLE items
    ADD COLUMN wide_location text,
    ADD COLUMN wide_key text,
    ADD COLUMN wide_version text,
    ADD COLUMN wide_width integer CHECK (wide_width >= 1),
    ADD COLUMN wide_height integer CHECK (wide_height >= 1),
    ADD COLUMN wide_lettering boolean,
    ADD CONSTRAINT items_wide_picture_whole CHECK (
        num_nulls(wide_location, wide_key, wide_version, wide_width, wide_height, wide_lettering) IN (0, 6));
