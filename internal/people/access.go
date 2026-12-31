package people

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// DecisionApprove grants a title, show, season, or episode to a limited profile.
	DecisionApprove = "approve"
	// DecisionBlock explicitly denies a title, show, season, or episode to a
	// limited profile and always wins over any approval.
	DecisionBlock = "block"
)

// AccessState is the account- and profile-level access decision context read
// from shared storage for one request. It holds no title facts.
type AccessState struct {
	AccountID       string
	ProfileID       string
	AccountApproved bool
	Limited         bool
}

// ApprovalWrite is one opaque title approval or block write performed by People
// on behalf of management. People never queries title tables; callers resolve
// title, version, and source IDs first.
type ApprovalWrite struct {
	TitleID    string
	MemberIDs  []string
	Decision   string
	VersionIDs []string
	SourceIDs  []string
	DecidedAt  time.Time
}

// InManagementTx runs work inside a database transaction after locking the
// viewer's account and enforcing the household management gate: limited
// profiles are refused limited-profile, pin_required devices are refused
// pin-required, and when PIN protection is enabled a fresh Web OIDC management
// period is required (management-required).
func (service *Service) InManagementTx(ctx context.Context, work func(context.Context, pgx.Tx) error) error {
	return inTransaction(ctx, service.pool, work)
}

// RequireManagementTx checks the household management gate inside tx while
// locking viewer's account.
func (service *Service) RequireManagementTx(ctx context.Context, tx pgx.Tx, viewer Viewer) (pinEnabled bool, err error) {
	return service.requireManagement(ctx, tx, viewer, false)
}

// RequireTitleManagementTx checks the household management gate inside tx and
// additionally requires accounts.approved so unapproved accounts under
// newAccountsSeeNothing cannot enumerate or probe catalog titles.
func (service *Service) RequireTitleManagementTx(ctx context.Context, tx pgx.Tx, viewer Viewer) (pinEnabled bool, err error) {
	pinEnabled, err = service.requireManagement(ctx, tx, viewer, false)
	if err != nil {
		return pinEnabled, err
	}
	var approved bool
	if err := tx.QueryRow(ctx, `SELECT approved FROM accounts WHERE id = $1::uuid`, viewer.AccountID).Scan(&approved); err != nil {
		return pinEnabled, err
	}
	if !approved {
		return pinEnabled, NotAllowed
	}
	return pinEnabled, nil
}

// ValidateTargetProfileTx checks that profileID names a listed (non-removed)
// profile belonging to accountID and returns its canonical ID and whether it is
// limited. Any unknown, malformed, removed, or other account's ID returns
// NotAllowed.
func ValidateTargetProfileTx(ctx context.Context, tx pgx.Tx, accountID, profileID string) (id string, limited bool, err error) {
	if !idShape.MatchString(profileID) {
		return "", false, NotAllowed
	}
	err = tx.QueryRow(ctx, `SELECT id::text, limited FROM profiles
		WHERE id = $1::uuid AND account_id = $2::uuid AND hidden_at IS NULL`,
		profileID, accountID).Scan(&id, &limited)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, NotAllowed
	}
	return id, limited, err
}

// RowQuerier is implemented by *pgxpool.Pool and pgx.Tx.
type RowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// ActingAccess resolves the signed-in device's current acting profile together
// with the account's approval state and the profile's limited flag. Returns
// NotSignedIn if the device or account is no longer signed in.
func ActingAccess(ctx context.Context, q RowQuerier, deviceID string) (AccessState, error) {
	if !idShape.MatchString(deviceID) {
		return AccessState{}, NotSignedIn
	}
	var state AccessState
	err := q.QueryRow(ctx, `SELECT accounts.id::text, profiles.id::text, accounts.approved, profiles.limited
		FROM devices
		JOIN accounts ON `+signedInPredicate+`
		JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
		WHERE devices.id = $1::uuid`, deviceID).Scan(&state.AccountID, &state.ProfileID, &state.AccountApproved, &state.Limited)
	if errors.Is(err, pgx.ErrNoRows) {
		return AccessState{}, NotSignedIn
	}
	return state, err
}

// ProfileAccess resolves account approval and profile limitedness for an
// explicit profile ID (optionally scoped to accountID when non-empty).
func ProfileAccess(ctx context.Context, q RowQuerier, accountID, profileID string) (AccessState, error) {
	if !idShape.MatchString(profileID) {
		return AccessState{}, NotSignedIn
	}
	var state AccessState
	var err error
	if accountID != "" {
		if !idShape.MatchString(accountID) {
			return AccessState{}, NotSignedIn
		}
		err = q.QueryRow(ctx, `SELECT accounts.id::text, profiles.id::text, accounts.approved, profiles.limited
			FROM profiles
			JOIN accounts ON accounts.id = profiles.account_id
			WHERE profiles.id = $1::uuid AND accounts.id = $2::uuid`,
			profileID, accountID).Scan(&state.AccountID, &state.ProfileID, &state.AccountApproved, &state.Limited)
	} else {
		err = q.QueryRow(ctx, `SELECT accounts.id::text, profiles.id::text, accounts.approved, profiles.limited
			FROM profiles
			JOIN accounts ON accounts.id = profiles.account_id
			WHERE profiles.id = $1::uuid`,
			profileID).Scan(&state.AccountID, &state.ProfileID, &state.AccountApproved, &state.Limited)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return AccessState{}, NotSignedIn
	}
	return state, err
}

