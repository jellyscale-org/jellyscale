//go:build integration

package finding_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

// A list judged at once answers for each id what Title answers for it alone.
func TestPlayablesAnswerAsTitleDoes(t *testing.T) {
	env := newAccessEnv(t)
	ctx := context.Background()
	before := time.Now().Add(-time.Hour)
	approvedAt := time.Now()

	account := env.addAccount("parent", true, nil)
	viewerFor := func(account, profile string) finding.Viewer {
		device, _ := env.addDevice(account, profile, "android-mobile", false, nil)
		return finding.Viewer{AccountID: account, ProfileID: profile, DeviceID: device}
	}
	parent := viewerFor(account, env.addProfile(account, "Parent", false))
	child := env.addProfile(account, "Child", true)
	limited := viewerFor(account, child)
	waiting := env.addAccount("waiting", false, nil)
	unapproved := viewerFor(waiting, env.addProfile(waiting, "Waiting", false))

	var ids []string
	named := map[string]string{}
	add := func(name, id string) string {
		ids, named[id] = append(ids, id), name
		return id
	}
	// version adds a file to a title; one there when approval was given for
	// it is in what that approval took down.
	version := func(title, approval, key string, added time.Time) {
		source, reading := env.addVersionSource(title, key, "eng", added)
		if approval != "" {
			env.exec(`INSERT INTO profile_approved_sources (profile_id, approval_title_id, source_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`, child, approval, source)
			env.exec(`INSERT INTO profile_approved_versions (profile_id, approval_title_id, reading_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`, child, approval, reading)
		}
	}
	approve := func(title string) {
		env.exec(`INSERT INTO profile_title_approvals (profile_id, title_id, decision, decided_at)
			VALUES ($1::uuid, $2::uuid, 'approve', $3)`, child, title, approvedAt)
	}

	film := add("approved film", env.addFilm("Approved", 1, nil))
	approve(film)
	version(film, film, "a.mp4", before)
	version(film, "", "a-added-later.mp4", approvedAt.Add(time.Minute))
	blocked := add("film not approved", env.addFilm("Blocked", 2, nil))
	version(blocked, "", "b.mp4", before)
	joined := add("film joined into another", env.addFilm("Joined", 3, nil))
	env.exec(`UPDATE items SET merged_into = $1::uuid WHERE id = $2::uuid`, film, joined)
	hidden := add("hidden film", env.addFilm("Hidden", 4, nil))
	version(hidden, "", "h.mp4", before)
	env.exec(`UPDATE items SET hidden_since = now() WHERE id = $1::uuid`, hidden)
	add("film with no version", env.addFilm("Empty", 5, nil))

	show := add("show", env.addShow("Show", 6, nil))
	approve(show)
	season := add("season", env.addSeason(show, 1, "Season 1"))
	specials := env.addSeason(show, 0, "Specials")
	first := add("episode of an approved show", env.addEpisode(season, 1, "One"))
	version(first, show, "e1.mp4", before)
	later := add("episode added after the approval", env.addEpisode(season, 2, "Two"))
	version(later, "", "e2.mp4", approvedAt.Add(time.Minute))
	version(later, "", "e2-second.mp4", approvedAt.Add(2*time.Minute))
	special := add("special", env.addEpisode(specials, 1, "Special"))
	version(special, "", "s.mp4", before)
	gone := env.addSeason(show, 2, "Season 2")
	under := add("episode under a hidden season", env.addEpisode(gone, 1, "Unlisted"))
	version(under, show, "u.mp4", before)
	env.exec(`UPDATE items SET hidden_since = now() WHERE id = $1::uuid`, gone)
	add("no such title", uuid.NewString())

	counts := map[string]int{}
	for who, viewer := range map[string]finding.Viewer{"parent": parent, "child": limited, "unapproved": unapproved} {
		asked := slices.Clone(ids)
		asked[0] = strings.ToUpper(asked[0])
		together, err := finding.Playables(ctx, env.pool, viewer, asked)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			var want finding.Playable
			details, err := finding.Title(ctx, env.pool, viewer, id)
			switch {
			case err == finding.ErrNotFound:
			case err != nil:
				t.Fatal(err)
			case details.Film != nil:
				want = finding.Playable{ID: details.Film.ID, Versions: details.Film.Versions}
			case details.Episode != nil:
				want = finding.Playable{ID: details.Episode.ID, Versions: details.Episode.Versions}
			}
			// Playables leaves chapter pictures out, made or still to come.
			for index := range want.Versions {
				want.Versions[index].ChapterPictures, want.Versions[index].ChapterPicturesToCome = nil, nil
			}
			got, there := together[id]
			if there != (want.ID != "") || got.ID != want.ID || !slices.EqualFunc(got.Versions, want.Versions, func(a, b collection.Version) bool { return reflect.DeepEqual(a, b) }) {
				t.Errorf("%s, %s: %v %+v, want %+v", who, named[id], there, got, want)
			}
			counts[who] += len(want.Versions)
		}
	}
	// The fixture tells the viewers apart.
	if counts["unapproved"] != 0 || counts["child"] == 0 || counts["child"] >= counts["parent"] {
		t.Errorf("versions by viewer: %v", counts)
	}
}
