package library

import (
	"encoding/json"
	"slices"
	"testing"

	"jellyscale/internal/media"
)

// markedStreams are the streams of one file as ffprobe 9.1 reports them: it sets
// the disposition original for a Matroska track whose FlagOriginal is 1 and dub
// for one whose FlagOriginal is 0, and neither for a track with no FlagOriginal.
// The fourth sound track has both, which no Matroska file gives.
const markedStreams = `{"streams":[
	{"index":0,"codec_type":"video","disposition":{"original":1}},
	{"index":1,"codec_type":"audio","disposition":{"original":1,"dub":0}},
	{"index":2,"codec_type":"audio","disposition":{"original":0,"dub":1}},
	{"index":3,"codec_type":"audio","disposition":{"original":0,"dub":0}},
	{"index":4,"codec_type":"audio","disposition":{"original":1,"dub":1}},
	{"index":5,"codec_type":"subtitle","disposition":{"original":1,"dub":0}}]}`

func markOf(track media.Track) string {
	switch {
	case track.Original == nil:
		return "silent"
	case *track.Original:
		return "original"
	}
	return "dub"
}

// A Matroska file says which of its sound tracks are in the original language,
// by its own marks and no other. A container that cannot carry the mark says
// nothing, even where ffprobe reports a disposition: an MP4 can name a dub in a
// track's kind box.
func TestOnlyAMatroskaFilmSaysWhichSoundIsOriginal(t *testing.T) {
	var parsed ffprobeOutput
	if err := json.Unmarshal([]byte(markedStreams), &parsed); err != nil {
		t.Fatal(err)
	}
	silent := []string{"silent", "silent", "silent", "silent", "silent"}
	for _, each := range []struct {
		container string
		want      []string
	}{
		// A sound track with both marks is conflicting, not marked; a subtitle track is never.
		{"mkv", []string{"original", "dub", "silent", "silent", "silent"}},
		{"webm", silent},
		{"mp4", silent},
		{"mov", silent},
		{"avi", silent},
		{"ts", silent},
	} {
		t.Run(each.container, func(t *testing.T) {
			probe := Probe{Container: each.container}
			for _, stream := range parsed.Streams[1:] {
				probe.Tracks = append(probe.Tracks, media.Track{Index: stream.Index, Kind: stream.CodecType})
			}
			probe.readOriginals(parsed)
			var got []string
			for _, track := range probe.Tracks {
				got = append(got, markOf(track))
			}
			if !slices.Equal(got, each.want) {
				t.Errorf("a %s file's tracks are marked %q, want %q", each.container, got, each.want)
			}
		})
	}
}