// WriteApprovalsTx applies approval or block decisions for profileID inside tx.
// For approvals, all member IDs of each title's merge group receive an approve
// row and the caller-supplied version/source snapshots are stored against the
// canonical title ID. For blocks, any previous approval (and its cascaded
// snapshots) on member IDs is removed and a block row is stored on the canonical
// title ID.
func WriteApprovalsTx(ctx context.Context, tx pgx.Tx, profileID string, writes []ApprovalWrite) error {
	for _, w := range writes {
		if w.Decision != DecisionApprove && w.Decision != DecisionBlock {
			return NotAllowed
		}
		if w.Decision == DecisionBlock {
			for _, memberID := range w.MemberIDs {
				if _, err := tx.Exec(ctx, `DELETE FROM profile_title_approvals
					WHERE profile_id = $1::uuid AND title_id = $2::uuid AND decision = 'approve'`,
					profileID, memberID); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO profile_title_approvals (profile_id, title_id, decision, decided_at)
				VALUES ($1::uuid, $2::uuid, 'block', clock_timestamp())
				ON CONFLICT (profile_id, title_id) DO UPDATE SET decision = 'block', decided_at = EXCLUDED.decided_at`,
				profileID, w.TitleID); err != nil {
				return err
			}
			continue
		}
		// Approval: upsert 'approve' across the entire merge group so a joined
		// title becomes granted cleanly when reviewed.
		ids := w.MemberIDs
		if len(ids) == 0 {
			ids = []string{w.TitleID}
		}
		for _, memberID := range ids {
			if _, err := tx.Exec(ctx, `INSERT INTO profile_title_approvals (profile_id, title_id, decision, decided_at)
				VALUES ($1::uuid, $2::uuid, 'approve', clock_timestamp())
				ON CONFLICT (profile_id, title_id) DO UPDATE SET decision = 'approve', decided_at = EXCLUDED.decided_at`,
				profileID, memberID); err != nil {
				return err
			}
		}
		canonical := strings.ToLower(w.TitleID)
		if len(w.VersionIDs) > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO profile_approved_versions (profile_id, approval_title_id, reading_id)
				SELECT $1::uuid, $2::uuid, v::uuid FROM unnest($3::text[]) AS v
				ON CONFLICT DO NOTHING`, profileID, canonical, w.VersionIDs); err != nil {
				return err
			}
		}
		if len(w.SourceIDs) > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO profile_approved_sources (profile_id, approval_title_id, source_id)
				SELECT $1::uuid, $2::uuid, s::uuid FROM unnest($3::text[]) AS s
				ON CONFLICT DO NOTHING`, profileID, canonical, w.SourceIDs); err != nil {
				return err
			}
		}
	}
	return nil
}

// AppendApprovalSnapshotsTx adds version and source snapshots onto an existing
// approval row (for example, when approving a new version of an episode that is
// already covered by an approved show or season) without creating a standalone
// child approval row.
func AppendApprovalSnapshotsTx(ctx context.Context, tx pgx.Tx, profileID, approvalTitleID string, sourceIDs, versionIDs []string) error {
	canonical := strings.ToLower(approvalTitleID)
	if len(versionIDs) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO profile_approved_versions (profile_id, approval_title_id, reading_id)
			SELECT $1::uuid, $2::uuid, v::uuid FROM unnest($3::text[]) AS v
			ON CONFLICT DO NOTHING`, profileID, canonical, versionIDs); err != nil {
			return err
		}
	}
	if len(sourceIDs) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO profile_approved_sources (profile_id, approval_title_id, source_id)
			SELECT $1::uuid, $2::uuid, s::uuid FROM unnest($3::text[]) AS s
			ON CONFLICT DO NOTHING`, profileID, canonical, sourceIDs); err != nil {
			return err
		}
	}
	return nil
}

// DeleteApprovalsTx removes explicit approval or block rows for the given title
// IDs (and any cascaded version/source snapshots) for profileID inside tx. It
// returns the number of rows removed.
func DeleteApprovalsTx(ctx context.Context, tx pgx.Tx, profileID string, titleIDs []string) (int64, error) {
	if len(titleIDs) == 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `DELETE FROM profile_title_approvals
		WHERE profile_id = $1::uuid AND title_id = ANY($2::uuid[])`,
		profileID, titleIDs)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
