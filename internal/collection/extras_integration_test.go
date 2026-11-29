//go:build integration

package collection_test

import (
	"testing"
)

// extrasFiles are the files a scan leaves out, with the films and episodes kept
// beside them. Each left-out file is named in the report, with its reason.
var extrasFiles = []string{
	"Form Extra One (2001)-trailer.mkv",
	"Form Extra Two (2001) - Trailer 2.mkv",
	"Form Show Extra (2009)/Season 01/Form Show Extra (2009) S01E02-trailer.mkv",
	"Form Extra Three.mkv",
	"Form Extra Three-trailer.mkv",
	"sample.mkv",
	"Form Extra Four (2001)/Form Extra Four (2001).mkv",
	"Form Extra Four (2001)/Extras/Making Of.mkv",
	"Extras/Root Film (2001).mkv",
	"Form Cut Folder (2001)/Form Cut Folder (2001).mkv",
	"Form Cut Folder (2001)/Form Cut Folder (2001) - Director's Cut.mkv",
	"Form Cut Folder (2001)/Extras/Deleted.mkv",
	"Form Show Extra Two (2009)/Season 01/Form Show Extra Two (2009) - S01E01 - First.mkv",
	"Form Show Extra Two (2009)/Extras/Interview.mkv",
	".Form Dot One (2001).mkv",
	"._Form Dot Two (2001).mkv",
	"Form Empty One (2001).mkv",
	"Form Show Eleven (2009)/Season 01/Unnumbered Clip.mkv",
	"Form Disc Empty (2001)/BDMV/PLAYLIST/00000.mpls",
}

// extrasTitles are the films and episodes of extrasFiles that are kept.
var extrasTitles = []string{
	film("Form Extra Three", -1, "", "", ""),
	film("Form Extra Four", 2001, "", "", ""),
	film("Root Film", 2001, "", "", ""),
	film("Form Cut Folder", 2001, "", "", ""),
	film("Form Cut Folder", 2001, "Director's Cut", "", ""),
	episode("Form Show Extra Two", 2009, 1, 1, 1, "", "First"),
}

// extrasLines are the report lines of extrasFiles, in the words of the report.
var extrasLines = []string{
	"Left out Form Extra One (2001)-trailer.mkv in location films: an extra.",
	"Left out Form Extra Two (2001) - Trailer 2.mkv in location films: an extra.",
	"Left out Form Show Extra (2009)/Season 01/Form Show Extra (2009) S01E02-trailer.mkv in location films: an extra.",
	"Left out Form Extra Three-trailer.mkv in location films: an extra.",
	"Left out sample.mkv in location films: an extra.",
	"Left out Form Extra Four (2001)/Extras/Making Of.mkv in location films: in an extras folder.",
	"Left out Form Show Extra Two (2009)/Extras/Interview.mkv in location films: in an extras folder.",
	"Left out Form Cut Folder (2001)/Extras/Deleted.mkv in location films: in an extras folder.",
	"Left out .Form Dot One (2001).mkv in location films: a dot file.",
	"Left out ._Form Dot Two (2001).mkv in location films: a dot file.",
	"Left out Form Empty One (2001).mkv in location films: it is empty.",
	"Not listed Form Show Eleven (2009)/Season 01/Unnumbered Clip.mkv in location films: its name gives no episode number.",
	"Not listed Form Disc Empty (2001) in location films: it has no stream file.",
	"Named without a year: Form Extra Three.mkv. It is listed by its name alone.",
}

// TestExtrasAndFilesWithoutAFilmOrEpisodeAreLeftOutAndNamed puts trailers,
// samples, extras folders, dot files, an empty file and two unlistable forms
// beside films and episodes. Only the films and episodes are listed, and each
// file left out is named in the report with its reason.
func TestExtrasAndFilesWithoutAFilmOrEpisodeAreLeftOutAndNamed(t *testing.T) {
	for _, kind := range []string{"disk", "garage"} {
		t.Run(kind, func(t *testing.T) {
			deploy := newRig(t)
			declareFilms(deploy, kind)
			var steps []op
			for _, key := range extrasFiles {
				body := content(key, 2048)
				if key == "Form Empty One (2001).mkv" {
					body = blank(0)
				}
				steps = append(steps, put("films", key, body))
			}
			steps = append(steps,
				startWorker(),
				expectTitles(extrasTitles...),
				expectLines(extrasLines...),
			)
			runSteps(t, deploy, steps...)
		})
	}
}
