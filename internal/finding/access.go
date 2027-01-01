package finding

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/people"
)

const (
	// MaxApprovalBatch bounds how many title IDs one approve/block/revoke
	// request may accept.
	MaxApprovalBatch = 200
	maxReviewCursor  = 1024

	// Unreviewed reasons surfaced by ListUnreviewed.
	ReasonNewTitle    = "new-title"
	ReasonNewVersion  = "new-version"
	ReasonMergedTitle = "merged-title"
	ReasonSpecials    = "specials"
)

// ApprovalEntry is one explicit profile approval or block record with its
// title summary.
type ApprovalEntry struct {
	TitleID      string
	Kind         string
	Name         string
	Label        *string
	Year         *int
	Poster       string
	Wide         collection.WidePicture
	Decision     string
	DecidedAt    time.Time
	ShowID       string
	ShowName     string
	SeasonNumber *int
	Specials     *bool
}

// ApprovalPage is one page of explicit approvals/blocks.
type ApprovalPage struct {
	Entries []ApprovalEntry
	Next    string
}

// UnreviewedEntry is one title, specials season, or new version awaiting review
// for a profile.
type UnreviewedEntry struct {
	TitleID                string
	Kind                   string
	Name                   string
	Label                  *string
	Year                   *int
	Poster                 string
	Wide                   collection.WidePicture
	Reason                 string
	UnreviewedVersionCount int
	ShowID                 string
	ShowName               string
	SeasonNumber           *int
	Specials               *bool
}

// UnreviewedPage is one page of titles awaiting review.
type UnreviewedPage struct {
	Entries []UnreviewedEntry
	Next    string
}

// ApprovalWriteResult reports how many titles were updated and which profile
// ID was modified (so callers can end disallowed active playbacks for limited
// profiles).
type ApprovalWriteResult struct {
	ProfileID string
	Limited   bool
	Updated   int
	Decision  string
}

// ApprovalRevokeResult reports how many approval rows were removed and which
// profile ID was modified.
type ApprovalRevokeResult struct {
	ProfileID string
	Limited   bool
	Removed   int64
}

// accessQuerier is satisfied by *pgxpool.Pool and pgx.Tx.
type accessQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// resolveAccess returns the viewer's current account approval and profile
// limitedness from shared storage. It fails closed when neither DeviceID nor
// ProfileID is supplied.
func resolveAccess(ctx context.Context, q accessQuerier, viewer Viewer) (people.AccessState, error) {
	if viewer.Access != nil {
		return *viewer.Access, nil
	}
	if viewer.DeviceID != "" {
		return people.ActingAccess(ctx, q, viewer.DeviceID)
	}
	if viewer.ProfileID != "" {
		return people.ProfileAccess(ctx, q, viewer.AccountID, viewer.ProfileID)
	}
	return people.AccessState{}, people.NotSignedIn
}

// The SQL fragments below splice a caller's columns into subqueries of their
// own. A name declared inside one would capture a caller's column of the same
// name and quietly match nothing, so each carries the acl_ prefix, which no
// caller uses. Callers pass qualified columns for the same reason.

// isBlockedSQL reports whether itemExpr or any item merged into itemExpr has an
// explicit block decision for profileParam.
func isBlockedSQL(itemExpr, profileParam string) string {
	return `EXISTS (
		WITH RECURSIVE acl_m AS (
			SELECT ` + itemExpr + ` AS id
			UNION
			SELECT acl_mi.id FROM items acl_mi JOIN acl_m ON acl_mi.merged_into = acl_m.id
		)
		SELECT 1 FROM acl_m
		JOIN profile_title_approvals acl_pta ON acl_pta.title_id = acl_m.id
		WHERE acl_pta.profile_id = ` + profileParam + `::uuid AND acl_pta.decision = 'block'
	)`
}

// isExplicitlyApprovedSQL reports whether itemExpr AND every item merged into
// itemExpr has an explicit approve decision for profileParam (so joining two
// titles grants only if both were granted, and any block denies).
func isExplicitlyApprovedSQL(itemExpr, profileParam string) string {
	return `(EXISTS (
		SELECT 1 FROM profile_title_approvals acl_pta
		WHERE acl_pta.profile_id = ` + profileParam + `::uuid AND acl_pta.title_id = ` + itemExpr + ` AND acl_pta.decision = 'approve'
	) AND NOT EXISTS (
		WITH RECURSIVE acl_m AS (
			SELECT ` + itemExpr + ` AS id
			UNION
			SELECT acl_mi.id FROM items acl_mi JOIN acl_m ON acl_mi.merged_into = acl_m.id
		)
		SELECT 1 FROM acl_m
		WHERE NOT EXISTS (
			SELECT 1 FROM profile_title_approvals acl_pta
			WHERE acl_pta.profile_id = ` + profileParam + `::uuid AND acl_pta.title_id = acl_m.id AND acl_pta.decision = 'approve'
		)
	))`
}

// filmAllowedSQL reports whether a canonical listed film is allowed for profileParam.
func filmAllowedSQL(itemExpr, profileParam string) string {
	return isExplicitlyApprovedSQL(itemExpr, profileParam)
}

// seasonAllowedSQL reports whether a canonical listed season is allowed for profileParam.
// Regular seasons inherit from an approved show; specials (season 0) never do.
func seasonAllowedSQL(seasonExpr, seasonNumExpr, showExpr, profileParam string) string {
	return `(NOT ` + isBlockedSQL(showExpr, profileParam) + `
		AND NOT ` + isBlockedSQL(seasonExpr, profileParam) + `
		AND (
			` + isExplicitlyApprovedSQL(seasonExpr, profileParam) + `
			OR (` + seasonNumExpr + ` > 0 AND ` + isExplicitlyApprovedSQL(showExpr, profileParam) + `)
		))`
}

// episodeAllowedSQL reports whether a canonical listed episode is allowed for profileParam.
// Regular episodes inherit from an approved season or show; specials (season 0)
// inherit only from an explicitly approved specials season or episode.
func episodeAllowedSQL(epExpr, seasonExpr, seasonNumExpr, showExpr, profileParam string) string {
	return `(NOT ` + isBlockedSQL(showExpr, profileParam) + `
		AND NOT ` + isBlockedSQL(seasonExpr, profileParam) + `
		AND NOT ` + isBlockedSQL(epExpr, profileParam) + `
		AND (
			` + isExplicitlyApprovedSQL(epExpr, profileParam) + `
			OR ` + isExplicitlyApprovedSQL(seasonExpr, profileParam) + `
			OR (` + seasonNumExpr + ` > 0 AND ` + isExplicitlyApprovedSQL(showExpr, profileParam) + `)
		))`
}

// showVisibleSQL reports whether a canonical listed show is visible for profileParam:
// not blocked, and either explicitly approved or holding at least one allowed
// season or episode.
func showVisibleSQL(showExpr, profileParam string) string {
	return `(NOT ` + isBlockedSQL(showExpr, profileParam) + `
		AND (
			` + isExplicitlyApprovedSQL(showExpr, profileParam) + `
			OR EXISTS (
				SELECT 1 FROM items acl_s
				WHERE acl_s.parent_id = ` + showExpr + ` AND acl_s.kind = 'season'
					AND acl_s.hidden_since IS NULL AND acl_s.merged_into IS NULL
					AND NOT ` + isBlockedSQL("acl_s.id", profileParam) + `
					AND (
						` + isExplicitlyApprovedSQL("acl_s.id", profileParam) + `
						OR EXISTS (
							SELECT 1 FROM items acl_e
							WHERE acl_e.parent_id = acl_s.id AND acl_e.kind = 'episode'
								AND acl_e.hidden_since IS NULL AND acl_e.merged_into IS NULL
								AND NOT ` + isBlockedSQL("acl_e.id", profileParam) + `
								AND ` + isExplicitlyApprovedSQL("acl_e.id", profileParam) + `
						)
					)
			)
		))`
}

