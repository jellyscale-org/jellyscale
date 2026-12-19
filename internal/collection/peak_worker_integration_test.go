//go:build integration

package collection_test

// What the running worker makes of a film's peak: an MP4 film's is stored with
// its reading, and a Matroska film's is counted from its packets afterwards, in
// the background, once a Play has asked for it.

import (
	"context"
	"testing"

	"jellyscale/internal/collection"
)

const exactPeaks = "SELECT count(*) FROM readings WHERE peak_exact AND peak_bps > 0"

func TestAWorkerCountsAMatroskaFilmsPacketsWhenAPlayAsksForThem(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Counted (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Measured (2001).mp4", smallFilm(t, ".mp4", "blue"))
	deploy.startOn()
	counted := deploy.awaitRead("films", "Counted (2001).mkv")
	deploy.awaitRead("films", "Measured (2001).mp4")

	// A read queues no count, so the Matroska film keeps the bound its Cues gave
	// until a Play asks.
	if exact, queued := deploy.number(exactPeaks), deploy.number("SELECT count(*) FROM peak_scans"); exact != 1 || queued != 0 {
		t.Fatalf("after the reads %d films have an exact peak and %d scans are queued; want only the MP4's peak exact, and no scan", exact, queued)
	}

	if err := collection.QueueScan(context.Background(), deploy.pool("", ""), counted.ID); err != nil {
		t.Fatalf("asking for the film's scan: %v", err)
	}

	deploy.awaitNumber("films with the peak of their packets", 2, exactPeaks)
	if left := deploy.number("SELECT count(*) FROM peak_scans"); left != 0 {
		t.Errorf("%d scans are left once every film's peak is exact", left)
	}
}
