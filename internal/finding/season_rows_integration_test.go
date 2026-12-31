//go:build integration

package finding_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	peoplepkg "jellyscale/internal/people"
)

// statements counts what a pool sends the database.
type statements struct{ sent atomic.Int64 }

func (s *statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	s.sent.Add(1)
	return ctx
}

func (s *statements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (env accessEnv) enrichEpisode(episodeID, description string) {
	env.t.Helper()
	env.exec(`INSERT INTO title_enrichment (item_id, provider, facts, still_location, still_key, still_version, still_sha256, still_at)
		VALUES ($1::uuid, 'tmdb', jsonb_build_object('description', $2::text), 'made', 'metadata/stills/' || $1 || '/sha.png', 'v', 'sha', now())`,
		episodeID, description)
}

// A season's episodes carry their description, still and length where they are
// known, only for the titles the viewer may see.
func TestASeasonListsWhatIsKnownOfEachEpisode(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("viewer", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	parent := finding.Viewer{AccountID: accountID, ProfileID: parentProfile}
	child := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	show := env.addShow("Coastal Tales", 100, nil)
	season := env.addSeason(show, 1, "Season 1")
	full := env.addEpisode(season, 1, "Full")
	bare := env.addEpisode(season, 2, "Bare")
	env.addVersionSource(full, "full.mkv", "eng", time.Now())
	env.enrichEpisode(full, "The tide turns.")

	check := func(who string, viewer finding.Viewer, titleID string, want ...string) {
		t.Helper()
		details, err := finding.Title(ctx, env.pool, viewer, titleID)
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		var episodes []finding.Episode
		if details.Season != nil {
			episodes = details.Season.Episodes
		} else {
			episodes = details.Show.Seasons[0].Episodes
		}
		var got []string
		for _, episode := range episodes {
			got = append(got, episode.ID)
			switch episode.ID {
			case full:
				still := collection.PictureFile{Location: "made", Key: "metadata/stills/" + full + "/sha.png", Version: "sha", Immutable: true}
				if description := episode.Enrichment.Facts.Description; description == nil || *description != "The tide turns." ||
					episode.Enrichment.Still != still || episode.LengthMs == nil || *episode.LengthMs != 120000 {
					t.Errorf("%s: the enriched episode is %+v", who, episode)
				}
			case bare:
				if episode.Enrichment.Facts.Description != nil || episode.Enrichment.Still.Key != "" || episode.LengthMs != nil {
					t.Errorf("%s: the episode with nothing known is %+v", who, episode)
				}
			}
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: listed %v, want %v", who, got, want)
		}
	}
	check("parent, season", parent, season, full, bare)
	check("parent, show", parent, show, full, bare)

	decide := func(titleID, decision string) {
		t.Helper()
		if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{titleID}, decision); err != nil {
			t.Fatal(err)
		}
	}
	decide(season, peoplepkg.DecisionApprove)
	decide(bare, peoplepkg.DecisionBlock)
	check("child, season", child, season, full)
	check("child, show", child, show, full)
}

// What a season lists costs the same statements however many episodes it has,
// for a limited profile as for any other.
func TestALongSeasonAsksTheDatabaseNoMoreThanAShortOne(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("viewer", true, nil)
	parent := finding.Viewer{AccountID: accountID, ProfileID: env.addProfile(accountID, "Parent", false)}
	child := finding.Viewer{AccountID: accountID, ProfileID: env.addProfile(accountID, "Child", true)}
	_, parentMgmt := env.addDevice(accountID, parent.ProfileID, peoplepkg.WebApp, false, nil)

	seasonOf := func(name string, episodes int) (show, season string) {
		show = env.addShow(name, 100, nil)
		season = env.addSeason(show, 1, "Season 1")
		for number := 1; number <= episodes; number++ {
			episode := env.addEpisode(season, number, "Episode")
			env.addVersionSource(episode, name+episode, "eng", time.Now())
			env.enrichEpisode(episode, "The tide turns.")
		}
		return show, season
	}
	shortShow, short := seasonOf("Short", 2)
	longShow, long := seasonOf("Long", 40)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, child.ProfileID,
		[]string{shortShow, longShow}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}

	sent := &statements{}
	config := env.pool.Config()
	config.ConnConfig.Tracer = sent
	traced, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	cost := func(viewer finding.Viewer, titleID string) int64 {
		t.Helper()
		sent.sent.Store(0)
		if _, err := finding.Title(ctx, traced, viewer, titleID); err != nil {
			t.Fatal(err)
		}
		return sent.sent.Load()
	}
	for _, viewer := range []finding.Viewer{parent, child} {
		for _, pair := range [][2]string{{short, long}, {shortShow, longShow}} {
			if few, many := cost(viewer, pair[0]), cost(viewer, pair[1]); few == 0 || few != many {
				t.Errorf("profile %s: 2 episodes cost %d statements and 40 cost %d, want the same", viewer.ProfileID, few, many)
			}
		}
	}
}

