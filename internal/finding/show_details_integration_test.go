//go:build integration

package finding_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const cobble = "Cobble Court (2014)"

// numbered is an episode as its season orders it: its numbers and name.
func numbered(t *testing.T, episodes []map[string]any) []string {
	t.Helper()
	var out []string
	for _, each := range episodes {
		out = append(out, asJSON(t, []any{each["number"], each["lastNumber"], each["name"]}))
	}
	return out
}

// A show's details give its listed seasons and episodes in order, and every
// episode says its show and season. A season and an episode have details of
// their own, and a removed one has none.
func TestAShowsDetailsGiveItsSeasonsAndEpisodesInOrder(t *testing.T) {
	deploy := started(t)
	put := func(folder, season, file string) string {
		key := folder + "/" + season + "/" + file
		deploy.put(key)
		return key
	}
	// Added in another order than they are listed in.
	put(cobble, "Season 11", "Cobble Court S11E01 - Zulu.mkv")
	put(cobble, "Specials", "Cobble Court S00E01 - Behind.mkv")
	put(cobble, "Season 02", "Cobble Court S02E02 - Duo.mkv")
	put(cobble, "Season 02", "Cobble Court S02E01 - Zinc.mkv")
	put(cobble, "Season 01", "Cobble Court S01E10.mkv")
	goneEpisode := put(cobble, "Season 01", "Cobble Court S01E02 - Gone.mkv")
	goneSeason := put(cobble, "Season 03", "Cobble Court S03E01 - Lost.mkv")
	put(cobble, "Season 01", "Cobble Court S01E03-E04 - Pair.mkv")
	deploy.scan()
	deploy.putContent(cobble+"/Season 01/Cobble Court S01E01 - Winch.mkv", clip(t, "red"))
	// Another show, which turns out to be the same one: its episodes keep their
	// numbers beside the ones the show has.
	other := []string{"Season 02/Cobble Court S02E01 - Amber.mkv", "Season 11/Cobble Court S11E01-E02 - Alpha.mkv"}
	for _, file := range other {
		deploy.put("Cobblecourt (2014)/" + file)
	}
	deploy.scan()
	id := deploy.titleID("shows", "Cobble Court", "")
	joined := deploy.titleID("shows", "Cobblecourt", "")
	// The other show's season ids, as an app holds them before the two are one.
	joinedSeasons := map[string]string{}
	for _, season := range objects(t, deploy.details(joined), "seasons") {
		joinedSeasons[fmt.Sprint(season["number"])], _ = season["id"].(string)
	}
	if joinedSeasons["2"] == "" || joinedSeasons["11"] == "" || len(joinedSeasons) != 2 {
		t.Fatalf("before the join the other show has seasons %v, want 2 and 11", joinedSeasons)
	}
	for _, file := range other {
		deploy.putContent(cobble+" {tmdb-77}/"+file, readFile(t, deploy.films+"/Cobblecourt (2014)/"+file))
		deploy.remove("Cobblecourt (2014)/" + file)
	}
	deploy.scan()
	deploy.awaitReading()
	if got := deploy.count("SELECT count(*) FROM items WHERE id = $1 AND merged_into = $2", joined, id); got != 1 {
		t.Fatal("the fixture's two shows were not joined")
	}

	// The ids of what is about to be removed, as an app holds them.
	held := map[string]string{}
	for _, season := range objects(t, deploy.details(id), "seasons") {
		number := fmt.Sprint(season["number"])
		held["season "+number], _ = season["id"].(string)
		for _, episode := range objects(t, season, "episodes") {
			held[number+" "+fmt.Sprint(episode["name"])], _ = episode["id"].(string)
		}
	}
	for _, wanted := range []string{"season 3", "3 Lost", "1 Gone"} {
		if held[wanted] == "" {
			t.Fatalf("before any removal the show has no %q: %v", wanted, held)
		}
	}
	deploy.remove(goneEpisode)
	deploy.remove(goneSeason)
	deploy.scan()
	deploy.awaitReading()

	show := deploy.details(id)
	seasons := objects(t, show, "seasons")
	delete(show, "seasons")
	same(t, "the show", show, `{"kind":"show","id":"`+id+`","name":"Cobble Court","year":2014,"poster":null,"widePicture":null,"continueEpisode":null}`)

	var order []string
	byNumber := map[string]map[string]any{}
	for _, season := range seasons {
		number := fmt.Sprint(season["number"])
		order = append(order, number)
		byNumber[number] = season
		if got := keysOf(season); !slices.Equal(got, []string{"episodes", "id", "name", "number", "specials"}) {
			t.Errorf("season %s holds %v", number, got)
		}
		if season["specials"] != (number == "0") || season["name"] != nil {
			t.Errorf("season %s: specials %v, name %v; want a name only where the collection gives one", number, season["specials"], season["name"])
		}
	}
	if !slices.Equal(order, []string{"1", "2", "11", "0"}) {
		t.Fatalf("the seasons are %q, want 1, 2, 11 and then the specials", order)
	}

	want := map[string][]string{
		"1":  {`[1,null,"Winch"]`, `[3,4,"Pair"]`, `[10,null,null]`},
		"2":  {`[1,null,"Amber"]`, `[1,null,"Zinc"]`, `[2,null,"Duo"]`},
		"11": {`[1,null,"Zulu"]`, `[1,2,"Alpha"]`},
		"0":  {`[1,null,"Behind"]`},
	}
	episodeIDs := map[string]bool{}
	winchID := ""
	var winchLength any // As its season's entry gives it.
	for _, number := range order {
		episodes := objects(t, byNumber[number], "episodes")
		if got := numbered(t, episodes); !slices.Equal(got, want[number]) {
			t.Errorf("season %s's episodes:\n got %s\nwant %s", number, strings.Join(got, " "), strings.Join(want[number], " "))
		}
		for _, episode := range episodes {
			episodeID, _ := episode["id"].(string)
			if episodeID == "" || episodeIDs[episodeID] {
				t.Errorf("an episode's id %v is empty or another's", episode["id"])
			}
			episodeIDs[episodeID] = true
			ready := episode["name"] == "Winch"
			if ready {
				winchID, winchLength = episodeID, episode["lengthMs"]
				delete(episode, "lengthMs")
			}
			for _, own := range []string{"id", "number", "lastNumber", "name"} {
				if _, present := episode[own]; !present {
					t.Errorf("an episode of season %s has no %s: %s", number, own, asJSON(t, episode))
				}
				delete(episode, own)
			}
			formats := "" // Only an episode with a read version has a picture to name.
			if ready {
				formats = `,"pictureFormats":[{"size":"sd","hdr":"sdr"}]`
			}
			same(t, "an episode of season "+number, episode, fmt.Sprintf(
				`{"showName":"Cobble Court","seasonNumber":%s,"seasonSpecials":%v,"seasonName":null,"ready":%v,"watched":false%s}`,
				number, number == "0", ready, formats))
		}
	}

	specials := byNumber["0"]
	specialsID, _ := specials["id"].(string)
	season := deploy.details(specialsID)
	behind := objects(t, season, "episodes")
	if got := numbered(t, behind); !slices.Equal(got, want["0"]) || behind[0]["showName"] != "Cobble Court" {
		t.Errorf("the season's own details list %s", asJSON(t, behind))
	}
	delete(season, "episodes")
	same(t, "the season", season, `{"kind":"season","id":"`+specialsID+`","number":0,"specials":true,"name":null,"showId":"`+id+`","showName":"Cobble Court"}`)

	first, _ := byNumber["1"]["id"].(string)
	winch := deploy.details(winchID)
	versions := objects(t, winch, "versions")
	if len(versions) != 1 || versions[0]["state"] != "ready" || len(objects(t, versions[0], "tracks")) != 1 {
		t.Errorf("the episode's versions are %s, want its one read file", asJSON(t, versions))
	}
	delete(winch, "versions")
	if winchLength != winch["lengthMs"] {
		t.Errorf("the season lists a length of %v, the episode's details %v", winchLength, winch["lengthMs"])
	}
	same(t, "the episode", winch, `{"kind":"episode","id":"`+winchID+`","number":1,"lastNumber":null,"name":"Winch",`+
		`"seasonNumber":1,"seasonSpecials":false,"seasonName":null,"showName":"Cobble Court","ready":true,"watched":false,`+
		`"showId":"`+id+`","seasonId":"`+first+`","positionMs":0,"lengthMs":`+asJSON(t, versions[0]["lengthMs"])+`}`)

	if got := deploy.details(joined); got["id"] != id {
		t.Errorf("the joined show's id answers %v, want %s", got["id"], id)
	}
	for number, old := range joinedSeasons {
		kept, _ := byNumber[number]["id"].(string)
		if got := deploy.details(old); got["id"] != kept || old == kept {
			t.Errorf("the joined season %s's old id %s answers %v, want %s", number, old, got["id"], kept)
		}
	}
	deploy.wantNotFound("a removed episode", held["1 Gone"])
	deploy.wantNotFound("an episode of a removed season", held["3 Lost"])
	deploy.wantNotFound("a removed season", held["season 3"])
}

