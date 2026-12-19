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
// that person was removed, the account's earliest remaining one. A removal
// moves its devices itself; this keeps any device still pointing at a removed
// person acting as someone the account lists, whatever wrote the row. It is
// the device's own row if the account lists no one at all, which an account
// never does.
const actingProfileSQL = `COALESCE(
	(SELECT own.id FROM profiles AS own WHERE own.id = devices.profile_id AND own.hidden_at IS NULL),
	(SELECT earliest.id FROM profiles AS earliest WHERE earliest.account_id = devices.account_id AND earliest.hidden_at IS NULL
		ORDER BY earliest.created_at, earliest.id LIMIT 1),
	devices.profile_id)`

// listed is the people an account shows its devices: those not removed.
func listed(profiles []Profile) []Profile {
	return slices.DeleteFunc(slices.Clone(profiles), func(profile Profile) bool { return profile.Removed })
}

// RemoveProfile takes one of the viewer's account's people off the account. They
// leave every list and picker, and what they kept (history, language choices,
// track picks, places and their name) stays until the operator purges them.
// Devices acting as them move to the earliest person left. An id that is
// malformed, unknown, another account's or already removed is refused alike, and
// the last person of an account cannot be removed.
func (service *Service) RemoveProfile(ctx context.Context, viewer Viewer, profileID string) error {
	if !idShape.MatchString(profileID) {
		return NotAllowed
	}
	return inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		// The account is held before the people are counted, so removals that
		// run together cannot each leave the other as the one remaining.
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
		if _, err := tx.Exec(ctx, `UPDATE profiles SET hidden_at = now() WHERE id = $1::uuid`, removed.ID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE devices SET profile_id = $3::uuid WHERE account_id = $1::uuid AND profile_id = $2::uuid`,
			viewer.AccountID, removed.ID, people[0].ID)
		return err
	})
}