// A limited profile reads of each episode in a season what it reads of the
// episode alone: the same episodes, ready or not, and the length of a version it
// may play. Every version has a length of its own, and each one not reviewed is
// the larger picture, so one that slipped in would be chosen.
func TestALimitedProfilesSeasonSaysWhatEachEpisodeSays(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("viewer", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	child := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	before := time.Now().Add(-time.Hour)
	version := func(titleID, key string, length int64, added time.Time) (source, reading string) {
		source, reading = env.addVersionSource(titleID, key, "eng", added)
		env.exec(`UPDATE readings SET length_ms = $2 WHERE id = $1::uuid`, reading, length)
		return source, reading
	}
	unreviewed := func(titleID, key string, length int64, added time.Time) {
		_, reading := version(titleID, key, length, added)
		env.exec(`UPDATE readings SET tracks = jsonb_set(tracks, '{picture,width}', '3840') WHERE id = $1::uuid`, reading)
	}
	decide := func(decision string, titleIDs ...string) {
		t.Helper()
		if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, titleIDs, decision); err != nil {
			t.Fatal(err)
		}
	}

	type said struct {
		ready  bool
		length int64 // 0 for none.
	}
	want := map[string]said{}
	episode := func(season string, number int, name string, expected said) string {
		id := env.addEpisode(season, number, name)
		want[id] = expected
		return id
	}
	var unlisted []string

	// A show approved whole, with what has happened to its files since.
	whole := env.addShow("Coastal Tales", 100, nil)
	first := env.addSeason(whole, 1, "Season 1")
	plain := episode(first, 1, "Plain", said{true, 1001})
	version(plain, "plain.mkv", 1001, before)
	added := episode(first, 2, "A second version added", said{true, 1002})
	version(added, "added.mkv", 1002, before)
	swapped := episode(first, 3, "The reviewed file gone, another in its place", said{})
	gone, _ := version(swapped, "gone.mkv", 1003, before)
	blocked := env.addEpisode(first, 4, "Blocked")
	version(blocked, "blocked.mkv", 1004, before)
	unlisted = append(unlisted, blocked)
	failed := episode(first, 5, "Unreadable", said{})
	_, broken := version(failed, "failed.mkv", 1005, before)
	away := episode(first, 6, "File away", said{ready: true})
	awaySource, _ := version(away, "away.mkv", 1006, before)
	replaced := episode(first, 7, "Replaced in place", said{true, 125000})
	replacedSource, _ := version(replaced, "replaced.mkv", 1007, before)
	decide(peoplepkg.DecisionApprove, whole)
	decide(peoplepkg.DecisionBlock, blocked)
	unreviewed(added, "added-4k.mkv", 9002, time.Now())
	env.exec(`UPDATE media_sources SET state = 'hidden' WHERE id = $1::uuid`, gone)
	unreviewed(swapped, "swapped-4k.mkv", 9003, time.Now())
	env.exec(`UPDATE readings SET state = 'failed' WHERE id = $1::uuid`, broken)
	env.exec(`UPDATE media_sources SET state = 'held' WHERE id = $1::uuid`, awaySource)
	env.replaceSourceInPlace(replacedSource, "replaced-again.mkv")
	later := episode(first, 8, "Added after the approval", said{true, 1008})
	version(later, "later.mkv", 1008, time.Now())
	unreviewed(later, "later-4k.mkv", 9008, time.Now().Add(time.Minute))
	episode(first, 9, "No file", said{})

	// A show of which single episodes and one season are approved.
	part := env.addShow("Northern Line", 101, nil)
	singles := env.addSeason(part, 1, "Season 1")
	one := episode(singles, 1, "Approved alone", said{true, 2001})
	version(one, "one.mkv", 2001, before)
	two := episode(singles, 2, "Approved alone, a second version added", said{true, 2002})
	version(two, "two.mkv", 2002, before)
	other := env.addEpisode(singles, 3, "Not approved")
	version(other, "other.mkv", 2003, before)
	unlisted = append(unlisted, other)
	approved := env.addSeason(part, 2, "Season 2")
	kept := episode(approved, 1, "In an approved season", said{true, 2201})
	version(kept, "kept.mkv", 2201, before)
	refused := env.addEpisode(approved, 2, "Blocked in an approved season")
	version(refused, "refused.mkv", 2202, before)
	unlisted = append(unlisted, refused)
	decide(peoplepkg.DecisionApprove, one, two, approved)
	decide(peoplepkg.DecisionBlock, refused)
	unreviewed(two, "two-4k.mkv", 9004, time.Now())

	length := func(of *int64) int64 {
		if of == nil {
			return 0
		}
		return *of
	}
	listed := map[string]bool{}
	for _, season := range []string{first, singles, approved} {
		details, err := finding.Title(ctx, env.pool, child, season)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range details.Season.Episodes {
			listed[row.ID] = true
			if got := (said{row.Ready, length(row.LengthMs)}); got != want[row.ID] {
				t.Errorf("%s: the season says %+v, want %+v", *row.Name, got, want[row.ID])
			}
			alone, err := finding.Title(ctx, env.pool, child, row.ID)
			if err != nil {
				t.Fatalf("%s: %v", *row.Name, err)
			}
			own := alone.Episode
			if own.Ready != row.Ready || length(own.LengthMs) != length(row.LengthMs) {
				t.Errorf("%s: alone it is ready %v, %d ms; the season says %v, %d ms",
					*row.Name, own.Ready, length(own.LengthMs), row.Ready, length(row.LengthMs))
			}
			// Its versions are filtered apart from the season's facts.
			if row.LengthMs != nil && !slices.ContainsFunc(own.Versions, func(v collection.Version) bool {
				return length(v.LengthMs) == *row.LengthMs
			}) {
				t.Errorf("%s: the season's %d ms is no version the profile may see", *row.Name, *row.LengthMs)
			}
		}
	}
	for id := range want {
		if !listed[id] {
			t.Errorf("episode %s is not listed", id)
		}
	}
	for _, id := range unlisted {
		if listed[id] {
			t.Errorf("episode %s is listed, but the profile may not see it", id)
		}
		if _, err := finding.Title(ctx, env.pool, child, id); !errors.Is(err, finding.ErrNotFound) {
			t.Errorf("episode %s alone: %v, want not found", id, err)
		}
	}

	// A film whose reviewed file was replaced and then went away, with the new
	// content still on another copy: that copy is the same version.
	film := env.addFilm("Harbor Lantern", 10, nil)
	source, _ := version(film, "film.mkv", 3001, before)
	decide(peoplepkg.DecisionApprove, film)
	reading := env.replaceSourceInPlace(source, "film-again.mkv")
	env.exec(`UPDATE readings SET content_identity = 'same', fingerprint = 'same' WHERE id = $1::uuid`, reading)
	env.exec(`UPDATE media_sources SET content_identity = 'same', state = 'held' WHERE id = $1::uuid`, source)
	mirror := env.addMirrorCopy(film, "film-mirror.mkv", reading)
	env.exec(`UPDATE media_sources SET content_identity = 'same' WHERE id = $1::uuid`, mirror)
	details, err := finding.Title(ctx, env.pool, child, film)
	if err != nil {
		t.Fatal(err)
	}
	if !details.Film.Ready || length(details.Film.LengthMs) != 125000 {
		t.Errorf("the film is ready %v, %d ms; want true, 125000 ms", details.Film.Ready, length(details.Film.LengthMs))
	}
}
