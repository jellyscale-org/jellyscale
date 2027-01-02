//go:build integration

package collection_test

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"jellyscale/internal/testenv"
)

// attached is an MKV with count small attachments beside its two tracks,
// written by hand: ffmpeg writes no file of more than 1,000 streams.
func attached(t *testing.T, count int) []byte {
	t.Helper()
	const attachmentsID = 0x1941A469
	var files []byte
	for index := range count {
		files = append(files, element(0x61A7,
			element(0x466E, []byte(fmt.Sprintf("note-%d.txt", index))), element(0x4660, []byte("text/plain")),
			element(0x465C, []byte("synthetic")), element(0x46AE, binary.BigEndian.AppendUint32(nil, uint32(index+1))))...)
	}
	body := smallFilm(t, ".mkv", "red")
	layout := layoutOf(t, body)
	_, header, size := elementAt(body, layout.seekHead)
	entries := slices.Concat(body[layout.seekHead+header:layout.seekHead+header+size], seekEntry(attachmentsID, len(body)-layout.start))
	seekHead := element(seekHeadID, entries)
	spare := layout.paddingEnd - layout.seekHead - len(seekHead)
	if spare < 9 {
		t.Fatalf("the fixture's padding has no room: %d bytes", spare)
	}
	out := slices.Concat(body, element(attachmentsID, files))
	copy(out[layout.seekHead:], append(seekHead, void(spare, "spare")...))
	binary.BigEndian.PutUint64(out[layout.start-8:], 1<<56|uint64(len(out)-layout.start))
	return out
}

// ffmpeg stops at 1,000 streams on its own, below our 1,024.
func TestTracksAndAttachmentsAreReadUpToOurLimitAndNoFurther(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Within (2001).mkv", attached(t, 1_022))
	deploy.put("films", "One past (2001).mkv", attached(t, 1_023))
	deploy.put("films", "Far past (2001).mkv", attached(t, 1_100))
	deploy.startOn()
	if kept := len(deploy.awaitRead("films", "Within (2001).mkv").tracks(t).Attachments); kept != 1_022 {
		t.Errorf("%d attachments of a film at the limit were read; want 1022", kept)
	}
	for _, key := range []string{"One past (2001).mkv", "Far past (2001).mkv"} {
		deploy.expectFailed(key, "over-limit")
		deploy.reportSays(couldNot(key, limitWords("tracks"), untilRaised))
	}
}

// A sound track that starts well after the first sound does costs a run of the
// tool to find, so a file with enough of them still passes the limit on requests,
// and is told so.
func TestMoreLateSoundTracksThanTheRequestsReachStopAtThatLimit(t *testing.T) {
	const key = "Dubbed late (2001).mkv"
	sound := testenv.FFmpegFixture(t, ".mka", append(tone("1"), "-c:a", "ac3", "-b:a", "64k")...)
	args := append(picture("64x64", "8"), "-i", madeText(t, "sound.mka", string(sound)))
	args = append(args, "-itsoffset", "6", "-i", madeText(t, "late.mka", string(sound)), "-map", "0:v", "-map", "1:a")
	for range 70 {
		args = append(args, "-map", "2:a")
	}
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", key, madeFilm(t, ".mkv", append(args, "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "copy")...))
	deploy.startOn()
	deploy.expectFailed(key, "over-limit")
	deploy.reportSays(couldNot(key, limitWords("requests"), untilRaised))
}
