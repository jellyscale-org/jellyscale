//go:build integration

package collection_test

import (
	"testing"
)

// fixture is one file of a naming table and what a person reads of it.
type fixture struct{ key, reads string }

// namingFilms are the film forms of the naming table.
var namingFilms = []fixture{
	{"Form One (2001).mkv", film("Form One", 2001, "", "", "")},
	{"Form Two [2001].mkv", film("Form Two", 2001, "", "", "")},
	{"Form.Three.2001.1080p.BluRay.x264.mkv", film("Form Three", 2001, "", "", "")},
	{"Form Four 2001 1080p.mkv", film("Form Four", 2001, "", "", "")},
	{"Form Five (2001)/movie.mkv", film("Form Five", 2001, "", "", "")},
	{"Form Six (2001) {tmdb-1234}.mkv", film("Form Six", 2001, "", "1234", "")},
	{"Form Six B (2001) [imdbid-tt0000001].mkv", film("Form Six B", 2001, "", "", "tt0000001")},
	{"Form Seven (2001) - Part 1.mkv", film("Form Seven", 2001, "Part 1", "", "")},
	{"Form Seven (2001) - Part 2.mkv", film("Form Seven", 2001, "Part 2", "", "")},
	{"Form Eight (2001) - Director's Cut.mkv", film("Form Eight", 2001, "Director's Cut", "", "")},
	{"Form Nine (2001).iso", film("Form Nine", 2001, "", "", "")},
	{"Form Ten (2001)/BDMV/STREAM/00000.m2ts", film("Form Ten", 2001, "", "", "")},
	{"Form Ten B (2001)/VIDEO_TS/VTS_01_1.VOB", film("Form Ten B", 2001, "", "", "")},
	{"Form Eleven.mkv", film("Form Eleven", -1, "", "", "")},
	{"Form Twelve (2001) [Extended].mkv", film("Form Twelve", 2001, "Extended", "", "")},
	{"Form Thirteen.2001.Extended.1080p.mkv", film("Form Thirteen", 2001, "Extended", "", "")},
	{"Form Fourteen (2001) Part2.mkv", film("Form Fourteen", 2001, "Part 2", "", "")},
	{"Form Fifteen (2001) {edition-Extended}.mkv", film("Form Fifteen", 2001, "Extended", "", "")},
	{"Form Pic (2001).mkv", film("Form Pic", 2001, "", "", "")},
}

// namingShows are the episode forms of the naming table. Each reads as its show,
// its season and its numbers.
var namingShows = []fixture{
	{"Form Show One (2009)/Season 01/Form Show One (2009) - S01E02 - Second Title.mkv", episode("Form Show One", 2009, 1, 2, 2, "", "Second Title")},
	{"Form Show Two/Season 01/Form.Show.Two.S01E02.Second.Title.1080p.mkv", episode("Form Show Two", -1, 1, 2, 2, "", "Second Title")},
	{"Form Show Three/Season 01/1x02 - Second Title.mkv", episode("Form Show Three", -1, 1, 2, 2, "", "Second Title")},
	{"Form Show Four (2009)/Season 01/02 - Second Title.mkv", episode("Form Show Four", 2009, 1, 2, 2, "", "Second Title")},
	{"Form Show Five (2009)/Season 01/Episode 02 - Second Title.mkv", episode("Form Show Five", 2009, 1, 2, 2, "", "Second Title")},
	{"Form Show Fifteen (2009)/Season 01/E02 - Second Title.mkv", episode("Form Show Fifteen", 2009, 1, 2, 2, "", "Second Title")},
	{"Form Show Six (2009)/Specials/S00E01 - Special Title.mkv", episode("Form Show Six", 2009, 0, 1, 1, "", "Special Title")},
	{"Form Show Twelve/Season 00/S00E01 - Other Special.mkv", episode("Form Show Twelve", -1, 0, 1, 1, "", "Other Special")},
	{"Form Show Eight - S01E02 - Second Title.mkv", episode("Form Show Eight", -1, 1, 2, 2, "", "Second Title")},
	{"Form Show Nine/Season 01/Form Show Nine - S01E01-E02 - Double Title.mkv", episode("Form Show Nine", -1, 1, 1, 2, "1-2", "Double Title")},
	{"Form Show Ten/Season 01/Form Show Ten S01E03.mkv", episode("Form Show Ten", -1, 1, 3, 3, "", "Episode 3")},
	{"Form Show Interview (2009)/Season 01/Form Show Interview (2009) - S01E02 - The Interview.mkv", episode("Form Show Interview", 2009, 1, 2, 2, "", "The Interview")},
}

// notTitles are files a naming table holds that are not titles: a picture and a subtitle file.
var notTitles = []string{"Form Pic (2001).jpg", "Form Pic (2001).srt"}

// declareFilms declares the films location: a folder on disk, or a prefix of the object store kind names.
func declareFilms(deploy *rig, kind string) {
	if kind == "disk" {
		deploy.disk("films")
		return
	}
	deploy.objects("films", kind)
}

// TestNamingFormsAreReadTheWayAPersonReadsThem puts every film and episode form
// of the naming table in one location, and checks the titles the first scan
// makes of them, on a disk location and on object storage.
func TestNamingFormsAreReadTheWayAPersonReadsThem(t *testing.T) {
	for _, kind := range []string{"disk", "garage"} {
		t.Run(kind, func(t *testing.T) {
			deploy := newRig(t)
			declareFilms(deploy, kind)
			var steps []op
			var want []string
			for _, row := range append(namingFilms, namingShows...) {
				steps = append(steps, put("films", row.key, content(row.key, 2048)))
				want = append(want, row.reads)
			}
			for _, key := range notTitles {
				steps = append(steps, put("films", key, content(key, 512)))
			}
			steps = append(steps,
				startWorker(),
				expectTitles(want...),
				expectLines("Named without a year: Form Eleven.mkv. It is listed by its name alone."),
			)
			runSteps(t, deploy, steps...)
		})
	}
}
