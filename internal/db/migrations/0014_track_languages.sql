-- Normalize every stored track's language to the contract's single form:
-- lower-case three-letter ISO 639-3 (deu, fra, nld rather than ger, fre, dut),
-- with an optional BCP 47 script or region subtag (por-BR, zho-Hant), removing
-- the language key when undetermined or unrecognised.
--
-- Converts existing readings rows in place so every track keeps its identity
-- (track_list_id and side_files.numbers are untouched) with no re-reading or
-- operator action. Idempotent: a second run updates no row. Raises
-- minimum_revision so no older binary writes non-canonical codes again.

CREATE OR REPLACE FUNCTION pg_temp.normalize_track_language(raw text) RETURNS text
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
    cleaned         text;
    parts           text[];
    base            text;
    mapped          text;
    script          text;
    region          text;
    script_from_map boolean := false;
    region_from_map boolean := false;
    part            text;
    idx             int;
    out_tag         text;
BEGIN
    cleaned := btrim(COALESCE(raw, ''));
    IF cleaned = '' THEN
        RETURN NULL;
    END IF;
    cleaned := lower(replace(cleaned, '_', '-'));
    parts := string_to_array(cleaned, '-');
    base := parts[1];

    IF base IN ('und', 'root') THEN
        RETURN NULL;
    END IF;
    IF array_length(parts, 1) = 1 AND base IN ('mis', 'mul', 'zxx') THEN
        RETURN base;
    END IF;

    mapped := CASE base
        -- Two-letter ISO 639-1 codes (190 entries)
        WHEN 'aa' THEN 'aar' WHEN 'ab' THEN 'abk' WHEN 'ae' THEN 'ave' WHEN 'af' THEN 'afr' WHEN 'ak' THEN 'aka' WHEN 'am' THEN 'amh'
        WHEN 'an' THEN 'arg' WHEN 'ar' THEN 'ara' WHEN 'as' THEN 'asm' WHEN 'av' THEN 'ava' WHEN 'ay' THEN 'aym' WHEN 'az' THEN 'aze'
        WHEN 'ba' THEN 'bak' WHEN 'be' THEN 'bel' WHEN 'bg' THEN 'bul' WHEN 'bh' THEN 'bih' WHEN 'bi' THEN 'bis' WHEN 'bm' THEN 'bam'
        WHEN 'bn' THEN 'ben' WHEN 'bo' THEN 'bod' WHEN 'br' THEN 'bre' WHEN 'bs' THEN 'bos' WHEN 'ca' THEN 'cat' WHEN 'ce' THEN 'che'
        WHEN 'ch' THEN 'cha' WHEN 'co' THEN 'cos' WHEN 'cr' THEN 'cre' WHEN 'cs' THEN 'ces' WHEN 'cu' THEN 'chu' WHEN 'cv' THEN 'chv'
        WHEN 'cy' THEN 'cym' WHEN 'da' THEN 'dan' WHEN 'de' THEN 'deu' WHEN 'dv' THEN 'div' WHEN 'dz' THEN 'dzo' WHEN 'ee' THEN 'ewe'
        WHEN 'el' THEN 'ell' WHEN 'en' THEN 'eng' WHEN 'eo' THEN 'epo' WHEN 'es' THEN 'spa' WHEN 'et' THEN 'est' WHEN 'eu' THEN 'eus'
        WHEN 'fa' THEN 'fas' WHEN 'ff' THEN 'ful' WHEN 'fi' THEN 'fin' WHEN 'fj' THEN 'fij' WHEN 'fo' THEN 'fao' WHEN 'fr' THEN 'fra'
        WHEN 'fy' THEN 'fry' WHEN 'ga' THEN 'gle' WHEN 'gd' THEN 'gla' WHEN 'gl' THEN 'glg' WHEN 'gn' THEN 'grn' WHEN 'gu' THEN 'guj'
        WHEN 'gv' THEN 'glv' WHEN 'ha' THEN 'hau' WHEN 'he' THEN 'heb' WHEN 'hi' THEN 'hin' WHEN 'ho' THEN 'hmo' WHEN 'hr' THEN 'hrv'
        WHEN 'ht' THEN 'hat' WHEN 'hu' THEN 'hun' WHEN 'hy' THEN 'hye' WHEN 'hz' THEN 'her' WHEN 'ia' THEN 'ina' WHEN 'id' THEN 'ind'
        WHEN 'ie' THEN 'ile' WHEN 'ig' THEN 'ibo' WHEN 'ii' THEN 'iii' WHEN 'ik' THEN 'ipk' WHEN 'in' THEN 'ind' WHEN 'io' THEN 'ido'
        WHEN 'is' THEN 'isl' WHEN 'it' THEN 'ita' WHEN 'iu' THEN 'iku' WHEN 'iw' THEN 'heb' WHEN 'ja' THEN 'jpn' WHEN 'ji' THEN 'yid'
        WHEN 'jv' THEN 'jav' WHEN 'jw' THEN 'jav' WHEN 'ka' THEN 'kat' WHEN 'kg' THEN 'kon' WHEN 'ki' THEN 'kik' WHEN 'kj' THEN 'kua'
        WHEN 'kk' THEN 'kaz' WHEN 'kl' THEN 'kal' WHEN 'km' THEN 'khm' WHEN 'kn' THEN 'kan' WHEN 'ko' THEN 'kor' WHEN 'kr' THEN 'kau'
        WHEN 'ks' THEN 'kas' WHEN 'ku' THEN 'kur' WHEN 'kv' THEN 'kom' WHEN 'kw' THEN 'cor' WHEN 'ky' THEN 'kir' WHEN 'la' THEN 'lat'
        WHEN 'lb' THEN 'ltz' WHEN 'lg' THEN 'lug' WHEN 'li' THEN 'lim' WHEN 'ln' THEN 'lin' WHEN 'lo' THEN 'lao' WHEN 'lt' THEN 'lit'
        WHEN 'lu' THEN 'lub' WHEN 'lv' THEN 'lav' WHEN 'mg' THEN 'mlg' WHEN 'mh' THEN 'mah' WHEN 'mi' THEN 'mri' WHEN 'mk' THEN 'mkd'
        WHEN 'ml' THEN 'mal' WHEN 'mn' THEN 'mon' WHEN 'mo' THEN 'ron-MD' WHEN 'mr' THEN 'mar' WHEN 'ms' THEN 'msa' WHEN 'mt' THEN 'mlt'
        WHEN 'my' THEN 'mya' WHEN 'na' THEN 'nau' WHEN 'nb' THEN 'nob' WHEN 'nd' THEN 'nde' WHEN 'ne' THEN 'nep' WHEN 'ng' THEN 'ndo'
        WHEN 'nl' THEN 'nld' WHEN 'nn' THEN 'nno' WHEN 'no' THEN 'nor' WHEN 'nr' THEN 'nbl' WHEN 'nv' THEN 'nav' WHEN 'ny' THEN 'nya'
        WHEN 'oc' THEN 'oci' WHEN 'oj' THEN 'oji' WHEN 'om' THEN 'orm' WHEN 'or' THEN 'ori' WHEN 'os' THEN 'oss' WHEN 'pa' THEN 'pan'
        WHEN 'pi' THEN 'pli' WHEN 'pl' THEN 'pol' WHEN 'ps' THEN 'pus' WHEN 'pt' THEN 'por' WHEN 'qu' THEN 'que' WHEN 'rm' THEN 'roh'
        WHEN 'rn' THEN 'run' WHEN 'ro' THEN 'ron' WHEN 'ru' THEN 'rus' WHEN 'rw' THEN 'kin' WHEN 'sa' THEN 'san' WHEN 'sc' THEN 'srd'
        WHEN 'sd' THEN 'snd' WHEN 'se' THEN 'sme' WHEN 'sg' THEN 'sag' WHEN 'sh' THEN 'srp-Latn' WHEN 'si' THEN 'sin' WHEN 'sk' THEN 'slk'
        WHEN 'sl' THEN 'slv' WHEN 'sm' THEN 'smo' WHEN 'sn' THEN 'sna' WHEN 'so' THEN 'som' WHEN 'sq' THEN 'sqi' WHEN 'sr' THEN 'srp'
        WHEN 'ss' THEN 'ssw' WHEN 'st' THEN 'sot' WHEN 'su' THEN 'sun' WHEN 'sv' THEN 'swe' WHEN 'sw' THEN 'swa' WHEN 'ta' THEN 'tam'
        WHEN 'te' THEN 'tel' WHEN 'tg' THEN 'tgk' WHEN 'th' THEN 'tha' WHEN 'ti' THEN 'tir' WHEN 'tk' THEN 'tuk' WHEN 'tl' THEN 'fil'
        WHEN 'tn' THEN 'tsn' WHEN 'to' THEN 'ton' WHEN 'tr' THEN 'tur' WHEN 'ts' THEN 'tso' WHEN 'tt' THEN 'tat' WHEN 'tw' THEN 'twi'
        WHEN 'ty' THEN 'tah' WHEN 'ug' THEN 'uig' WHEN 'uk' THEN 'ukr' WHEN 'ur' THEN 'urd' WHEN 'uz' THEN 'uzb' WHEN 've' THEN 'ven'
        WHEN 'vi' THEN 'vie' WHEN 'vo' THEN 'vol' WHEN 'wa' THEN 'wln' WHEN 'wo' THEN 'wol' WHEN 'xh' THEN 'xho' WHEN 'yi' THEN 'yid'
        WHEN 'yo' THEN 'yor' WHEN 'za' THEN 'zha' WHEN 'zh' THEN 'zho' WHEN 'zu' THEN 'zul'
        -- ISO 639-2/B bibliographic and retired ISO 639-3 codes (126 entries)
        WHEN 'aam' THEN 'aas' WHEN 'adp' THEN 'dzo' WHEN 'ajp' THEN 'apc' WHEN 'ajt' THEN 'aeb' WHEN 'alb' THEN 'sqi' WHEN 'arm' THEN 'hye'
        WHEN 'asd' THEN 'snz' WHEN 'aue' THEN 'ktz' WHEN 'ayx' THEN 'nun' WHEN 'baq' THEN 'eus' WHEN 'bgm' THEN 'bcg' WHEN 'bic' THEN 'bir'
        WHEN 'bjd' THEN 'drl' WHEN 'blg' THEN 'iba' WHEN 'bur' THEN 'mya' WHEN 'ccq' THEN 'rki' WHEN 'chi' THEN 'zho' WHEN 'cjr' THEN 'mom'
        WHEN 'cka' THEN 'cmr' WHEN 'cmk' THEN 'xch' WHEN 'coy' THEN 'pij' WHEN 'cqu' THEN 'quh' WHEN 'cze' THEN 'ces' WHEN 'dit' THEN 'dif'
        WHEN 'drh' THEN 'khk' WHEN 'drr' THEN 'kzk' WHEN 'drw' THEN 'prs' WHEN 'dut' THEN 'nld' WHEN 'fre' THEN 'fra' WHEN 'gav' THEN 'dev'
        WHEN 'geo' THEN 'kat' WHEN 'ger' THEN 'deu' WHEN 'gfx' THEN 'vaj' WHEN 'ggn' THEN 'gvr' WHEN 'gli' THEN 'kzk' WHEN 'gre' THEN 'ell'
        WHEN 'gti' THEN 'nyc' WHEN 'guv' THEN 'duz' WHEN 'hbs' THEN 'srp-Latn' WHEN 'hrr' THEN 'jal' WHEN 'ibi' THEN 'opa' WHEN 'ice' THEN 'isl'
        WHEN 'ilw' THEN 'gal' WHEN 'jeg' THEN 'oyb' WHEN 'kgc' THEN 'tdf' WHEN 'kgh' THEN 'kml' WHEN 'kgm' THEN 'plu' WHEN 'koj' THEN 'kwv'
        WHEN 'krm' THEN 'bmf' WHEN 'ktr' THEN 'dtp' WHEN 'kvs' THEN 'gdj' WHEN 'kwq' THEN 'yam' WHEN 'kxe' THEN 'tvd' WHEN 'kxl' THEN 'kru'
        WHEN 'kzj' THEN 'dtp' WHEN 'kzt' THEN 'dtp' WHEN 'lak' THEN 'ksp' WHEN 'lii' THEN 'raq' WHEN 'llo' THEN 'ngt' WHEN 'lmm' THEN 'rmx'
        WHEN 'mac' THEN 'mkd' WHEN 'mao' THEN 'mri' WHEN 'may' THEN 'msa' WHEN 'meg' THEN 'cir' WHEN 'mol' THEN 'ron-MD' WHEN 'mst' THEN 'mry'
        WHEN 'mwj' THEN 'vaj' WHEN 'myd' THEN 'aog' WHEN 'myt' THEN 'mry' WHEN 'nad' THEN 'xny' WHEN 'ncp' THEN 'kdz' WHEN 'nns' THEN 'nbr'
        WHEN 'nnx' THEN 'ngv' WHEN 'nom' THEN 'cbr' WHEN 'nts' THEN 'pij' WHEN 'nxu' THEN 'bpp' WHEN 'oun' THEN 'vaj' WHEN 'pat' THEN 'kxr'
        WHEN 'pcr' THEN 'adx' WHEN 'per' THEN 'fas' WHEN 'pmc' THEN 'huw' WHEN 'pmk' THEN 'crr' WHEN 'pmu' THEN 'phr' WHEN 'ppa' THEN 'bfy'
        WHEN 'ppr' THEN 'lcq' WHEN 'prp' THEN 'guj' WHEN 'pry' THEN 'prt' WHEN 'puz' THEN 'pub' WHEN 'rum' THEN 'ron' WHEN 'sca' THEN 'hle'
        WHEN 'scc' THEN 'srp' WHEN 'scr' THEN 'hrv' WHEN 'skk' THEN 'oyb' WHEN 'slo' THEN 'slk' WHEN 'smd' THEN 'kmb' WHEN 'snb' THEN 'iba'
        WHEN 'szd' THEN 'umi' WHEN 'tdu' THEN 'dtp' WHEN 'tgl' THEN 'fil' WHEN 'thc' THEN 'tpo' WHEN 'thw' THEN 'ola' WHEN 'thx' THEN 'oyb'
        WHEN 'tib' THEN 'bod' WHEN 'tie' THEN 'ras' WHEN 'tkk' THEN 'twm' WHEN 'tlw' THEN 'weo' WHEN 'tmk' THEN 'tdg' WHEN 'tmp' THEN 'tyj'
        WHEN 'tne' THEN 'kak' WHEN 'tnf' THEN 'prs' WHEN 'tpw' THEN 'tpn' WHEN 'tsf' THEN 'taj' WHEN 'uok' THEN 'ema' WHEN 'wel' THEN 'cym'
        WHEN 'xba' THEN 'cax' WHEN 'xia' THEN 'acn' WHEN 'xkh' THEN 'waw' WHEN 'xrq' THEN 'dmw' WHEN 'xss' THEN 'zko' WHEN 'ybd' THEN 'rki'
        WHEN 'yma' THEN 'lrr' WHEN 'ymt' THEN 'mtm' WHEN 'yos' THEN 'zom' WHEN 'yuu' THEN 'yug' WHEN 'zir' THEN 'scv' WHEN 'zkb' THEN 'kjh'
        ELSE base
    END;

    IF position('-' in mapped) > 0 THEN
        base := split_part(mapped, '-', 1);
        IF length(split_part(mapped, '-', 2)) = 4 THEN
            script := split_part(mapped, '-', 2);
            script_from_map := true;
        ELSE
            region := split_part(mapped, '-', 2);
            region_from_map := true;
        END IF;
    ELSE
        base := mapped;
    END IF;

    IF base !~ '^[a-z]{3}$' OR (base >= 'qaa' AND base <= 'qtz') THEN
        RETURN NULL;
    END IF;

    FOR idx IN 2..COALESCE(array_length(parts, 1), 1) LOOP
        part := parts[idx];
        IF (script IS NULL OR script_from_map) AND (region IS NULL OR region_from_map) AND part ~ '^[a-z]{4}$' THEN
            script := upper(left(part, 1)) || substr(part, 2);
            script_from_map := false;
        ELSIF (region IS NULL OR region_from_map) AND (part ~ '^[a-z]{2}$' OR part ~ '^[0-9]{3}$') THEN
            region := upper(part);
            region_from_map := false;
        ELSE
            RETURN NULL;
        END IF;
    END LOOP;

    out_tag := base;
    IF script IS NOT NULL THEN
        out_tag := out_tag || '-' || script;
    END IF;
    IF region IS NOT NULL THEN
        out_tag := out_tag || '-' || region;
    END IF;
    RETURN out_tag;
