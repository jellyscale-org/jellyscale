-- Readers of version 7 list every language a VobSub index names. Version 6 left
-- out each one the index gives without a code of two or three letters (none,
-- "unknown", a name, pt_BR), and concluded an index that names only such
-- languages to be no track. So every pair, the failed ones too, is read again
-- once.
--
-- Nothing else a reader finds has changed. Every other reading, one that no file
-- refers to included, is recorded here as read by version 7, so no film, text
-- subtitle, picture file or sound file is read again. A pair is the file whose
-- partner key is not empty.
--
-- Data only, and minimum_revision is not raised: an earlier release reads and
-- writes the table as it did. A reading it concludes once this has run is stored
-- as read by version 6, so a pair it reads is read again by version 7 as well.
UPDATE readings r SET reader = 7
WHERE r.reader = 6
    AND NOT EXISTS (SELECT 1 FROM side_files s WHERE s.reading_id = r.id AND s.partner_key <> '');
