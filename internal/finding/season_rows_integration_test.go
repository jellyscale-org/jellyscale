//go:build integration

package finding_test

import (
	"context"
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

// What a season lists costs the same statements however many episodes it has.
// A limited profile's access check is left out: it asks per episode.
func TestALongSeasonAsksTheDatabaseNoMoreThanAShortOne(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("viewer", true, nil)
	viewer := finding.Viewer{AccountID: accountID, ProfileID: env.addProfile(accountID, "Parent", false)}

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

	sent := &statements{}
	config := env.pool.Config()
	config.ConnConfig.Tracer = sent
	traced, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	cost := func(titleID string) int64 {
		t.Helper()
		sent.sent.Store(0)
		if _, err := finding.Title(ctx, traced, viewer, titleID); err != nil {
			t.Fatal(err)
		}
		return sent.sent.Load()
	}
	for _, pair := range [][2]string{{short, long}, {shortShow, longShow}} {
		if few, many := cost(pair[0]), cost(pair[1]); few == 0 || few != many {
			t.Errorf("2 episodes cost %d statements and 40 cost %d, want the same", few, many)
		}
	}
}
