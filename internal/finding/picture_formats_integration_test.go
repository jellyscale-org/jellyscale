//go:build integration

package finding_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	library "jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/media"
	peoplepkg "jellyscale/internal/people"
	"jellyscale/internal/spec"
)

// addPicture gives a title one more read version with the picture.
func (env accessEnv) addPicture(titleID string, picture media.Picture) (sourceID, readingID string) {
	env.t.Helper()
	key := fmt.Sprintf("%s/%d", titleID, time.Now().UnixNano())
	sourceID, readingID = env.addVersionSource(titleID, key, "eng", time.Now())
	body, err := json.Marshal(picture)
	if err != nil {
		env.t.Fatal(err)
	}
	env.exec(`UPDATE readings SET tracks = jsonb_set(tracks, '{picture}', $2::jsonb) WHERE id = $1::uuid`, readingID, body)
	return sourceID, readingID
}

func sdr(width, height int) media.Picture {
	return media.Picture{Width: width, Height: height, Transfer: "bt709"}
}

func hdr10(width, height int) media.Picture {
	return media.Picture{Width: width, Height: height, Transfer: "smpte2084"}
}

func dolbyVision(width, height, profile, compatibility int) media.Picture {
	picture := hdr10(width, height)
	picture.DolbyVision = &media.DolbyVision{Profile: profile, Compatibility: compatibility}
	return picture
}

// said is a title's formats as one line: "4k hdr10, 1080p dolby-vision/hdr10".
func said(formats []finding.PictureFormat) string {
	var each []string
	for _, format := range formats {
		line := format.Size + " " + format.HDR
		if format.WithoutDolbyVision != "" {
			line += "/" + format.WithoutDolbyVision
		}
		if format.OverServerLimit {
			line += " over"
		}
		each = append(each, line)
	}
	return strings.Join(each, ", ")
}

