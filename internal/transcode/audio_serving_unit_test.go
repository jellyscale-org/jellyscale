package transcode

import (
	"testing"
)

func TestTruncatedAudioStderrAllowsDamagedFrame(t *testing.T) {
	if truncatedAudioStderr("[aac @ 0x1] invalid data found when processing input") {
		t.Fatal("single damaged frame marker must not be treated as truncation")
	}
	for _, msg := range []string{
		"file ended prematurely",
		"stream ends prematurely",
		"truncated packet",
		"partial file",
		"input/output error",
		"end of file",
	} {
		if !truncatedAudioStderr(msg) {
			t.Errorf("genuine truncation marker %q was not detected", msg)
		}
	}
}

func TestSameViewerAudioIgnoresSharedJob(t *testing.T) {
	queued := capJob{Owner: "ps-new", Replaces: "ps-old", ViewerKey: "u1:d1"}
	own := capJob{Audio: true, Owner: "ps-old", Watched: false, ViewerKey: "u1:d1"}
	if !sameViewerAudio(own, queued) {
		t.Fatal("unshared own running audio job must match replacement")
	}
	shared := capJob{Audio: true, Owner: "ps-old", Watched: true, ViewerKey: "u1:d1"}
	if sameViewerAudio(shared, queued) {
		t.Fatal("shared running audio job watched by another viewer must not match replacement waiver")
	}
}
