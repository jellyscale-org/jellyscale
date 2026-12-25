-- Readers of version 8 record SDH inferred from a subtitle's title or
-- container name tag (such as MP4/MOV tags.name) in hearingImpairedFromTitle.
-- MP4 and QuickTime readings store that name only under tags.name, not in
-- track.title, so existing MP4 and MOV video readings are read again once.
--
-- Every other reading (non-MP4/MOV videos and files beside videos) is already
-- covered by read-time title derivation and is recorded here as read by version
-- 8 so it is not read again.
--
-- Data only, and minimum_revision is not raised: an earlier release ignores the
-- additive hearingImpairedFromTitle field and reads/writes the table as before.
-- Any MP4/MOV reading it concludes after this runs is stored as reader 7, so
-- reader 8 reads it again once.
UPDATE readings r SET reader = 8
WHERE r.reader = 7
    AND NOT (r.kind = 'video' AND COALESCE(r.container, '') IN ('mp4', 'mov'));
