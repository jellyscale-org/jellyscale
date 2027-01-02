//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/subtitles"
)

// checkedAtAnotherVersion leaves the rig's film checked at a version its file
// no longer has, as after a change that no scan has seen.
func (testRig *rig) checkedAtAnotherVersion(t *testing.T) {
	t.Helper()
	const gone = "a version the file no longer has"
	testRig.updateReadings(t, "token = $1", gone)
	testRig.exec(t, "UPDATE media_sources SET object_etag = $1, checked_token = $1", gone)
	testRig.spec.ETag = gone
	testRig.hash = testRig.spec.Hash()
}

func (testRig *rig) awaitUnchecked(t *testing.T) {
	t.Helper()
	waitFor(t, "the copy to be unchecked", 60*time.Second, func() bool {
		return testRig.count(t, "SELECT count(*) FROM media_sources WHERE checked_token IS NULL AND changes > 0") == 1
	})
}

func TestAJobWhoseReadFindsTheFileChangedHasTheCopyCheckedAgain(t *testing.T) {
	for _, each := range []struct {
		name string
		ask  func(t *testing.T, testRig *rig)
	}{
		{"a transcode", func(t *testing.T, testRig *rig) {
			testRig.worker(t, nil)
			if _, err := testRig.fetch(t, testRig.jobs(t), psid(1), 0); err == nil {
				t.Error("a segment was made from a version the file no longer has")
			}
			testRig.awaitUnchecked(t)
		}},
		{"the fonts of a film", func(t *testing.T, testRig *rig) {
			source, _, err := testRig.sources.Source(context.Background(), testRig.spec.Item, testRig.spec.Source)
			if err != nil {
				t.Fatal(err)
			}
			testRig.exec(t, "INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx) VALUES ($1, 'fonts', $2, $2, 0)",
				subtitles.FontsKey(source.ID, source.ETag), testRig.spec.Source)
			testRig.worker(t, nil)
			testRig.awaitUnchecked(t)
		}},
		{"chapter pictures", func(t *testing.T, testRig *rig) {
			testRig.updateReadings(t, `tracks = '{"picture":{"index":0},"tracks":[],"attachments":[]}', chapters = '[{"startMs":0,"name":"a"}]'`)
			testRig.worker(t, nil)
			if err := library.EnqueueChapterImages(context.Background(), testRig.pool, testRig.chapterSettings(t)); err != nil {
				t.Fatal(err)
			}
			testRig.awaitUnchecked(t)
		}},
	} {
		t.Run(each.name, func(t *testing.T) {
			testRig := newRig(t, nil)
			testRig.checkedAtAnotherVersion(t)
			each.ask(t, testRig)
		})
	}
}
