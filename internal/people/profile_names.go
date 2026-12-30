package people

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// defaultProfileLimit is how many people one account may have until the
// operator sets another number.
const defaultProfileLimit = 10

// profileLimit is how many people one account may have: the operator's number, or
// the default when none is set. A number below 1 counts as none, so a caller that
// passes one directly cannot shut every account's additions.
func (settings Settings) profileLimit() int {
	if settings.ProfileLimit < 1 {
		return defaultProfileLimit
	}
	return settings.ProfileLimit
}

// profileName is a person's name as it is kept: cleaned like any account text.
// A name that is nothing once cleaned is refused.
func profileName(value string) (string, bool) {
	name := cleanAccountText(value, maxAccountNameRunes)
	return name, name != ""
}

// CreateProfile adds a person to the viewer's account. New profiles start
// limited when household PIN protection is enabled, and unrestricted when no
// PIN is set. The viewer's device stays on the profile it is signed in as:
// choosing the new one is SelectProfile's step.
func (service *Service) CreateProfile(ctx context.Context, viewer Viewer, name string) (Profile, error) {
	name, ok := profileName(name)
	if !ok {
		return Profile{}, NameNotValid
	}
	added := Profile{Name: name}
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		pinEnabled, err := service.requireManagement(ctx, tx, viewer, false)
		if err != nil {
			return err
		}
		profiles, _, err := lockedProfiles(ctx, tx, viewer)
		if err != nil {
			return err
		}
		// A full account refuses every name alike, so what a name is answered
		// never depends on who else the account holds. The limit counts the
		// people the account lists; the ceiling counts those removed too, by
		// dividing what is kept so that a very large limit cannot overflow it.
		limit := service.settings.profileLimit()
		if len(listed(profiles)) >= limit || len(profiles)/storedPeopleFactor >= limit {
			return TooManyPeople
		}
		// A removed person keeps their name until they are purged.
		if nameTaken(profiles, "", name) {
			return NameTaken
		}
		added.Limited = pinEnabled
		return tx.QueryRow(ctx, `INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, $2, $3) RETURNING id::text`,
			viewer.AccountID, name, pinEnabled).Scan(&added.ID)
	})
	if err != nil {
		return Profile{}, err
	}
	return added, nil
}

// RenameProfile gives one of the viewer's account's people a new name. An id
// that is malformed, unknown or another account's is refused alike, so the
// answer never tells whether a profile exists elsewhere. A full account renames
// as freely as any other: the limit is for additions.
func (service *Service) RenameProfile(ctx context.Context, viewer Viewer, profileID, name string) (Profile, error) {
	name, ok := profileName(name)
	if !ok {
		return Profile{}, NameNotValid
	}
	if !idShape.MatchString(profileID) {
		return Profile{}, NotAllowed
	}
	var renamed Profile
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		pinEnabled, err := service.requireManagement(ctx, tx, viewer, false)
		if err != nil {
			return err
		}
		profiles, current, err := lockedProfiles(ctx, tx, viewer)
		if err != nil {
			return err
		}
		// Ids are matched in any letter case, as the database does for a selection.
		people := listed(profiles)
		at := slices.IndexFunc(people, func(profile Profile) bool { return strings.EqualFold(profile.ID, profileID) })
		if at < 0 {
			return NotAllowed
		}
		target := people[at]
		if nameTaken(profiles, target.ID, name) {
			return NameTaken
		}
		isProtected := pinEnabled && !target.Limited
		renamed = Profile{
			ID:          target.ID,
			Name:        name,
			Current:     target.ID == current,
			Limited:     target.Limited,
			Protected:   isProtected,
			PinRequired: isProtected && target.ID != current,
		}
		_, err = tx.Exec(ctx, `UPDATE profiles SET name = $2 WHERE id = $1::uuid`, target.ID, name)
		return err
	})
	if err != nil {
		return Profile{}, err
	}
	return renamed, nil
}

// lockedProfile holds the viewer's account, checks that the viewer's device is
// still signed in, and says which person the device acts as: what a write for
// that person decides on cannot change before its transaction ends. The person
// is read here, not taken from the viewer, which was read before a selection, a
// removal or a purge that waited on the same lock could finish.
func lockedProfile(ctx context.Context, tx pgx.Tx, viewer Viewer) (string, error) {
	if err := lockAccount(ctx, tx, viewer.AccountID); err != nil {
		return "", err
	}
	current, err := DeviceProfileIn(ctx, tx, viewer.DeviceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", NotSignedIn
	}
	return current, err
}

// lockedProfiles is lockedProfile and the account's people, removed ones
// included: what an addition or a rename decides on cannot change either.
func lockedProfiles(ctx context.Context, tx pgx.Tx, viewer Viewer) ([]Profile, string, error) {
	current, err := lockedProfile(ctx, tx, viewer)
	if err != nil {
		return nil, "", err
	}
	profiles, err := accountProfiles(ctx, tx, viewer.AccountID)
	return profiles, current, err
}

// nameTaken says whether a person other than exceptID already has the name, in any
// capitals. A removed person has it still, until they are purged.
func nameTaken(profiles []Profile, exceptID, name string) bool {
	return slices.ContainsFunc(profiles, func(profile Profile) bool {
		return profile.ID != exceptID && strings.EqualFold(profile.Name, name)
	})
}
