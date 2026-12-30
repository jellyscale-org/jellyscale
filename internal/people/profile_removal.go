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
// that person was removed, the account's earliest remaining limited person (or
// earliest remaining person if none is limited). A removal moves its devices
// itself; this keeps any device still pointing at a removed person acting as
// someone the account lists, without silently landing on a protected profile.
// It is the device's own row if the account lists no one at all, which an
// account never does.
const actingProfileSQL = `COALESCE(
	(SELECT own.id FROM profiles AS own WHERE own.id = devices.profile_id AND own.hidden_at IS NULL),
	(SELECT earliest.id FROM profiles AS earliest WHERE earliest.account_id = devices.account_id AND earliest.hidden_at IS NULL
		ORDER BY earliest.limited DESC, earliest.created_at, earliest.id LIMIT 1),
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
	var requirePin bool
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
		fallback := fallbackProfile(people, pinEnabled)
		requirePin = pinEnabled && !fallback.Limited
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
	if requirePin {
		for _, deviceID := range movedDevices {
			service.endDevicePlaybacks(ctx, deviceID, accessChangedReason)
		}
	}
	return nil
}
