//go:build integration

package collection_test

// A copy of content a reading already describes is checked at once, however
// long that reading is being read again. Only the first read of unseen content
// holds a copy back.

import "testing"

const rereadKey = "Twin (2001).mkv"

func TestACopyOfContentBeingReadAgainIsCheckedWithoutWaitingForTheReread(t *testing.T) {
	setting, started, letGo := heldProbe(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.disk("shelf")
	film := smallFilm(t, ".mkv", "red")
	deploy.put("films", rereadKey, film)
	first := deploy.startOn()
	reading := deploy.awaitRead("films", rereadKey)
	first.Kill()

	// A newer reader reads the film again, and the probe of that read is held.
	deploy.asOlderReader(reading.ID)
	worker := deploy.workerWith(setting)
	eventually(t, "the probe of the reread", func() (bool, string) { return started() != "", "none" })
	deploy.awaitNumber("the reread under a worker's lease", 1,
		"SELECT count(*) FROM readings WHERE id::text = $1 AND worker IS NOT NULL AND fingerprint <> ''", reading.ID)

	deploy.put("shelf", rereadKey, film)
	deploy.scan(worker)
	eventually(t, "the second copy checked while the reread is held", func() (bool, string) {
		checked := deploy.number("SELECT count(*) FROM media_sources WHERE location = 'shelf' AND checked_token IS NOT NULL")
		return checked == 1, "unchecked"
	})
	if shared := deploy.number("SELECT count(*) FROM media_sources WHERE location = 'shelf' AND reading_id::text = $1", reading.ID); shared != 1 {
		t.Error("the second copy was checked by another reading than the film's")
	}
	if held := deploy.number("SELECT count(*) FROM readings WHERE id::text = $1 AND worker IS NOT NULL", reading.ID); held != 1 {
		t.Error("the reread ended before the copy was checked, so this proves nothing")
	}
	letGo()
	deploy.awaitRead("shelf", rereadKey)
}
