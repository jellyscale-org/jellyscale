//go:build integration

package collection_test

// What the running worker makes of a film's peak: an MP4 film's is stored with
// its reading, and a Matroska film on a disk location is queued and counted
// automatically in the background after reading.

import (
	"testing"
)

const exactPeaks = "SELECT count(*) FROM readings WHERE peak_exact AND peak_bps > 0"

func TestAWorkerCountsADiskMatroskaFilmAutomaticallyOnInitialRead(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Counted (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Measured (2001).mp4", smallFilm(t, ".mp4", "blue"))
	deploy.startOn()
	deploy.awaitRead("films", "Counted (2001).mkv")
	deploy.awaitRead("films", "Measured (2001).mp4")

	// Disk locations queue and count Matroska peaks automatically with no Play
	// or explicit QueueScan call.
	deploy.awaitNumber("films with the peak of their packets", 2, exactPeaks)
	if left := deploy.number("SELECT count(*) FROM peak_scans"); left != 0 {
		t.Errorf("%d scans are left once every film's peak is exact", left)
	}
}