// An episode its file does not name has no name, for the app to word; a title
// the file does give is kept, even one that reads like the words an earlier
// release made up. Rows that release stored are put right by the upgrade and
// the next scan.
func TestAnEpisodeHasANameOnlyWhereItsFileGivesOne(t *testing.T) {
	deploy := newDeployment(t)
	applyMigrationsBefore(t, deploy.db, "0011_")
	const (
		show   = "10000000-0000-4000-8000-000000000041"
		season = "10000000-0000-4000-8000-000000000012"
	)
	ids := []string{"10000000-0000-4000-8000-000000000083", "10000000-0000-4000-8000-000000000024",
		"10000000-0000-4000-8000-000000000065", "10000000-0000-4000-8000-000000000036"}
	runSQL(deploy, `INSERT INTO items (id, kind, name, year, name_key, created) VALUES ($1, 'show', 'Pewter Row', 2015, 'show|pewter row|2015|', 1)`, show)
	runSQL(deploy, `INSERT INTO items (id, kind, parent_id, season, created) VALUES ($1, 'season', $2, 1, 2)`, season, show)
	// As that release stored them: the first had no title, the others' files gave theirs.
	for index, name := range []string{"Episode 1", "Episode 7", "Episode 3", "Gull"} {
		runSQL(deploy, `INSERT INTO items (id, kind, parent_id, name, season, episode, episode_last, created)
			VALUES ($1, 'episode', $2, $3, 1, $4, $4, $5)`, ids[index], season, name, index+1, index+3)
	}
	deploy.serve()
	deploy.signIn()

	names := func() (names []string, found []string) {
		t.Helper()
		seasons := objects(t, deploy.details(show), "seasons")
		if len(seasons) != 1 {
			t.Fatalf("%d seasons, want one", len(seasons))
		}
		for _, episode := range objects(t, seasons[0], "episodes") {
			names = append(names, asJSON(t, episode["name"]))
			found = append(found, fmt.Sprint(episode["id"]))
		}
		return names, found
	}
	got, _ := names()
	if want := []string{`null`, `"Episode 7"`, `null`, `"Gull"`}; !slices.Equal(got, want) {
		t.Errorf("after the upgrade the names are %q, want %q", got, want)
	}

	folder := "Pewter Row (2015)/Season 01/Pewter Row "
	deploy.put(folder+"S01E01.mkv", folder+"S01E02 - Episode 7.mkv", folder+"S01E03 - Episode 3.mkv",
		folder+"S01E04 - Gull.mkv", folder+"S01E05.mkv")
	deploy.scan()
	got, found := names()
	if want := []string{`null`, `"Episode 7"`, `"Episode 3"`, `"Gull"`, `null`}; !slices.Equal(got, want) {
		t.Errorf("after a scan the names are %q, want %q", got, want)
	}
	if len(found) != 5 || !slices.Equal(found[:4], ids) {
		t.Errorf("the episodes are %q, want the four that were there and a new one", found)
	}
}
