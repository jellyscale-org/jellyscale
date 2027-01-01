-- Additive: an earlier release ignores these columns, so minimum_revision is
-- not raised. While one still sweeps it may remove a permanent copy, which is
-- then made again.
--
-- A permanent rendition is the 1080p copy of a 4K film or episode. Once it is
-- finished it is never removed for age or for room; the preparer takes the mark
-- away when a finished scan no longer finds the file, the file changed, or its
-- location no longer asks for 1080p copies.
ALTER TABLE prepared_renditions ADD COLUMN permanent boolean NOT NULL DEFAULT false,
    ADD COLUMN etag text;

-- What the preparer's last pass found of the permanent copies: how many 4K
-- files have theirs, how many do not, and the store budget that would hold them all.
ALTER TABLE sweeps ADD COLUMN ready integer, ADD COLUMN remaining integer, ADD COLUMN needed_bytes bigint;
