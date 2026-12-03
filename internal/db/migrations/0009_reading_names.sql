-- Store readings' tracks and chapters in jellyscale's own names and values,
-- drop the checked_sources.streams view alias and unused items.primary_image_key
-- column, and raise minimum_revision so no older binary starts against the
-- converted rows.
--
-- Upgrade stops every replica (api and worker) before starting the new version:
-- mixed versions break both ways. This migration rewrites every existing
-- readings row under the migration lock; each update is idempotent and changes
-- only rows that still hold the earlier shape.

UPDATE readings
SET tracks = (
    CASE
        WHEN jsonb_typeof(tracks->'picture') = 'object' AND tracks->'picture'->>'Type' = 'Video' THEN
            jsonb_build_object(
                'picture',
                jsonb_strip_nulls(jsonb_build_object(
                    'index', COALESCE((tracks->'picture'->>'Index')::int, 0),
                    'codec', NULLIF(tracks->'picture'->>'Codec', ''),
                    'profile', NULLIF(tracks->'picture'->>'Profile', ''),
                    'level', NULLIF((tracks->'picture'->>'Level')::int, 0),
                    'width', NULLIF((tracks->'picture'->>'Width')::int, 0),
                    'height', NULLIF((tracks->'picture'->>'Height')::int, 0),
                    'bitDepth', NULLIF((tracks->'picture'->>'BitDepth')::int, 0),
                    'frameRate', CASE
                        WHEN COALESCE((tracks->'picture'->>'AverageFrameRate')::double precision, 0) <> 0
                        THEN tracks->'picture'->'AverageFrameRate'
                    END,
                    'interlaced', CASE
                        WHEN COALESCE((tracks->'picture'->>'IsInterlaced')::boolean, false)
                        THEN to_jsonb(true)
                    END,
                    'bitrate', NULLIF((tracks->'picture'->>'BitRate')::bigint, 0),
                    'lengthMs', NULLIF(COALESCE((tracks->'picture'->>'DurationTicks')::bigint, 0) / 10000, 0),
                    'transfer', NULLIF(tracks->'picture'->>'ColorTransfer', ''),
                    'hdr10Plus', CASE
                        WHEN COALESCE((tracks->'picture'->>'Hdr10PlusPresentFlag')::boolean, false)
                        THEN to_jsonb(true)
                    END,
                    'dolbyVision', CASE
                        WHEN (tracks->'picture') ? 'DvProfile'
                            AND tracks->'picture'->'DvProfile' IS NOT NULL
                            AND jsonb_typeof(tracks->'picture'->'DvProfile') <> 'null'
                        THEN jsonb_build_object(
                            'profile', (tracks->'picture'->>'DvProfile')::int,
                            'level', COALESCE((tracks->'picture'->>'DvLevel')::int, 0),
                            'compatibility', COALESCE((tracks->'picture'->>'DvBlSignalCompatibilityId')::int, 0)
                        )
                    END
                ))
            )
        ELSE '{}'::jsonb
    END
    || jsonb_build_object(
        'tracks',
        COALESCE(
            (
                SELECT jsonb_agg(
                    jsonb_strip_nulls(jsonb_build_object(
                        'index', COALESCE((elem.t->>'Index')::int, 0),
                        'kind', CASE elem.t->>'Type'
                            WHEN 'Audio' THEN 'audio'
                            WHEN 'Subtitle' THEN 'subtitle'
                            ELSE lower(COALESCE(elem.t->>'Type', ''))
                        END,
                        'codec', CASE elem.t->>'Codec'
                            WHEN 'PGSSUB' THEN 'hdmv_pgs_subtitle'
                            WHEN 'DVDSUB' THEN 'dvd_subtitle'
                            WHEN 'DVBSUB' THEN 'dvb_subtitle'
                            ELSE NULLIF(elem.t->>'Codec', '')
                        END,
                        'profile', NULLIF(elem.t->>'Profile', ''),
                        'language', NULLIF(elem.t->>'Language', ''),
                        'title', NULLIF(elem.t->>'Title', ''),
                        'channels', NULLIF((elem.t->>'Channels')::int, 0),
                        'sampleRate', NULLIF((elem.t->>'SampleRate')::int, 0),
                        'bitrate', NULLIF((elem.t->>'BitRate')::bigint, 0),
                        'width', NULLIF((elem.t->>'Width')::int, 0),
                        'height', NULLIF((elem.t->>'Height')::int, 0),
                        'text', CASE
                            WHEN COALESCE((elem.t->>'IsTextSubtitleStream')::boolean, false)
                            THEN to_jsonb(true)
                        END,
                        'image', CASE
                            WHEN COALESCE((elem.t->>'IsImageSubtitleStream')::boolean, false)
                            THEN to_jsonb(true)
                        END,
                        'default', CASE
                            WHEN COALESCE((elem.t->>'IsDefault')::boolean, false)
                            THEN to_jsonb(true)
                        END,
                        'forced', CASE
                            WHEN COALESCE((elem.t->>'IsForced')::boolean, false)
                            THEN to_jsonb(true)
                        END,
                        'hearingImpaired', CASE
                            WHEN COALESCE((elem.t->>'IsHearingImpaired')::boolean, false)
                            THEN to_jsonb(true)
                        END,
                        'audioDescription', CASE
                            WHEN COALESCE((elem.t->>'IsAudioDescription')::boolean, false)
                            THEN to_jsonb(true)
                        END,
                        'commentary', CASE
                            WHEN COALESCE((elem.t->>'IsCommentary')::boolean, false)
                            THEN to_jsonb(true)
                        END,
                        'beside', CASE
                            WHEN COALESCE((elem.t->>'IsBeside')::boolean, false)
                                OR COALESCE((elem.t->>'IsExternal')::boolean, false)
                            THEN to_jsonb(true)
                        END,
                        'key', NULLIF(elem.t->>'Path', ''),
                        'version', NULLIF(elem.t->>'FileETag', ''),
                        'partnerKey', NULLIF(elem.t->>'SubPath', ''),
                        'partnerVersion', NULLIF(elem.t->>'SubETag', ''),
                        'fingerprint', NULLIF(elem.t->>'Fingerprint', ''),
                        'pairPosition', NULLIF((elem.t->>'PairPosition')::int, 0),
                        'unreadable', CASE
                            WHEN COALESCE((elem.t->>'Unreadable')::boolean, false)
                            THEN to_jsonb(true)
                        END
                    ))
                    ORDER BY elem.ord
                )
                FROM jsonb_array_elements(
                    CASE WHEN jsonb_typeof(tracks->'tracks') = 'array' THEN tracks->'tracks' ELSE '[]'::jsonb END
                ) WITH ORDINALITY AS elem(t, ord)
            ),
            '[]'::jsonb
        ),
        'attachments',
        COALESCE(
            (
                SELECT jsonb_agg(
                    jsonb_strip_nulls(jsonb_build_object(
                        'index', COALESCE((elem.a->>'Index')::int, 0),
                        'fileName', NULLIF(elem.a->>'FileName', ''),
                        'mimeType', NULLIF(elem.a->>'MimeType', '')
                    ))
                    ORDER BY elem.ord
                )
                FROM jsonb_array_elements(
                    CASE WHEN jsonb_typeof(tracks->'attachments') = 'array' THEN tracks->'attachments' ELSE '[]'::jsonb END
                ) WITH ORDINALITY AS elem(a, ord)
            ),
            '[]'::jsonb
        )
    )
)
WHERE tracks IS NOT NULL
    AND jsonb_typeof(tracks) = 'object'
    AND (
        (jsonb_typeof(tracks->'picture') = 'object' AND (tracks->'picture') ? 'Type')
        OR EXISTS (
            SELECT 1
            FROM jsonb_array_elements(
                CASE WHEN jsonb_typeof(tracks->'tracks') = 'array' THEN tracks->'tracks' ELSE '[]'::jsonb END
            ) AS elem
            WHERE elem ? 'Type'
        )
        OR EXISTS (
            SELECT 1
            FROM jsonb_array_elements(
                CASE WHEN jsonb_typeof(tracks->'attachments') = 'array' THEN tracks->'attachments' ELSE '[]'::jsonb END
            ) AS elem
            WHERE elem ? 'Type'
        )
    );

