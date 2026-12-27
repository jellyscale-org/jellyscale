//go:build integration

package collection_test

import (
	"regexp"
	"testing"
)

// TestAJoinLeftUndoneForDifferingIdentifiersIsReportedUntilItIsPutRight adds a
// film with no identifier beside two of its name that name different ones. It
// joins neither, and every report says so until its file names one of them.
func TestAJoinLeftUndoneForDifferingIdentifiersIsReportedUntilItIsPutRight(t *testing.T) {
	const (
		first   = "Nj Film (2001)/Nj Film (2001) {tmdb-1}.mkv"
		second  = "Nj Film (2001)/Nj Film (2001) {tmdb-2}.mkv"
		third   = "Nj Film (2001)/Nj.Film.2001.mkv"
		righted = "Nj Film (2001)/Nj Film (2001) {tmdb-1}.720p.mkv"
	)
	const line = "Not joined: title {third} could be one with titles that name different identifiers. Give its files the right identifier."
	notJoined := regexp.MustCompile(`^Not joined: `)
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", first, content("nj-first", 4096)),
		startWorker(),
		remember("first", "films", first),
		put("films", second, content("nj-second", 4096)),
		scanNow(),
		expectNoLine(notJoined),
		put("films", third, content("nj-third", 4096)),
		scanNow(),
		remember("third", "films", third),
		expectLines(line),
		expectLineCount("Not joined: ", 1),
		scanNow(),
		expectLines(line),
		expectLineCount("Not joined: ", 1),
		rename("films", third, righted),
		scanNow(),
		expectSameTitle("first", "films", righted),
		expectNoLine(notJoined),
	)
}