// Every list a viewer browses says which sizes and ranges each film and episode
// is held in, and says nothing of a show.
func TestEveryListNamesThePictureFormatsATitleOffers(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("viewer", true, nil)
	profile := env.addProfile(accountID, "Parent", false)
	device, _ := env.addDevice(accountID, profile, "android-mobile", false, nil)
	// The server's largest picture marks each pair every version behind it is over.
	viewer := finding.Viewer{AccountID: accountID, ProfileID: profile, DeviceID: device,
		MaxPicture: spec.Box{Width: 1920, Height: 1080}}

	// A film's versions, and what a list says of it.
	films := []struct {
		name     string
		versions []media.Picture
		want     string
	}{
		{"Tide Cropped", []media.Picture{sdr(1920, 800)}, "1080p sdr"},
		{"Tide Wide", []media.Picture{hdr10(3840, 1600)}, "4k hdr10 over"},
		{"Tide Mixed", []media.Picture{dolbyVision(1920, 1080, 8, 1), hdr10(3840, 2160)}, "4k hdr10 over, 1080p dolby-vision/hdr10"},
		{"Tide Scope", []media.Picture{sdr(2048, 858)}, "1080p sdr over"},
		{"Tide Either", []media.Picture{sdr(2048, 858), sdr(1920, 800)}, "1080p sdr"},
		{"Tide Both", []media.Picture{dolbyVision(3840, 2160, 5, 0), dolbyVision(3840, 2160, 8, 1), dolbyVision(3840, 2076, 8, 1)},
			"4k dolby-vision/hdr10 over, 4k dolby-vision/none over"},
		{"Tide Unread", nil, ""},
	}
	want := map[string]string{}
	ids := map[string]string{}
	for order, each := range films {
		ids[each.name] = env.addFilm(each.name, int64(order+1), nil)
		want[ids[each.name]] = each.want
		for _, picture := range each.versions {
			env.addPicture(ids[each.name], picture)
		}
	}
	show := env.addShow("Tide Show", 50, nil)
	season := env.addSeason(show, 1, "Season 1")
	first := env.addEpisode(season, 1, "First")
	second := env.addEpisode(season, 2, "Second")
	third := env.addEpisode(season, 3, "Third")
	env.addPicture(first, dolbyVision(3840, 2160, 5, 0))
	env.addPicture(second, sdr(1920, 1080))
	want[first], want[second], want[third], want[show] = "4k dolby-vision/none over", "1080p sdr", "", ""

	check := func(list, titleID string, got []finding.PictureFormat) {
		t.Helper()
		if said(got) != want[titleID] {
			t.Errorf("%s gives %s %q, want %q", list, titleID, said(got), want[titleID])
		}
		if want[titleID] == "" && got != nil {
			t.Errorf("%s gives %s an empty list of formats, want none at all", list, titleID)
		}
	}

	for _, query := range []finding.Query{
		{Sort: "name", Order: "asc"},
		{Sort: "year", Order: "desc"},
		{Sort: "added", Order: "asc"},
		{Sort: "name", Order: "asc", Filters: finding.Filters{AudioLanguages: []string{"eng"}}},
	} {
		query.Limit = 50
		page, err := finding.List(ctx, env.pool, viewer, finding.Films, query)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Entries) < 4 {
			t.Fatalf("Films by %s holds %d titles", query.Sort, len(page.Entries))
		}
		for _, entry := range page.Entries {
			check("Films by "+query.Sort, entry.ID, entry.PictureFormats)
		}
	}
	shows, err := finding.List(ctx, env.pool, viewer, finding.Shows, finding.Query{Sort: "name", Order: "asc", Limit: 50})
	if err != nil || len(shows.Entries) != 1 {
		t.Fatalf("Shows = %v, %v", shows, err)
	}
	check("Shows", show, shows.Entries[0].PictureFormats)

	found, err := finding.Search(ctx, env.pool, viewer, "Tide", "", 50)
	if err != nil || len(found.Entries) != len(films)+1 {
		t.Fatalf("Search found %d, %v", len(found.Entries), err)
	}
	for _, entry := range found.Entries {
		check("Search", entry.ID, entry.PictureFormats)
	}

	collection, err := finding.CreateCollection(ctx, env.pool, viewer, "Shore")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{ids["Tide Mixed"], show, ids["Tide Unread"]} {
		added, err := finding.AddCollectionItem(ctx, env.pool, viewer, collection.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range added.Items {
			check("adding to a collection", entry.ID, entry.PictureFormats)
		}
	}
	read, err := finding.GetCollection(ctx, env.pool, viewer, collection.ID)
	if err != nil || len(read.Items) != 3 {
		t.Fatalf("collection = %v, %v", read, err)
	}
	for _, entry := range read.Items {
		check("a collection", entry.ID, entry.PictureFormats)
	}

	env.exec(`INSERT INTO places (profile_id, title_id, position_ms, moved_at) VALUES
		($1::uuid, $2::uuid, 5000, now()), ($1::uuid, $3::uuid, 5000, now() - interval '1 minute')`,
		profile, ids["Tide Mixed"], first)
	continuing, err := finding.ContinueWatching(ctx, env.pool, viewer, "", 10)
	if err != nil || len(continuing.Entries) != 2 {
		t.Fatalf("Continue watching = %v, %v", continuing, err)
	}
	for _, entry := range continuing.Entries {
		if entry.Film != nil {
			check("Continue watching", entry.Film.ID, entry.Film.PictureFormats)
			continue
		}
		check("Continue watching", entry.Episode.ID, entry.Episode.PictureFormats)
		check("Continue watching's show", show, entry.Show.PictureFormats)
	}

	ofShow, err := finding.Title(ctx, env.pool, viewer, show)
	if err != nil {
		t.Fatal(err)
	}
	ofSeason, err := finding.Title(ctx, env.pool, viewer, season)
	if err != nil {
		t.Fatal(err)
	}
	check("the show page", show, ofShow.Show.PictureFormats)
	for list, episodes := range map[string][]finding.Episode{
		"the show page": ofShow.Show.Seasons[0].Episodes, "the season page": ofSeason.Season.Episodes,
	} {
		if len(episodes) != 3 {
			t.Fatalf("%s lists %d episodes", list, len(episodes))
		}
		for _, episode := range episodes {
			check(list, episode.ID, episode.PictureFormats)
		}
	}
	if ofShow.Show.ContinueEpisode == nil {
		t.Fatal("the show has no continue episode")
	}
	check("the continue episode", ofShow.Show.ContinueEpisode.Episode.ID, ofShow.Show.ContinueEpisode.Episode.PictureFormats)

	// A title's own versions say which of them are over it.
	for id, want := range map[string]int{ids["Tide Mixed"]: 1, ids["Tide Either"]: 1, first: 1, second: 0} {
		details, err := finding.Title(ctx, env.pool, viewer, id)
		if err != nil {
			t.Fatal(err)
		}
		var versions []library.Version
		if details.Film != nil {
			versions = details.Film.Versions
		} else {
			versions = details.Episode.Versions
		}
		over := 0
		for _, version := range versions {
			if version.OverServerLimit != (version.Picture.Width > 1920 || version.Picture.Height > 1080) {
				t.Errorf("%s: a version of %dx%d says overServerLimit %v", id, version.Picture.Width, version.Picture.Height, version.OverServerLimit)
			}
			if version.OverServerLimit {
				over++
			}
		}
		if over != want {
			t.Errorf("%s has %d versions over the limit, want %d", id, over, want)
		}
	}
}