// seasonVisibleSQL reports whether a season should appear in show details:
// fully allowed, or holding at least one explicitly approved non-blocked episode.
func seasonVisibleSQL(seasonExpr, seasonNumExpr, showExpr, profileParam string) string {
	return `(NOT ` + isBlockedSQL(showExpr, profileParam) + `
		AND NOT ` + isBlockedSQL(seasonExpr, profileParam) + `
		AND (
			` + isExplicitlyApprovedSQL(seasonExpr, profileParam) + `
			OR (` + seasonNumExpr + ` > 0 AND ` + isExplicitlyApprovedSQL(showExpr, profileParam) + `)
			OR EXISTS (
				SELECT 1 FROM items acl_e
				WHERE acl_e.parent_id = ` + seasonExpr + ` AND acl_e.kind = 'episode'
					AND acl_e.hidden_since IS NULL AND acl_e.merged_into IS NULL
					AND NOT ` + isBlockedSQL("acl_e.id", profileParam) + `
					AND ` + isExplicitlyApprovedSQL("acl_e.id", profileParam) + `
			)
		))`
}

// mergeGroupIDs returns titleID together with all IDs whose merged_into chain
// resolves to titleID.
func mergeGroupIDs(ctx context.Context, q accessQuerier, titleID string) ([]string, error) {
	rows, err := q.Query(ctx, `WITH RECURSIVE m AS (
			SELECT $1::uuid AS id
			UNION
			SELECT mi.id FROM items mi JOIN m ON mi.merged_into = m.id
		)
		SELECT id::text FROM m ORDER BY id`, titleID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// titleAllowed reports whether a canonical listed title is allowed (or, for
// shows/seasons with allowPartial=true, has at least one visible child).
func titleAllowed(ctx context.Context, q accessQuerier, access people.AccessState, found title, allowPartial bool) (bool, error) {
	if !access.AccountApproved {
		return false, nil
	}
	if !access.Limited {
		return true, nil
	}
	var pred string
	switch found.kind {
	case "film":
		pred = filmAllowedSQL("$1::uuid", "$2")
	case "show":
		if allowPartial {
			pred = showVisibleSQL("$1::uuid", "$2")
		} else {
			pred = `(NOT ` + isBlockedSQL("$1::uuid", "$2") + ` AND ` + isExplicitlyApprovedSQL("$1::uuid", "$2") + `)`
		}
	case "season":
		if allowPartial {
			pred = seasonVisibleSQL("$1::uuid", "$3::integer", "$4::uuid", "$2")
		} else {
			pred = seasonAllowedSQL("$1::uuid", "$3::integer", "$4::uuid", "$2")
		}
		var allowed bool
		err := q.QueryRow(ctx, `SELECT `+pred, found.id, access.ProfileID, found.season, found.parentID).Scan(&allowed)
		return allowed, err
	case "episode":
		var allowed bool
		err := q.QueryRow(ctx, `SELECT `+episodeAllowedSQL("$1::uuid", "$3::uuid", "$4::integer", "$5::uuid", "$2"),
			found.id, access.ProfileID, found.parentID, found.parentSeason, found.grandparentID).Scan(&allowed)
		return allowed, err
	default:
		return false, nil
	}
	var allowed bool
	err := q.QueryRow(ctx, `SELECT `+pred, found.id, access.ProfileID).Scan(&allowed)
	return allowed, err
}

// allowedReadingIDs determines which reading_id versions of a film or episode
// a limited profile may see and play.
//   - For a film (or an explicitly approved episode): only versions whose
//     source_id or reading_id matches the profile's approval snapshot are
//     allowed. An in-place replacement keeps the same source_id and stays
//     allowed; a mirror copy keeps the same reading_id and stays allowed; a new
//     version added alongside has neither and stays hidden until reviewed.
//   - For an episode inherited from an approved season or show: if any copy of
//     the episode matches the approval snapshot, only matching copies/versions
//     are allowed. If NO copy matches (a later episode added after the show or
//     season was approved), its earliest checked version (and mirror copies of
//     that reading) is allowed automatically, while any additional version added
//     later awaits review.
func allowedReadingIDs(ctx context.Context, q accessQuerier, profileID string, found title) (map[string]bool, error) {
	explicit := found.kind == "film"
	var grantRoots []string
	if found.kind == "film" {
		grantRoots = []string{found.id}
	} else {
		var epExplicit bool
		if err := q.QueryRow(ctx, `SELECT `+isExplicitlyApprovedSQL("$1::uuid", "$2"), found.id, profileID).Scan(&epExplicit); err != nil {
			return nil, err
		}
		if epExplicit {
			explicit = true
			grantRoots = []string{found.id}
		} else {
			var seasonApproved, showApproved bool
			if err := q.QueryRow(ctx, `SELECT `+isExplicitlyApprovedSQL("$1::uuid", "$2")+`, (`+
				"$4::integer > 0 AND "+isExplicitlyApprovedSQL("$3::uuid", "$2")+`)`,
				found.parentID, profileID, found.grandparentID, found.parentSeason).Scan(&seasonApproved, &showApproved); err != nil {
				return nil, err
			}
			if seasonApproved {
				grantRoots = append(grantRoots, found.parentID)
			}
			if showApproved {
				grantRoots = append(grantRoots, found.grandparentID)
			}
		}
	}
	if len(grantRoots) == 0 {
		return map[string]bool{}, nil
	}

	var grantIDs []string
	for _, root := range grantRoots {
		members, err := mergeGroupIDs(ctx, q, root)
		if err != nil {
			return nil, err
		}
		grantIDs = append(grantIDs, members...)
	}

	type copyRow struct {
		sourceID  string
		readingID string
		matched   bool
	}
	rows, err := q.Query(ctx, `SELECT c.id::text, c.reading_id::text,
			(EXISTS (
				SELECT 1 FROM profile_approved_sources pas
				WHERE pas.profile_id = $2::uuid AND pas.approval_title_id = ANY($3::uuid[]) AND pas.source_id = c.id
			) OR EXISTS (
				SELECT 1 FROM profile_approved_versions pav
				WHERE pav.profile_id = $2::uuid AND pav.approval_title_id = ANY($3::uuid[]) AND pav.reading_id = c.reading_id
			)) AS matched
		FROM checked_sources c
		WHERE c.item_id = $1::uuid AND c.state IN ('present', 'held') AND c.reading_id IS NOT NULL
		ORDER BY c.added_at, c.id`, found.id, profileID, grantIDs)
	if err != nil {
		return nil, err
	}
	copies, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (copyRow, error) {
		var c copyRow
		err := row.Scan(&c.sourceID, &c.readingID, &c.matched)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	anyMatched := false
	for _, c := range copies {
		if c.matched {
			anyMatched = true
			allowed[strings.ToLower(c.readingID)] = true
		}
	}
	if !anyMatched && !explicit && len(copies) > 0 {
		// Only a later episode added after the covering show or season was
		// approved gets its earliest checked version automatically. Removing an
		// approved copy of a pre-existing episode must never promote an
		// unreviewed version.
		var later bool
		if err := q.QueryRow(ctx, `SELECT COALESCE(
				(SELECT min(ms.added_at) FROM media_sources ms WHERE ms.item_id = $1::uuid)
				> (SELECT max(pta.decided_at) FROM profile_title_approvals pta
					WHERE pta.profile_id = $2::uuid AND pta.title_id = ANY($3::uuid[]) AND pta.decision = 'approve'),
				false)`, found.id, profileID, grantIDs).Scan(&later); err != nil {
			return nil, err
		}
		if later {
			allowed[strings.ToLower(copies[0].readingID)] = true
		}
	}
	return allowed, nil
}

// filmAllowedCopySQL reports whether a checked_sources row (copyAlias) of a
// canonical film (itemExpr) is allowed for a limited profile (profileParam).
func filmAllowedCopySQL(copyAlias, itemExpr, profileParam string) string {
	return `EXISTS (
		WITH RECURSIVE acl_m AS (
			SELECT ` + itemExpr + ` AS id
			UNION
			SELECT acl_mi.id FROM items acl_mi JOIN acl_m ON acl_mi.merged_into = acl_m.id
		)
		SELECT 1 FROM acl_m
		WHERE EXISTS (
			SELECT 1 FROM profile_approved_sources acl_pas
			WHERE acl_pas.profile_id = ` + profileParam + `::uuid AND acl_pas.approval_title_id = acl_m.id AND acl_pas.source_id = ` + copyAlias + `.id
		) OR EXISTS (
			SELECT 1 FROM profile_approved_versions acl_pav
			WHERE acl_pav.profile_id = ` + profileParam + `::uuid AND acl_pav.approval_title_id = acl_m.id AND acl_pav.reading_id = ` + copyAlias + `.reading_id
		)
	)`
}

// episodeAllowedCopySQL reports whether a checked_sources row (copyAlias) of a
// canonical listed episode (epExpr, under seasonExpr/seasonNumExpr/showExpr) is
// allowed for a limited profile (profileParam), matching allowedReadingIDs.
func episodeAllowedCopySQL(copyAlias, epExpr, seasonExpr, seasonNumExpr, showExpr, profileParam string) string {
	return `EXISTS (
		WITH RECURSIVE acl_ep_grants AS (
			SELECT ` + epExpr + ` AS id WHERE ` + isExplicitlyApprovedSQL(epExpr, profileParam) + `
			UNION
			SELECT ` + seasonExpr + ` AS id WHERE NOT ` + isExplicitlyApprovedSQL(epExpr, profileParam) + ` AND ` + isExplicitlyApprovedSQL(seasonExpr, profileParam) + `
			UNION
			SELECT ` + showExpr + ` AS id WHERE NOT ` + isExplicitlyApprovedSQL(epExpr, profileParam) + ` AND ` + seasonNumExpr + ` > 0 AND ` + isExplicitlyApprovedSQL(showExpr, profileParam) + `
		), acl_all_grants AS (
			SELECT id FROM acl_ep_grants
			UNION
			SELECT acl_mi.id FROM items acl_mi JOIN acl_all_grants acl_ag ON acl_mi.merged_into = acl_ag.id
		), acl_ep_copies AS (
			SELECT acl_c.id, acl_c.reading_id, acl_c.added_at,
				(EXISTS (
					SELECT 1 FROM profile_approved_sources acl_pas
					JOIN acl_all_grants acl_ag ON acl_ag.id = acl_pas.approval_title_id
					WHERE acl_pas.profile_id = ` + profileParam + `::uuid AND acl_pas.source_id = acl_c.id
				) OR EXISTS (
					SELECT 1 FROM profile_approved_versions acl_pav
					JOIN acl_all_grants acl_ag ON acl_ag.id = acl_pav.approval_title_id
					WHERE acl_pav.profile_id = ` + profileParam + `::uuid AND acl_pav.reading_id = acl_c.reading_id
				)) AS matched
			FROM checked_sources acl_c
			WHERE acl_c.item_id = ` + epExpr + ` AND acl_c.state IN ('present', 'held') AND acl_c.reading_id IS NOT NULL
		)
		SELECT 1 WHERE (
			EXISTS (
				SELECT 1 FROM acl_ep_copies acl_ec
				WHERE acl_ec.matched AND acl_ec.reading_id = ` + copyAlias + `.reading_id
			)
			OR (
				NOT ` + isExplicitlyApprovedSQL(epExpr, profileParam) + `
				AND NOT EXISTS (SELECT 1 FROM acl_ep_copies acl_ec WHERE acl_ec.matched)
				AND COALESCE((SELECT min(acl_ms.added_at) FROM media_sources acl_ms WHERE acl_ms.item_id = ` + epExpr + `) >
					(SELECT max(acl_pta.decided_at) FROM profile_title_approvals acl_pta JOIN acl_all_grants acl_ag ON acl_ag.id = acl_pta.title_id
						WHERE acl_pta.profile_id = ` + profileParam + `::uuid AND acl_pta.decision = 'approve'), false)
				AND ` + copyAlias + `.reading_id = (SELECT acl_ec.reading_id FROM acl_ep_copies acl_ec ORDER BY acl_ec.added_at, acl_ec.id LIMIT 1)
			)
		)
	)`
}

// allowedReadings pairs each of the films and episodes in ids with each reading
// of it the profile may see: allowedReadingIDs for many titles at once. An
// allowed reading is allowed on all of its copies.
func allowedReadings(ctx context.Context, q accessQuerier, profileID string, ids []string) (titles, readings []string, err error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT c.item_id::text, c.reading_id::text
		FROM checked_sources c
		JOIN items t ON t.id = c.item_id
		LEFT JOIN items p ON p.id = t.parent_id
		WHERE c.item_id = ANY($1::uuid[]) AND c.state IN ('present', 'held')
			AND ((t.kind = 'film' AND `+filmAllowedCopySQL("c", "t.id", "$2")+`)
				OR (t.kind = 'episode' AND `+episodeAllowedCopySQL("c", "t.id", "p.id", "COALESCE(p.season, 0)", "p.parent_id", "$2")+`))`,
		ids, profileID)
	if err != nil {
		return nil, nil, err
	}
	var title, reading string
	_, err = pgx.ForEachRow(rows, []any{&title, &reading}, func() error {
		titles, readings = append(titles, title), append(readings, reading)
		return nil
	})
	return titles, readings, err
}

// allowedReadyAndLengths computes Ready and StartLength (matching
// collection.ReadyTitles and collection.StartLengths) restricted to the
// versions allowed for a limited profile. It asks the same however many titles
// there are.
func allowedReadyAndLengths(ctx context.Context, q accessQuerier, access people.AccessState, ids []string) (map[string]bool, map[string]int64, error) {
	ready := make(map[string]bool, len(ids))
	lengths := make(map[string]int64, len(ids))
	if len(ids) == 0 || !access.AccountApproved || !access.Limited {
		return ready, lengths, nil
	}
	titles, readings, err := allowedReadings(ctx, q, access.ProfileID, ids)
	if err != nil {
		return nil, nil, err
	}
	if len(titles) == 0 {
		return ready, lengths, nil
	}
	rows, err := q.Query(ctx, `WITH copies AS (
			SELECT item_id, reading_id, added_at, id, state, reading_state, length_ms, tracks
			FROM checked_sources
			WHERE item_id = ANY($1::uuid[]) AND state IN ('present', 'held')
				AND (item_id, reading_id) IN (SELECT * FROM unnest($1::uuid[], $2::uuid[]))
		), listed AS (
			SELECT DISTINCT ON (item_id, reading_id) item_id, reading_id, added_at, id
			FROM copies
			ORDER BY item_id, reading_id, added_at, id
		), playable AS (
			SELECT DISTINCT ON (item_id, reading_id) item_id, reading_id, length_ms,
				COALESCE(tracks->'picture'->>'transfer' IN ('smpte2084', 'arib-std-b67')
					OR jsonb_typeof(tracks->'picture'->'dolbyVision') = 'object', false) AS hdr,
				COALESCE((tracks->'picture'->>'width')::bigint * (tracks->'picture'->>'height')::bigint, 0) AS pixels
			FROM copies
			WHERE state = 'present' AND reading_state = 'read'
			ORDER BY item_id, reading_id, added_at, id
		), started AS (
			SELECT DISTINCT ON (l.item_id) l.item_id, p.length_ms
			FROM listed l JOIN playable p USING (item_id, reading_id)
			WHERE p.length_ms IS NOT NULL
			ORDER BY l.item_id, p.hdr DESC, p.pixels DESC, l.added_at, l.id
		)
		SELECT item_id::text, bool_or(reading_state = 'read'),
			(SELECT s.length_ms FROM started s WHERE s.item_id = copies.item_id)
		FROM copies GROUP BY item_id`, titles, readings)
	if err != nil {
		return nil, nil, err
	}
	var id string
	var read bool
	var length *int64
	_, err = pgx.ForEachRow(rows, []any{&id, &read, &length}, func() error {
		if read {
			ready[id] = true
		}
		if length != nil {
			lengths[id] = *length
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return ready, lengths, nil
}

// AllowedVersionIDs reports the lower-case reading IDs of titleID that
// profileID may currently play. For an unrestricted profile on an approved
// account it returns nil, true (all versions allowed). For an unapproved
// account or a disallowed or missing title it returns nil, false.
func AllowedVersionIDs(ctx context.Context, q accessQuerier, profileID, titleID string) (map[string]bool, bool, error) {
	access, err := people.ProfileAccess(ctx, q, "", profileID)
	if err != nil {
		if errors.Is(err, people.NotSignedIn) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !access.AccountApproved {
		return nil, false, nil
	}
	if !access.Limited {
		return nil, true, nil
	}
	if !idShape.MatchString(titleID) {
		return nil, false, nil
	}
	var found title
	targets := []any{&found.id, &found.kind, &found.name, &found.label, &found.year, &found.season, &found.number, &found.last,
		&found.poster.Location, &found.poster.Key, &found.poster.Version}
	targets = append(targets, wideTargets(&found.wide)...)
	targets = append(targets, &found.parentID, &found.parentName, &found.parentSeason, &found.grandparentID, &found.grandparentName)
	err = q.QueryRow(ctx, titleSQL, titleID).Scan(targets...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if found.kind != "film" && found.kind != "episode" {
		return nil, false, nil
	}
	ok, err := titleAllowed(ctx, q, access, found, false)
	if err != nil || !ok {
		return nil, false, err
	}
	allowed, err := allowedReadingIDs(ctx, q, access.ProfileID, found)
	if err != nil {
		return nil, false, err
	}
	return allowed, true, nil
}

// filterVersionsForAccess filters versions for a limited profile on an approved
// film or episode. Unrestricted profiles on approved accounts keep all versions.
func filterVersionsForAccess(ctx context.Context, q accessQuerier, access people.AccessState, found title, versions []collection.Version) ([]collection.Version, error) {
	if !access.AccountApproved {
		return nil, nil
	}
	if !access.Limited || len(versions) == 0 {
		return versions, nil
	}
	allowed, err := allowedReadingIDs(ctx, q, access.ProfileID, found)
	if err != nil {
		return nil, err
	}
	out := make([]collection.Version, 0, len(versions))
	for _, v := range versions {
		if allowed[strings.ToLower(v.ID)] {
			out = append(out, v)
		}
	}
	return out, nil
}

// filterAllowedTitleIDs returns the subset of titleIDs (canonical listed films
// or episodes) that are currently allowed for access.
func filterAllowedTitleIDs(ctx context.Context, q accessQuerier, access people.AccessState, titleIDs []string) (map[string]bool, error) {
	result := make(map[string]bool, len(titleIDs))
	if len(titleIDs) == 0 || !access.AccountApproved {
		return result, nil
	}
	if !access.Limited {
		for _, id := range titleIDs {
			result[strings.ToLower(id)] = true
		}
		return result, nil
	}
	rows, err := q.Query(ctx, `SELECT t.id::text
		FROM items t
		LEFT JOIN items p ON p.id = t.parent_id
		LEFT JOIN items g ON g.id = p.parent_id
		WHERE t.id = ANY($1::uuid[])
			AND t.hidden_since IS NULL AND t.merged_into IS NULL
			AND p.hidden_since IS NULL AND g.hidden_since IS NULL
			AND (
				(t.kind = 'film' AND `+filmAllowedSQL("t.id", "$2")+`)
				OR (t.kind = 'episode' AND `+episodeAllowedSQL("t.id", "p.id", "COALESCE(p.season, 0)", "g.id", "$2")+`)
				OR (t.kind = 'show' AND `+showVisibleSQL("t.id", "$2")+`)
				OR (t.kind = 'season' AND `+seasonVisibleSQL("t.id", "COALESCE(t.season, 0)", "p.id", "$2")+`)
			)`, titleIDs, access.ProfileID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		result[strings.ToLower(id)] = true
	}
	return result, nil
}

// PlaybackTitleAllowed reports whether profileID may currently access and play
// (titleID, versionID). Used by Playback both when starting playback (under the
// transaction) and on every media link check/recheck.
func PlaybackTitleAllowed(ctx context.Context, pool *pgxpool.Pool, profileID, titleID, versionID string) (bool, error) {
	return PlaybackTitleAllowedIn(ctx, pool, profileID, titleID, versionID)
}

// PlaybackTitleAllowedTx is PlaybackTitleAllowed over a transaction.
func PlaybackTitleAllowedTx(ctx context.Context, tx pgx.Tx, profileID, titleID, versionID string) (bool, error) {
	return PlaybackTitleAllowedIn(ctx, tx, profileID, titleID, versionID)
}

// PlaybackTitleAllowedIn is PlaybackTitleAllowed over any pool or transaction.
func PlaybackTitleAllowedIn(ctx context.Context, q accessQuerier, profileID, titleID, versionID string) (bool, error) {
	access, err := people.ProfileAccess(ctx, q, "", profileID)
	if err != nil {
		if errors.Is(err, people.NotSignedIn) {
			return false, nil
		}
		return false, err
	}
	if !access.AccountApproved {
		return false, nil
	}
	if !access.Limited {
		return true, nil
	}
	if !idShape.MatchString(titleID) || !idShape.MatchString(versionID) {
		return false, nil
	}
	var found title
	targets := []any{&found.id, &found.kind, &found.name, &found.label, &found.year, &found.season, &found.number, &found.last,
		&found.poster.Location, &found.poster.Key, &found.poster.Version}
	targets = append(targets, wideTargets(&found.wide)...)
	targets = append(targets, &found.parentID, &found.parentName, &found.parentSeason, &found.grandparentID, &found.grandparentName)
	err = q.QueryRow(ctx, titleSQL, titleID).Scan(targets...)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if found.kind != "film" && found.kind != "episode" {
		return false, nil
	}
	ok, err := titleAllowed(ctx, q, access, found, false)
	if err != nil || !ok {
		return false, err
	}
	allowedVersions, err := allowedReadingIDs(ctx, q, access.ProfileID, found)
	if err != nil {
		return false, err
	}
	return allowedVersions[strings.ToLower(versionID)], nil
}

// isCanonicalTitleAllowed checks whether rawTitleID resolves to a listed
// canonical title allowed for access (for SetTitleWatched, RemoveFromContinueWatching,
// and AddCollectionItem).
func isCanonicalTitleAllowed(ctx context.Context, q accessQuerier, access people.AccessState, rawTitleID string, allowPartial bool) (bool, error) {
	if !access.AccountApproved {
		return false, nil
	}
	if !access.Limited {
		return true, nil
	}
	if !idShape.MatchString(rawTitleID) {
		return false, nil
	}
	var found title
	targets := []any{&found.id, &found.kind, &found.name, &found.label, &found.year, &found.season, &found.number, &found.last,
		&found.poster.Location, &found.poster.Key, &found.poster.Version}
	targets = append(targets, wideTargets(&found.wide)...)
	targets = append(targets, &found.parentID, &found.parentName, &found.parentSeason, &found.grandparentID, &found.grandparentName)
	err := q.QueryRow(ctx, titleSQL, rawTitleID).Scan(targets...)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return titleAllowed(ctx, q, access, found, allowPartial)
}

// --- Management endpoints (require unrestricted profile + fresh OIDC window when PIN enabled) ---

type reviewCursor struct {
	Order  int64  `json:"a"`
	Reason string `json:"r,omitempty"`
	ID     string `json:"i"`
}

func encodeReviewCursor(c reviewCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeReviewCursor(raw string) (reviewCursor, error) {
	if raw == "" {
		return reviewCursor{}, nil
	}
	if len(raw) > maxReviewCursor {
		return reviewCursor{}, ErrInvalid
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return reviewCursor{}, ErrInvalid
	}
	var c reviewCursor
	if err := json.Unmarshal(b, &c); err != nil || !idShape.MatchString(c.ID) {
		return reviewCursor{}, ErrInvalid
	}
	return c, nil
}

// ListApprovals lists explicit approval and/or block decisions for
// targetProfileID. Requires the household management gate.
func ListApprovals(ctx context.Context, pool *pgxpool.Pool, peopleService *people.Service, viewer people.Viewer, targetProfileID, decisionFilter, from string, limit int) (ApprovalPage, error) {
	if limit < 1 || limit > MaxLimit {
		return ApprovalPage{}, ErrInvalid
	}
	if decisionFilter != "" && decisionFilter != people.DecisionApprove && decisionFilter != people.DecisionBlock {
		return ApprovalPage{}, ErrInvalid
	}
	var start reviewCursor
	var err error
	if from != "" {
		start, err = decodeReviewCursor(from)
		if err != nil {
			return ApprovalPage{}, ErrInvalid
		}
	}
	var page ApprovalPage
	page.Entries = []ApprovalEntry{}
	err = peopleService.InManagementTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := peopleService.RequireTitleManagementTx(ctx, tx, viewer); err != nil {
			return err
		}
		profileID, _, err := people.ValidateTargetProfileTx(ctx, tx, viewer.AccountID, targetProfileID)
		if err != nil {
			return err
		}
		// Resolve approvals/blocks across merged_into chains to the surviving
		// canonical title (block wins over approve, deduplicated per canonical).
		args := []any{profileID}
		where := `t.hidden_since IS NULL AND p.hidden_since IS NULL AND g.hidden_since IS NULL`
		if decisionFilter != "" {
			args = append(args, decisionFilter)
			where += ` AND r.decision = $` + strconv.Itoa(len(args))
		}
		if from != "" {
			args = append(args, time.UnixMicro(start.Order), start.ID)
			where += ` AND (r.decided_at, t.id) <= ($` + strconv.Itoa(len(args)-1) + `::timestamptz, $` + strconv.Itoa(len(args)) + `::uuid)`
		}
		args = append(args, limit+1)
		query := `WITH RECURSIVE chain AS (
				SELECT i.id AS cur_id, i.merged_into, pta.decision, pta.decided_at
				FROM profile_title_approvals pta
				JOIN items i ON i.id = pta.title_id
				WHERE pta.profile_id = $1::uuid
				UNION ALL
				SELECT i.id AS cur_id, i.merged_into, c.decision, c.decided_at
				FROM chain c
				JOIN items i ON i.id = c.merged_into
			), resolved AS (
				SELECT cur_id AS title_id,
					CASE WHEN bool_or(decision = 'block') THEN 'block' ELSE 'approve' END AS decision,
					max(decided_at) AS decided_at
				FROM chain
				WHERE merged_into IS NULL
				GROUP BY cur_id
			)
			SELECT t.id::text, t.kind, t.name, NULLIF(t.label, ''), t.year,
				COALESCE(a.picture_location, ''), COALESCE(a.picture_key, ''), COALESCE(a.picture_version, ''),
				COALESCE(a.wide_location, ''), COALESCE(a.wide_key, ''), COALESCE(a.wide_version, ''),
				COALESCE(a.wide_width, 0), COALESCE(a.wide_height, 0), COALESCE(a.wide_lettering, false),
				r.decision, r.decided_at,
				COALESCE(CASE WHEN t.kind = 'season' THEN p.id WHEN t.kind = 'episode' THEN g.id END::text, ''),
				COALESCE(CASE WHEN t.kind = 'season' THEN p.name WHEN t.kind = 'episode' THEN g.name END, ''),
				CASE WHEN t.kind = 'season' THEN t.season WHEN t.kind = 'episode' THEN p.season END
			FROM resolved r
			JOIN items t ON t.id = r.title_id
			LEFT JOIN items p ON p.id = t.parent_id
			LEFT JOIN items g ON g.id = p.parent_id
			JOIN items a ON a.id = COALESCE(CASE WHEN t.kind = 'season' THEN p.id WHEN t.kind = 'episode' THEN g.id END, t.id)
			WHERE ` + where + `
			ORDER BY r.decided_at DESC, t.id DESC
			LIMIT $` + strconv.Itoa(len(args))
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		type rawRow struct {
			entry  ApprovalEntry
			poster collection.PictureFile
		}
		var fetched []rawRow
		var next rawRow
		targets := []any{
			&next.entry.TitleID, &next.entry.Kind, &next.entry.Name, &next.entry.Label, &next.entry.Year,
			&next.poster.Location, &next.poster.Key, &next.poster.Version,
		}
		targets = append(targets, wideTargets(&next.entry.Wide)...)
		targets = append(targets, &next.entry.Decision, &next.entry.DecidedAt, &next.entry.ShowID, &next.entry.ShowName, &next.entry.SeasonNumber)
		_, err = pgx.ForEachRow(rows, targets, func() error {
			if next.entry.SeasonNumber != nil {
				spec := *next.entry.SeasonNumber == 0
				next.entry.Specials = &spec
			}
			fetched = append(fetched, next)
			next = rawRow{}
			return nil
		})
		if err != nil {
			return err
		}
		if len(fetched) > limit {
			last := fetched[limit].entry
			page.Next = encodeReviewCursor(reviewCursor{Order: last.DecidedAt.UnixMicro(), ID: last.TitleID})
			fetched = fetched[:limit]
		}
		var owners []string
		for _, f := range fetched {
			owner := f.entry.TitleID
			if f.entry.ShowID != "" {
				owner = f.entry.ShowID
			}
			if f.entry.Kind == "film" || f.entry.Kind == "show" || f.entry.ShowID != "" {
				owners = append(owners, owner)
			}
		}
		sets, err := providerPictures(ctx, tx, owners)
		if err != nil {
			return err
		}
		for _, f := range fetched {
			owner := f.entry.TitleID
			if f.entry.ShowID != "" {
				owner = f.entry.ShowID
			}
			sets[owner].fill(&f.poster, &f.entry.Wide)
			f.entry.Poster = f.poster.Digest()
			page.Entries = append(page.Entries, f.entry)
		}
		return nil
	})
	if err != nil {
		return ApprovalPage{}, err
	}
	return page, nil
}

// ListUnreviewed returns the "not yet reviewed" view for targetProfileID:
// unreviewed films and shows, specials seasons under approved shows, merged
// titles needing re-review, and approved films/episodes with new unreviewed
// versions. Requires the household management gate.
func ListUnreviewed(ctx context.Context, pool *pgxpool.Pool, peopleService *people.Service, viewer people.Viewer, targetProfileID, kindFilter, from string, limit int) (UnreviewedPage, error) {
	if limit < 1 || limit > MaxLimit {
		return UnreviewedPage{}, ErrInvalid
	}
	if kindFilter != "" && kindFilter != "film" && kindFilter != "show" && kindFilter != "season" && kindFilter != "episode" {
		return UnreviewedPage{}, ErrInvalid
	}
	var start reviewCursor
	var err error
	if from != "" {
		start, err = decodeReviewCursor(from)
		if err != nil {
			return UnreviewedPage{}, ErrInvalid
		}
	}
	var page UnreviewedPage
	page.Entries = []UnreviewedEntry{}
	err = peopleService.InManagementTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := peopleService.RequireTitleManagementTx(ctx, tx, viewer); err != nil {
			return err
		}
		profileID, _, err := people.ValidateTargetProfileTx(ctx, tx, viewer.AccountID, targetProfileID)
		if err != nil {
			return err
		}
		// Build the union of unreviewed candidates for this profile.
		cte := `WITH candidates AS (
			-- 1. Unreviewed films and shows (no decision anywhere in merge group)
			SELECT t.id, t.kind, t.name, t.label, t.year, t.added_order,
				t.picture_location, t.picture_key, t.picture_version,
				t.wide_location, t.wide_key, t.wide_version, t.wide_width, t.wide_height, t.wide_lettering,
				'` + ReasonNewTitle + `'::text AS reason,
				0::integer AS unreviewed_versions,
				''::text AS show_id, ''::text AS show_name, NULL::integer AS season_number
			FROM items t
			WHERE t.kind IN ('film', 'show') AND t.hidden_since IS NULL AND t.merged_into IS NULL
				AND NOT ` + isBlockedSQL("t.id", "$1") + `
				AND NOT EXISTS (
					WITH RECURSIVE m AS (
						SELECT t.id AS id
						UNION
						SELECT mi.id FROM items mi JOIN m ON mi.merged_into = m.id
					)
					SELECT 1 FROM m
					JOIN profile_title_approvals pta ON pta.title_id = m.id
					WHERE pta.profile_id = $1::uuid
				)

			UNION ALL

			-- 2. Approved films and shows joined with an unapproved title
			SELECT t.id, t.kind, t.name, t.label, t.year, t.added_order,
				t.picture_location, t.picture_key, t.picture_version,
				t.wide_location, t.wide_key, t.wide_version, t.wide_width, t.wide_height, t.wide_lettering,
				'` + ReasonMergedTitle + `'::text AS reason,
				0::integer AS unreviewed_versions,
				''::text AS show_id, ''::text AS show_name, NULL::integer AS season_number
			FROM items t
			WHERE t.kind IN ('film', 'show') AND t.hidden_since IS NULL AND t.merged_into IS NULL
				AND NOT ` + isBlockedSQL("t.id", "$1") + `
				AND EXISTS (
					WITH RECURSIVE m AS (
						SELECT t.id AS id
						UNION
						SELECT mi.id FROM items mi JOIN m ON mi.merged_into = m.id
					)
					SELECT 1 FROM m
					JOIN profile_title_approvals pta ON pta.title_id = m.id
					WHERE pta.profile_id = $1::uuid AND pta.decision = 'approve'
				)
				AND NOT ` + isExplicitlyApprovedSQL("t.id", "$1") + `

			UNION ALL

			-- 3. Specials seasons (season 0) under approved shows awaiting separate approval
			SELECT s.id, s.kind, s.name, s.label, s.year, g.added_order,
				g.picture_location, g.picture_key, g.picture_version,
				g.wide_location, g.wide_key, g.wide_version, g.wide_width, g.wide_height, g.wide_lettering,
				'` + ReasonSpecials + `'::text AS reason,
				0::integer AS unreviewed_versions,
				g.id::text AS show_id, g.name AS show_name, s.season AS season_number
			FROM items s
			JOIN items g ON g.id = s.parent_id
			WHERE s.kind = 'season' AND s.season = 0 AND s.hidden_since IS NULL AND s.merged_into IS NULL
				AND g.kind = 'show' AND g.hidden_since IS NULL AND g.merged_into IS NULL
				AND NOT ` + isBlockedSQL("g.id", "$1") + `
				AND NOT ` + isBlockedSQL("s.id", "$1") + `
				AND ` + isExplicitlyApprovedSQL("g.id", "$1") + `
				AND NOT EXISTS (
					SELECT 1 FROM profile_title_approvals pta
					WHERE pta.profile_id = $1::uuid AND pta.title_id = s.id
				)

			UNION ALL

			-- 4. Approved films with unreviewed checked versions
			SELECT t.id, t.kind, t.name, t.label, t.year, t.added_order,
				t.picture_location, t.picture_key, t.picture_version,
				t.wide_location, t.wide_key, t.wide_version, t.wide_width, t.wide_height, t.wide_lettering,
				'` + ReasonNewVersion + `'::text AS reason,
				uv.cnt::integer AS unreviewed_versions,
				''::text AS show_id, ''::text AS show_name, NULL::integer AS season_number
			FROM items t
			CROSS JOIN LATERAL (
				WITH RECURSIVE m AS (
					SELECT t.id AS id
					UNION
					SELECT mi.id FROM items mi JOIN m ON mi.merged_into = m.id
				)
				SELECT count(DISTINCT c.reading_id) AS cnt
				FROM checked_sources c
				WHERE c.item_id = t.id AND c.state IN ('present', 'held') AND c.reading_state = 'read' AND c.reading_id IS NOT NULL
					AND NOT EXISTS (
						SELECT 1 FROM profile_approved_sources pas
						JOIN m ON m.id = pas.approval_title_id
						WHERE pas.profile_id = $1::uuid AND pas.source_id = c.id
					)
					AND NOT EXISTS (
						SELECT 1 FROM profile_approved_versions pav
						JOIN m ON m.id = pav.approval_title_id
						WHERE pav.profile_id = $1::uuid AND pav.reading_id = c.reading_id
					)
			) uv
			WHERE t.kind = 'film' AND t.hidden_since IS NULL AND t.merged_into IS NULL
				AND NOT ` + isBlockedSQL("t.id", "$1") + `
				AND ` + isExplicitlyApprovedSQL("t.id", "$1") + `
				AND uv.cnt > 0

			UNION ALL

			-- 5. Allowed episodes with unreviewed checked versions
			SELECT e.id, e.kind, e.name, e.label, e.year, g.added_order,
				g.picture_location, g.picture_key, g.picture_version,
				g.wide_location, g.wide_key, g.wide_version, g.wide_width, g.wide_height, g.wide_lettering,
				'` + ReasonNewVersion + `'::text AS reason,
				uv.cnt::integer AS unreviewed_versions,
				g.id::text AS show_id, g.name AS show_name, s.season AS season_number
			FROM items e
			JOIN items s ON s.id = e.parent_id AND s.kind = 'season' AND s.hidden_since IS NULL AND s.merged_into IS NULL
			JOIN items g ON g.id = s.parent_id AND g.kind = 'show' AND g.hidden_since IS NULL AND g.merged_into IS NULL
			CROSS JOIN LATERAL (
				WITH RECURSIVE ep_grants AS (
					SELECT gm.id FROM items gm WHERE gm.id = e.id AND ` + isExplicitlyApprovedSQL("e.id", "$1") + `
					UNION
					SELECT gm.id FROM items gm WHERE gm.id = s.id AND NOT ` + isExplicitlyApprovedSQL("e.id", "$1") + ` AND ` + isExplicitlyApprovedSQL("s.id", "$1") + `
					UNION
					SELECT gm.id FROM items gm WHERE gm.id = g.id AND NOT ` + isExplicitlyApprovedSQL("e.id", "$1") + ` AND s.season > 0 AND ` + isExplicitlyApprovedSQL("g.id", "$1") + `
				), all_grants AS (
					SELECT id FROM ep_grants
					UNION
					SELECT mi.id FROM items mi JOIN all_grants ag ON mi.merged_into = ag.id
				), ep_copies AS (
					SELECT c.id, c.reading_id, c.added_at,
						(EXISTS (
							SELECT 1 FROM profile_approved_sources pas
							JOIN all_grants ag ON ag.id = pas.approval_title_id
							WHERE pas.profile_id = $1::uuid AND pas.source_id = c.id
						) OR EXISTS (
							SELECT 1 FROM profile_approved_versions pav
							JOIN all_grants ag ON ag.id = pav.approval_title_id
							WHERE pav.profile_id = $1::uuid AND pav.reading_id = c.reading_id
						)) AS matched
					FROM checked_sources c
					WHERE c.item_id = e.id AND c.state IN ('present', 'held') AND c.reading_state = 'read' AND c.reading_id IS NOT NULL
				), ep_earliest AS (
					SELECT reading_id FROM ep_copies ORDER BY added_at, id LIMIT 1
				)
				SELECT count(DISTINCT ec.reading_id) AS cnt
				FROM ep_copies ec
				WHERE NOT ec.matched
					AND (
						` + isExplicitlyApprovedSQL("e.id", "$1") + `
						OR EXISTS (SELECT 1 FROM ep_copies m WHERE m.matched)
						OR NOT COALESCE((SELECT min(ms.added_at) FROM media_sources ms WHERE ms.item_id = e.id) >
							(SELECT max(pta.decided_at) FROM profile_title_approvals pta JOIN all_grants ag ON ag.id = pta.title_id
								WHERE pta.profile_id = $1::uuid AND pta.decision = 'approve'), false)
						OR ec.reading_id NOT IN (SELECT reading_id FROM ep_earliest)
					)
			) uv
			WHERE e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
				AND ` + episodeAllowedSQL("e.id", "s.id", "COALESCE(s.season, 0)", "g.id", "$1") + `
				AND uv.cnt > 0
		)`
		args := []any{profileID}
		where := `true`
		if kindFilter != "" {
			args = append(args, kindFilter)
			where += ` AND kind = $` + strconv.Itoa(len(args))
		}
		if from != "" {
			args = append(args, start.Order, start.Reason, start.ID)
			pOrder := strconv.Itoa(len(args) - 2)
			pReason := strconv.Itoa(len(args) - 1)
			pID := strconv.Itoa(len(args))
			where += ` AND (added_order < $` + pOrder + `::bigint OR (added_order = $` + pOrder + `::bigint AND (reason, id::text) >= ($` + pReason + `::text, $` + pID + `::text)))`
		}
		args = append(args, limit+1)
		query := cte + ` SELECT id::text, kind, name, NULLIF(label, ''), year, added_order,
				COALESCE(picture_location, ''), COALESCE(picture_key, ''), COALESCE(picture_version, ''),
				COALESCE(wide_location, ''), COALESCE(wide_key, ''), COALESCE(wide_version, ''),
				COALESCE(wide_width, 0), COALESCE(wide_height, 0), COALESCE(wide_lettering, false),
				reason, unreviewed_versions, show_id, show_name, season_number
			FROM candidates
			WHERE ` + where + `
			ORDER BY added_order DESC, reason ASC, id::text ASC
			LIMIT $` + strconv.Itoa(len(args))
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		type rawRow struct {
			entry  UnreviewedEntry
			order  int64
			poster collection.PictureFile
		}
		var fetched []rawRow
		var next rawRow
		targets := []any{
			&next.entry.TitleID, &next.entry.Kind, &next.entry.Name, &next.entry.Label, &next.entry.Year, &next.order,
			&next.poster.Location, &next.poster.Key, &next.poster.Version,
		}
		targets = append(targets, wideTargets(&next.entry.Wide)...)
		targets = append(targets, &next.entry.Reason, &next.entry.UnreviewedVersionCount, &next.entry.ShowID, &next.entry.ShowName, &next.entry.SeasonNumber)
		_, err = pgx.ForEachRow(rows, targets, func() error {
			if next.entry.SeasonNumber != nil {
				spec := *next.entry.SeasonNumber == 0
				next.entry.Specials = &spec
			}
			fetched = append(fetched, next)
			next = rawRow{}
			return nil
		})
		if err != nil {
			return err
		}
		if len(fetched) > limit {
			last := fetched[limit]
			page.Next = encodeReviewCursor(reviewCursor{Order: last.order, Reason: last.entry.Reason, ID: last.entry.TitleID})
			fetched = fetched[:limit]
		}
		var owners []string
		for _, f := range fetched {
			owner := f.entry.TitleID
			if f.entry.ShowID != "" {
				owner = f.entry.ShowID
			}
			if f.entry.Kind == "film" || f.entry.Kind == "show" || f.entry.ShowID != "" {
				owners = append(owners, owner)
			}
		}
		sets, err := providerPictures(ctx, tx, owners)
		if err != nil {
			return err
		}
		for _, f := range fetched {
			owner := f.entry.TitleID
			if f.entry.ShowID != "" {
				owner = f.entry.ShowID
			}
			sets[owner].fill(&f.poster, &f.entry.Wide)
			f.entry.Poster = f.poster.Digest()
			page.Entries = append(page.Entries, f.entry)
		}
		return nil
	})
	if err != nil {
		return UnreviewedPage{}, err
	}
	return page, nil
}

// snapshotSourcesAndVersions collects all current checked source IDs and
// reading IDs covered by approving a canonical title (film, episode, season, or
// show's regular episodes).
func snapshotSourcesAndVersions(ctx context.Context, tx pgx.Tx, kind, canonicalID string) (sourceIDs, versionIDs []string, err error) {
	var query string
	switch kind {
	case "film", "episode":
		query = `SELECT c.id::text, COALESCE(c.reading_id::text, '')
			FROM checked_sources c
			WHERE c.item_id = $1::uuid AND c.state IN ('present', 'held')`
	case "season":
		query = `SELECT c.id::text, COALESCE(c.reading_id::text, '')
			FROM items e
			JOIN checked_sources c ON c.item_id = e.id AND c.state IN ('present', 'held')
			WHERE e.parent_id = $1::uuid AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL`
	case "show":
		query = `SELECT c.id::text, COALESCE(c.reading_id::text, '')
			FROM items s
			JOIN items e ON e.parent_id = s.id AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
			JOIN checked_sources c ON c.item_id = e.id AND c.state IN ('present', 'held')
			WHERE s.parent_id = $1::uuid AND s.kind = 'season' AND s.season > 0 AND s.hidden_since IS NULL AND s.merged_into IS NULL`
	default:
		return nil, nil, nil
	}
	rows, err := tx.Query(ctx, query, canonicalID)
	if err != nil {
		return nil, nil, err
	}
	seenSources := map[string]struct{}{}
	seenVersions := map[string]struct{}{}
	var sourceID, readingID string
	_, err = pgx.ForEachRow(rows, []any{&sourceID, &readingID}, func() error {
		if _, dup := seenSources[sourceID]; !dup {
			seenSources[sourceID] = struct{}{}
			sourceIDs = append(sourceIDs, sourceID)
		}
		if readingID != "" {
			if _, dup := seenVersions[readingID]; !dup {
				seenVersions[readingID] = struct{}{}
				versionIDs = append(versionIDs, readingID)
			}
		}
		return nil
	})
	return sourceIDs, versionIDs, err
}

// SetApprovals approves or blocks one or more listed titles (multi-select) for
// targetProfileID inside a single transaction under the household management
// gate.
func SetApprovals(ctx context.Context, pool *pgxpool.Pool, peopleService *people.Service, viewer people.Viewer, targetProfileID string, rawTitleIDs []string, decision string) (ApprovalWriteResult, error) {
	if decision != people.DecisionApprove && decision != people.DecisionBlock {
		return ApprovalWriteResult{}, ErrInvalid
	}
	if len(rawTitleIDs) == 0 || len(rawTitleIDs) > MaxApprovalBatch {
		return ApprovalWriteResult{}, ErrInvalid
	}
	ids, ok := normalizeTitleIDs(rawTitleIDs)
	if !ok {
		return ApprovalWriteResult{}, ErrInvalid
	}
	var result ApprovalWriteResult
	result.Decision = decision
	err := peopleService.InManagementTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := peopleService.RequireTitleManagementTx(ctx, tx, viewer); err != nil {
			return err
		}
		profileID, limited, err := people.ValidateTargetProfileTx(ctx, tx, viewer.AccountID, targetProfileID)
		if err != nil {
			return err
		}
		result.ProfileID = profileID
		result.Limited = limited
		seenCanonical := map[string]struct{}{}
		type parentSnapshot struct {
			approvalTitleID string
			sourceIDs       []string
			versionIDs      []string
		}
		var writes []people.ApprovalWrite
		var snapshots []parentSnapshot
		for _, rawID := range ids {
			var canonicalID, kind string
			err := tx.QueryRow(ctx, `WITH RECURSIVE joined AS (
					SELECT id, merged_into FROM items WHERE id = $1::uuid
					UNION
					SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
				)
				SELECT t.id::text, t.kind
				FROM joined j JOIN items t ON t.id = j.id
				LEFT JOIN items p ON p.id = t.parent_id
				LEFT JOIN items g ON g.id = p.parent_id
				WHERE j.merged_into IS NULL AND t.hidden_since IS NULL AND p.hidden_since IS NULL AND g.hidden_since IS NULL`,
				rawID).Scan(&canonicalID, &kind)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if _, dup := seenCanonical[canonicalID]; dup {
				continue
			}
			seenCanonical[canonicalID] = struct{}{}
			if decision == people.DecisionApprove && kind == "episode" {
				// Approving a new version of an episode already covered by an
				// approved show or season snapshots onto that covering approval
				// so revoking the show or season still revokes the episode.
				var coveringID string
				var epExplicit, epBlocked bool
				var seasonID, showID string
				var seasonNum int
				var seasonApproved, seasonBlocked, showApproved, showBlocked bool
				err := tx.QueryRow(ctx, `SELECT `+isExplicitlyApprovedSQL("e.id", "$2")+`, `+isBlockedSQL("e.id", "$2")+`,
						COALESCE(s.id::text, ''), COALESCE(s.season, 0),
						COALESCE(`+isExplicitlyApprovedSQL("s.id", "$2")+`, false),
						COALESCE(`+isBlockedSQL("s.id", "$2")+`, false),
						COALESCE(g.id::text, ''),
						COALESCE(`+isExplicitlyApprovedSQL("g.id", "$2")+`, false),
						COALESCE(`+isBlockedSQL("g.id", "$2")+`, false)
					FROM items e
					LEFT JOIN items s ON s.id = e.parent_id
					LEFT JOIN items g ON g.id = s.parent_id
					WHERE e.id = $1::uuid`, canonicalID, profileID).Scan(
					&epExplicit, &epBlocked, &seasonID, &seasonNum,
					&seasonApproved, &seasonBlocked, &showID, &showApproved, &showBlocked)
				if err != nil {
					return err
				}
				if !epExplicit && !epBlocked && !seasonBlocked && !showBlocked {
					if seasonApproved {
						coveringID = seasonID
					} else if seasonNum > 0 && showApproved {
						coveringID = showID
					}
				}
				if coveringID != "" {
					sourceIDs, versionIDs, err := snapshotSourcesAndVersions(ctx, tx, kind, canonicalID)
					if err != nil {
						return err
					}
					snapshots = append(snapshots, parentSnapshot{
						approvalTitleID: coveringID,
						sourceIDs:       sourceIDs,
						versionIDs:      versionIDs,
					})
					continue
				}
			}
			members, err := mergeGroupIDs(ctx, tx, canonicalID)
			if err != nil {
				return err
			}
			w := people.ApprovalWrite{
				TitleID:   canonicalID,
				MemberIDs: members,
				Decision:  decision,
			}
			if decision == people.DecisionApprove {
				sourceIDs, versionIDs, err := snapshotSourcesAndVersions(ctx, tx, kind, canonicalID)
				if err != nil {
					return err
				}
				w.SourceIDs = sourceIDs
				w.VersionIDs = versionIDs
			}
			writes = append(writes, w)
		}
		if err := people.WriteApprovalsTx(ctx, tx, profileID, writes); err != nil {
			return err
		}
		for _, s := range snapshots {
			if err := people.AppendApprovalSnapshotsTx(ctx, tx, profileID, s.approvalTitleID, s.sourceIDs, s.versionIDs); err != nil {
				return err
			}
		}
		result.Updated = len(writes) + len(snapshots)
		return nil
	})
	if err != nil {
		return ApprovalWriteResult{}, err
	}
	return result, nil
}

// RevokeApprovals removes explicit approval or block rows for one or more
// titles (and their merge-group aliases) for targetProfileID inside a single
// transaction under the household management gate. Removing an id that has no
// row succeeds idempotently.
func RevokeApprovals(ctx context.Context, pool *pgxpool.Pool, peopleService *people.Service, viewer people.Viewer, targetProfileID string, rawTitleIDs []string) (ApprovalRevokeResult, error) {
	if len(rawTitleIDs) == 0 || len(rawTitleIDs) > MaxApprovalBatch {
		return ApprovalRevokeResult{}, ErrInvalid
	}
	ids, ok := normalizeTitleIDs(rawTitleIDs)
	if !ok {
		return ApprovalRevokeResult{}, ErrInvalid
	}
	var result ApprovalRevokeResult
	err := peopleService.InManagementTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := peopleService.RequireTitleManagementTx(ctx, tx, viewer); err != nil {
			return err
		}
		profileID, limited, err := people.ValidateTargetProfileTx(ctx, tx, viewer.AccountID, targetProfileID)
		if err != nil {
			return err
		}
		result.ProfileID = profileID
		result.Limited = limited
		allIDs := make([]string, 0, len(ids))
		seen := map[string]struct{}{}
		for _, rawID := range ids {
			canonical, err := resolveAnyTitle(ctx, tx, rawID)
			if errors.Is(err, pgx.ErrNoRows) {
				if _, dup := seen[rawID]; !dup {
					seen[rawID] = struct{}{}
					allIDs = append(allIDs, rawID)
				}
				continue
			}
			if err != nil {
				return err
			}
			members, err := mergeGroupIDs(ctx, tx, canonical)
			if err != nil {
				return err
			}
			for _, m := range members {
				if _, dup := seen[m]; !dup {
					seen[m] = struct{}{}
					allIDs = append(allIDs, m)
				}
			}
		}
		removed, err := people.DeleteApprovalsTx(ctx, tx, profileID, allIDs)
		if err != nil {
			return err
		}
		result.Removed = removed
		return nil
	})
	if err != nil {
		return ApprovalRevokeResult{}, err
	}
	return result, nil
}