UPDATE readings
SET chapters = COALESCE(
    (
        SELECT jsonb_agg(
            jsonb_build_object(
                'startMs', (elem.c->>'StartMs')::bigint,
                'name', elem.c->'Name'
            )
            ORDER BY elem.ord
        )
        FROM jsonb_array_elements(chapters) WITH ORDINALITY AS elem(c, ord)
    ),
    '[]'::jsonb
)
WHERE chapters IS NOT NULL
    AND jsonb_typeof(chapters) = 'array'
    AND EXISTS (
        SELECT 1
        FROM jsonb_array_elements(chapters) AS elem
        WHERE elem ? 'StartMs' OR elem ? 'Name'
    );

DROP VIEW IF EXISTS checked_sources;
CREATE VIEW checked_sources AS
SELECT m.*, r.kind AS reading_kind, r.state AS reading_state, r.reason AS reading_reason,
    r.track_list_id, r.container, r.length_ms, r.start_ms, r.tracks,
    r.chapters, r.keyframes, r.video_end, r.dropped_keyframes, r.image_cues
FROM media_sources m
JOIN readings r ON r.id = m.reading_id
WHERE m.checked_token = m.object_etag
    AND CASE WHEN r.content_identity <> '' THEN m.content_identity = r.content_identity
        ELSE r.media_source_id = m.id AND r.token = m.object_etag END;

ALTER TABLE items DROP COLUMN IF EXISTS primary_image_key;

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 9);