// Only a version the server has read and still has a file of adds a format.
func TestAVersionThatCannotBeHadAddsNoPictureFormat(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("viewer", true, nil)
	viewer := finding.Viewer{AccountID: accountID, ProfileID: env.addProfile(accountID, "Parent", false)}

	// Ways a version of a 4K film stops counting.
	spoil := map[string]string{
		"held":       `UPDATE media_sources SET state = 'held' WHERE id = $1::uuid`,
		"hidden":     `UPDATE media_sources SET state = 'hidden' WHERE id = $1::uuid`,
		"waiting":    `UPDATE readings SET state = 'waiting' WHERE media_source_id = $1::uuid`,
		"unreadable": `UPDATE readings SET state = 'failed' WHERE media_source_id = $1::uuid`,
		"changed":    `UPDATE media_sources SET checked_token = 'another' WHERE id = $1::uuid`,
	}
	want := map[string]string{}
	order := int64(0)
	for how, statement := range spoil {
		for _, alone := range []bool{true, false} {
			order++
			film := env.addFilm(fmt.Sprintf("%s %v", how, alone), order, nil)
			source, _ := env.addPicture(film, hdr10(3840, 2160))
			env.exec(statement, source)
			if !alone {
				env.addPicture(film, sdr(1920, 1080))
				want[film] = "1080p sdr"
			}
		}
	}
	page, err := finding.List(ctx, env.pool, viewer, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 50})
	if err != nil || len(page.Entries) != 2*len(spoil) {
		t.Fatalf("Films = %d, %v", len(page.Entries), err)
	}
	for _, entry := range page.Entries {
		if said(entry.PictureFormats) != want[entry.ID] {
			t.Errorf("%s gives %q, want %q", entry.Name, said(entry.PictureFormats), want[entry.ID])
		}
	}
}

// A version can be read, and started by Play, without the server holding its
// size or so its true range. It must never leave a title reading as standard
// range, and it hides no HDR or Dolby Vision the title is known to offer.
func TestAVersionOfUnknownPictureNeverLetsATitleReadAsStandardRange(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("viewer", true, nil)
	viewer := finding.Viewer{AccountID: accountID, ProfileID: env.addProfile(accountID, "Parent", false)}

	unknown := []struct {
		how     string
		picture media.Picture
		spoil   string
	}{
		{"of no size", sdr(0, 0), ""},
		{"undecodable", sdr(1920, 1080), `UPDATE readings SET tracks = jsonb_set(tracks, '{tracks}', '7'::jsonb) WHERE media_source_id = $1::uuid`},
		{"of no picture", sdr(1920, 1080), `UPDATE readings SET tracks = tracks - 'picture' WHERE media_source_id = $1::uuid`},
	}
	beside := []struct {
		pictures []media.Picture
		want     string
	}{
		{nil, ""},
		{[]media.Picture{sdr(1920, 1080)}, ""},
		{[]media.Picture{hdr10(3840, 2160)}, "4k hdr10"},
		{[]media.Picture{sdr(1920, 1080), hdr10(3840, 2160)}, "4k hdr10, 1080p sdr"},
		{[]media.Picture{dolbyVision(3840, 2160, 8, 2)}, "4k dolby-vision/sdr"},
	}
	want := map[string]string{}
	order := int64(0)
	for _, version := range unknown {
		for _, each := range beside {
			order++
			film := env.addFilm(fmt.Sprintf("%s %d", version.how, order), order, nil)
			source, _ := env.addPicture(film, version.picture)
			if version.spoil != "" {
				env.exec(version.spoil, source)
			}
			for _, picture := range each.pictures {
				env.addPicture(film, picture)
			}
			want[film] = each.want
		}
	}

	page, err := finding.List(ctx, env.pool, viewer, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 50})
	if err != nil || len(page.Entries) != len(want) {
		t.Fatalf("Films = %d, %v", len(page.Entries), err)
	}
	for _, entry := range page.Entries {
		if said(entry.PictureFormats) != want[entry.ID] || (want[entry.ID] == "" && entry.PictureFormats != nil) {
			t.Errorf("%s gives %q, want %q", entry.Name, said(entry.PictureFormats), want[entry.ID])
		}
	}
}

