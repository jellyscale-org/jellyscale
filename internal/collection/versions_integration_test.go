//go:build integration

package collection_test

import "testing"

// TestSeveralFilesOfOneFilmAreOneTitleWithVersions checks that files of one film
// are one title with one version per distinct content, and that identical copies
// are copies of one version.
func TestSeveralFilesOfOneFilmAreOneTitleWithVersions(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Vs Film (2001)/Vs Film (2001).mkv", content("vs-a", 4096)),
		put("films", "Vs Film (2001)/Vs.Film.2001.720p.mkv", content("vs-b", 4096)),
		put("films", "Vc Copy (2001).mkv", content("vc", 4096)),
		put("films", "Vc.Copy.2001.1080p.mkv", content("vc", 4096)),
		startWorker(),
		expectTitles(
			film("Vs Film", 2001, "", "", ""),
			film("Vc Copy", 2001, "", "", ""),
		),
		remember("versioned", "films", "Vs Film (2001)/Vs Film (2001).mkv"),
		remember("copies", "films", "Vc Copy (2001).mkv"),
		expectVersionsOf("versioned", 2),
		expectVersionsOf("copies", 1),
	)
}

// TestACutIsItsOwnTitleLinkedToItsFilm checks that a different cut of a film is a
// title of its own, linked to the film it cuts.
func TestACutIsItsOwnTitleLinkedToItsFilm(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Cu Film (2001).mkv", content("cu-film", 4096)),
		put("films", "Cu Film (2001) - Director's Cut.mkv", content("cu-cut", 4096)),
		startWorker(),
		remember("film", "films", "Cu Film (2001).mkv"),
		remember("cut", "films", "Cu Film (2001) - Director's Cut.mkv"),
		expectLinkedTo("cut", "film"),
		expectTitles(
			film("Cu Film", 2001, "", "", ""),
			film("Cu Film", 2001, "Director's Cut", "", ""),
		),
	)
}
