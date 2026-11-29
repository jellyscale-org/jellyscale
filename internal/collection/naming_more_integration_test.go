//go:build integration

package collection_test

import "testing"

// runNaming scans the files of a table on disk and checks what is listed, and
// the report's lines for what is left out.
func runNaming(t *testing.T, listedFiles []fixture, leftOut map[string]string) {
	t.Helper()
	var table []op
	var want, lines []string
	for _, row := range listedFiles {
		table = append(table, put("films", row.key, content(row.key, 2048)))
		want = append(want, row.reads)
	}
	for key, reason := range leftOut {
		table = append(table, put("films", key, content(key, 2048)))
		lines = append(lines, "Left out "+key+" in location films: "+reason+".")
	}
	table = append(table, startWorker(), expectTitles(want...), expectLines(lines...))
	onDiskFilms(t, table...)
}

func TestAFileOfSeveralEpisodesIsListedOnceSayingWhich(t *testing.T) {
	many := func(show, key string, last int, label, name string) fixture {
		return fixture{show + "/Season 01/" + key, episode(show, -1, 1, 1, last, label, name)}
	}
	one := func(show, key string, number int, name string) fixture {
		return fixture{show + "/Season 01/" + key, episode(show, -1, 1, number, number, "", name)}
	}
	runNaming(t, []fixture{
		many("Me Dash", "Me Dash S01E01-02.mkv", 2, "1-2", "Episode 1"),
		many("Me Three", "Me Three S01E01-02-03 - Trio.mkv", 3, "1-3", "Trio"),
		many("Me Spaced", "Me Spaced S01E01 - E02 - Pair.mkv", 2, "1-2", "Pair"),
		many("Me Cross", "Me Cross 1x01-1x02.mkv", 2, "1-2", "Episode 1"),
		many("Me Run", "Me.Run.S01E01E02E03.1080p.mkv", 3, "1-3", "Episode 1"),
		many("Me Full", "Me Full S01E01-S01E02.mkv", 2, "1-2", "Episode 1"),
		one("Me Hours", "Me Hours S01E02 - 24 Hours.mkv", 2, "24 Hours"),
		one("Me Size", "Me Size S01E01-720p.mkv", 1, "Episode 1"),
		one("Me Days", "Me Days - 1x03 - 100 Days.mkv", 3, "100 Days"),
	}, nil)
}

func TestASampleNamedAfterTheYearOrKeptInASampleFolderIsNoVersion(t *testing.T) {
	runNaming(t, []fixture{
		{"Sm Alpha (2001).mkv", film("Sm Alpha", 2001, "", "", "")},
		{"Sm Beta (2001).mkv", film("Sm Beta", 2001, "", "", "")},
		{"Sm Gamma (2001)/Sm Gamma (2001).mkv", film("Sm Gamma", 2001, "", "", "")},
		// Real titles.
		{"The Free Sample (2012).mkv", film("The Free Sample", 2012, "", "", "")},
		{"Free.Sample.2013.1080p.mkv", film("Free Sample", 2013, "", "", "")},
		{"Sm Quiet (2001) - The Sample.mkv", film("Sm Quiet", 2001, "", "", "")},
		{"Sample/Sm Rooted (2001).mkv", film("Sm Rooted", 2001, "", "", "")},
		{"Sm Show/Season 01/Sm Show S01E02 - The Sample.mkv", episode("Sm Show", -1, 1, 2, 2, "", "The Sample")},
	}, map[string]string{
		"Sm Alpha (2001) 1080p-sample.mkv":              "an extra",
		"Sm.Beta.2001.1080p.BluRay.x264-GRP.sample.mkv": "an extra",
		"Sm Gamma (2001)/Sample/sm gamma-sample.mkv":    "in an extras folder",
		"Sm Delta (2001) [1080p] Sample 2.mkv":          "an extra",
	})
}

func TestAShortSeasonFolderIsASeasonFolder(t *testing.T) {
	runNaming(t, []fixture{
		{"Sf Short (2009)/S01/1x02 - Title.mkv", episode("Sf Short", 2009, 1, 2, 2, "", "Title")},
		{"Sf Short (2009)/S02/03 - Bare.mkv", episode("Sf Short", 2009, 2, 3, 3, "", "Bare")},
	}, nil)
}