// A limited profile is told only of the versions approved for it, on a film and
// on an episode, and a page costs no statement per title.
func TestALimitedProfileIsToldOnlyOfApprovedPictureFormats(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("household", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	parent := finding.Viewer{AccountID: accountID, ProfileID: parentProfile}
	child := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	approve := func(ids ...string) {
		t.Helper()
		if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, ids, "approve"); err != nil {
			t.Fatal(err)
		}
	}
	film := env.addFilm("Harbour", 1, nil)
	env.addPicture(film, sdr(1920, 1080))
	show := env.addShow("Coast", 2, nil)
	season := env.addSeason(show, 1, "Season 1")
	episode := env.addEpisode(season, 1, "First")
	env.addPicture(episode, sdr(1920, 1080))
	approve(film, show)
	// Versions added after the approval await review.
	env.addPicture(film, hdr10(3840, 2160))
	env.addPicture(episode, dolbyVision(3840, 2160, 5, 0))

	sent := &statements{}
	config := env.pool.Config()
	config.ConnConfig.Tracer = sent
	traced, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	films := func(viewer finding.Viewer) ([]finding.Entry, int64) {
		t.Helper()
		sent.sent.Store(0)
		page, err := finding.List(ctx, traced, viewer, finding.Films, finding.Query{Sort: "added", Order: "asc", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		return page.Entries, sent.sent.Load()
	}
	entries, one := films(child)
	if len(entries) != 1 || said(entries[0].PictureFormats) != "1080p sdr" {
		t.Fatalf("the child's Films = %v", entries)
	}
	if entries, _ := films(parent); said(entries[0].PictureFormats) != "4k hdr10, 1080p sdr" {
		t.Errorf("the parent's film = %q", said(entries[0].PictureFormats))
	}
	ofShow, err := finding.Title(ctx, env.pool, child, show)
	if err != nil {
		t.Fatal(err)
	}
	if got := said(ofShow.Show.Seasons[0].Episodes[0].PictureFormats); got != "1080p sdr" {
		t.Errorf("the child's episode = %q", got)
	}

	for number := range 5 {
		more := env.addFilm(fmt.Sprintf("More %d", number), int64(10+number), nil)
		env.addPicture(more, sdr(1280, 720))
		approve(more)
	}
	if entries, many := films(child); len(entries) != 6 || many != one {
		t.Errorf("%d films cost %d statements and one cost %d, want the same", len(entries), many, one)
	}
}

// A file that replaced an approved episode's only file is approved with the
// episode, so the season's list says what the episode's own details list, and
// other episodes' files have no say in it.
func TestASeasonListSaysOfAReplacedFileWhatTheEpisodesDetailsDo(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	accountID := env.addAccount("household", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	child := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	show := env.addShow("Coast", 1, nil)
	season := env.addSeason(show, 1, "Season 1")
	kept := env.addEpisode(season, 1, "Kept")
	env.addPicture(kept, sdr(1920, 1080))
	replaced := env.addEpisode(season, 2, "Replaced")
	old, _ := env.addPicture(replaced, sdr(1920, 1080))
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{show}, "approve"); err != nil {
		t.Fatal(err)
	}
	env.exec(`DELETE FROM media_sources WHERE id = $1::uuid`, old)
	env.addPicture(replaced, hdr10(3840, 2160))

	own, err := finding.Title(ctx, env.pool, child, replaced)
	if err != nil || len(own.Episode.Versions) != 1 {
		t.Fatalf("the episode's details = %v, %v", own.Episode, err)
	}
	ofSeason, err := finding.Title(ctx, env.pool, child, season)
	if err != nil {
		t.Fatal(err)
	}
	for _, episode := range ofSeason.Season.Episodes {
		want := map[string]string{kept: "1080p sdr", replaced: "4k hdr10"}[episode.ID]
		if said(episode.PictureFormats) != want {
			t.Errorf("episode %s says %q, want %q", episode.ID, said(episode.PictureFormats), want)
		}
	}
}
