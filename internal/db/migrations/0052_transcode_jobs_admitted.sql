-- Capacity baseline carried by a job admitted as a replacement of a live
-- playback on the same viewer's device, so unchanged workers can claim and
-- help it even when learned capacity fell, a mid-film restart priced GPU
-- decode higher, or a failed GPU decode disabled that profile. Additive and
-- forward-only.

ALTER TABLE transcode_jobs ADD COLUMN admitted jsonb;
