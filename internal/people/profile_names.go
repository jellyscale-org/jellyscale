package people

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// defaultProfileLimit is how many people one account may have until the
// operator sets another number.
const defaultProfileLimit = 10

// profileName is a person's name as it is kept: cleaned like any account text,
// and trimmed again because the cut at the limit can leave a space or a joiner
// at its end, which a list drops. A name that is nothing once cleaned is refused.
func profileName(value string) (string, bool) {
	name := trimSpaceAndJoiners(cleanAccountText(trimSpaceAndJoiners(value), maxAccountNameRunes))
	return name, name != ""
}

// CreateProfile adds a person to the viewer's account. The viewer's device stays
// on the profile it is signed in as: choosing the new one is SelectProfile's step.
func (service *Service) CreateProfile(ctx context.Context, viewer Viewer, name string) (Profile, error) {
	name, ok := profileName(name)
	if !ok {
		return Profile{}, NameNotValid
	}
	added := Profile{Name: name}
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		profiles, err := lockedProfiles(ctx, tx, viewer)
		if err != nil {
			return err
		}
		// A full account refuses every name alike, so what a name is answered
		// never depends on who else the account holds.
		if len(profiles) >= cmp.Or(service.settings.ProfileLimit, defaultProfileLimit) {
			return TooManyPeople
		}
		if nameTaken(profiles, "", name) {
			return NameTaken
		}
		return tx.QueryRow(ctx, `INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`,
			viewer.AccountID, name).Scan(&added.ID)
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
		profiles, err := lockedProfiles(ctx, tx, viewer)
		if err != nil {
			return err
		}
		// Ids are matched in any letter case, as the database does for a selection.
		at := slices.IndexFunc(profiles, func(profile Profile) bool { return strings.EqualFold(profile.ID, profileID) })
		if at < 0 {
			return NotAllowed
		}
		target := profiles[at]
		if nameTaken(profiles, target.ID, name) {
			return NameTaken
		}
		renamed = Profile{ID: target.ID, Name: name, Current: target.ID == viewer.ProfileID}
		_, err = tx.Exec(ctx, `UPDATE profiles SET name = $2 WHERE id = $1::uuid`, target.ID, name)
		return err
	})
	if err != nil {
		return Profile{}, err
	}
	return renamed, nil
}

// lockedProfiles holds the viewer's account, checks that the viewer's device is
// still signed in, and lists the account's people: what an addition or a rename
// decides on cannot change before its transaction ends.
func lockedProfiles(ctx context.Context, tx pgx.Tx, viewer Viewer) ([]Profile, error) {
	if err := lockAccount(ctx, tx, viewer.AccountID); err != nil {
		return nil, err
	}
	signedIn, err := deviceSignedIn(ctx, tx, viewer.DeviceID)
	if err != nil {
		return nil, err
	}
	if !signedIn {
		return nil, NotSignedIn
	}
	return accountProfiles(ctx, tx, viewer.AccountID)
}

// nameTaken says whether a person other than exceptID already has the name, in any
// capitals.
func nameTaken(profiles []Profile, exceptID, name string) bool {
	return slices.ContainsFunc(profiles, func(profile Profile) bool {
		return profile.ID != exceptID && strings.EqualFold(profile.Name, name)
	})
}
