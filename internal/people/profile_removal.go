package people

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// storedPeopleFactor bounds the people an account keeps, removed ones included,
// to this many times what it may list. Removing a person frees a place in the
// list, never a stored row: only the operator's purge does that.
const storedPeopleFactor = 4

// actingProfileSQL is the person a device acts as: the one it chose, or when
// that person was removed, the account's earliest remaining limited person when
// PIN protection is enabled (or earliest remaining person otherwise). Every
// query embedding it joins accounts.
const actingProfileSQL = `COALESCE(
	(SELECT o.id FROM profiles o WHERE o.id = devices.profile_id AND o.hidden_at IS NULL),
	(SELECT e.id FROM profiles e WHERE e.account_id = devices.account_id AND e.hidden_at IS NULL
		ORDER BY (e.limited AND accounts.pin_hash IS NOT NULL) DESC, e.created_at, e.id LIMIT 1),
	devices.profile_id)`

// listed is the people an account shows its devices: those not removed.
func listed(profiles []Profile) []Profile {
	return slices.DeleteFunc(slices.Clone(profiles), func(profile Profile) bool { return profile.Removed })
}

// fallbackProfile chooses which remaining profile devices move to when a
// profile is removed or purged: when PIN protection is enabled, prefer the
// earliest remaining limited profile so fallback never lands on a protected
// profile without the PIN; otherwise use the earliest remaining profile.
func fallbackProfile(remaining []Profile, pinEnabled bool) Profile {
	if pinEnabled {
		for _, profile := range remaining {
			if profile.Limited {
				return profile
			}
		}
	}
	return remaining[0]
}

// RemoveProfile takes one of the viewer's account's people off the account. They
// leave every list and picker, and what they kept (history, language choices,
// track picks, places and their name) stays until the operator purges them.
// Devices acting as them move to the fallback remaining person. An id that is
// malformed, unknown, another account's or already removed is refused alike, and
// the last person of an account cannot be removed.
func (service *Service) RemoveProfile(ctx context.Context, viewer Viewer, profileID string) error {
	if !idShape.MatchString(profileID) {
		return NotAllowed
	}
	var movedDevices []string
	var endPlaybacks bool
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		// The account is held before the people are counted, so removals that
		// run together cannot each leave the other as the one remaining.
		pinEnabled, err := service.requireManagement(ctx, tx, viewer, false)
		if err != nil {
			return err
		}
		profiles, _, err := lockedProfiles(ctx, tx, viewer)
		if err != nil {
			return err
		}
		people := listed(profiles)
		at := slices.IndexFunc(people, func(profile Profile) bool { return strings.EqualFold(profile.ID, profileID) })
		if at < 0 {
			return NotAllowed
		}
		if len(people) == 1 {
			return LastPerson
		}
		removed := people[at]
		people = slices.Delete(people, at, at+1)
		// Never remove the last unrestricted profile, or management and operator
		// powers would become permanently unreachable.
		if !removed.Limited && !slices.ContainsFunc(people, func(p Profile) bool { return !p.Limited }) {
			return NotAllowed
		}
		fallback := fallbackProfile(people, pinEnabled)
		requirePin := pinEnabled && !fallback.Limited
		endPlaybacks = requirePin || (!removed.Limited && fallback.Limited)
		if _, err := tx.Exec(ctx, `UPDATE profiles SET hidden_at = now() WHERE id = $1::uuid`, removed.ID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE devices
			SET profile_id = $3::uuid,
				management_until = NULL,
				pin_required = CASE WHEN $4 THEN true ELSE pin_required END
			WHERE account_id = $1::uuid AND profile_id = $2::uuid
			RETURNING id::text`,
			viewer.AccountID, removed.ID, fallback.ID, requirePin)
		if err != nil {
			return err
		}
		movedDevices, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return err
	}
	if endPlaybacks {
		for _, deviceID := range movedDevices {
			service.endDevicePlaybacks(ctx, deviceID, accessChangedReason)
		}
	}
	return nil
}