END;
$$;

UPDATE readings
SET tracks = jsonb_set(
    tracks,
    '{tracks}',
    (
        SELECT jsonb_agg(
            CASE
                WHEN NOT (elem.t ? 'language') THEN elem.t
                WHEN pg_temp.normalize_track_language(elem.t->>'language') IS NULL THEN elem.t - 'language'
                ELSE jsonb_set(elem.t, '{language}', to_jsonb(pg_temp.normalize_track_language(elem.t->>'language')))
            END
            ORDER BY elem.ord
        )
        FROM jsonb_array_elements(tracks->'tracks') WITH ORDINALITY AS elem(t, ord)
    )
)
WHERE tracks IS NOT NULL
    AND jsonb_typeof(tracks) = 'object'
    AND jsonb_typeof(tracks->'tracks') = 'array'
    AND EXISTS (
        SELECT 1
        FROM jsonb_array_elements(tracks->'tracks') AS elem
        WHERE elem ? 'language'
            AND (
                jsonb_typeof(elem->'language') <> 'string'
                OR pg_temp.normalize_track_language(elem->>'language') IS DISTINCT FROM (elem->>'language')
            )
    );

DROP FUNCTION pg_temp.normalize_track_language(text);

UPDATE public.jellyscale_schema SET minimum_revision = GREATEST(minimum_revision, 14);
