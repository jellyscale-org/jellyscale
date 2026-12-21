package subtitles

import (
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/media"
)

// The text read from a picture subtitle is one object for a version of the film,
// of the reader and of the stream. It lies under the film's prefix, where a job
// is known to write, and is no other object of the stream.
func TestDerivedKeyIsOneObjectForAFileVersionReaderVersionAndStream(t *testing.T) {
	src := media.Source{ID: "s", ETag: "film"}
	key := DerivedKey(src, 2)
	if !strings.HasPrefix(key, "subtitles/s/") || !strings.HasSuffix(key, "/2.ocr"+strconv.Itoa(OCRVersion)+".vtt") {
		t.Errorf("key: %s", key)
	}
	for name, other := range map[string]string{
		"the stream's own text": WebVTTKey(src, 2), "its cue file": Key(src, 2), "its picture file": SupKey(src, 2),
		"another stream": DerivedKey(src, 3), "another version of the file": DerivedKey(media.Source{ID: "s", ETag: "other"}, 2),
		"another film": DerivedKey(media.Source{ID: "t", ETag: "film"}, 2),
	} {
		if key == other {
			t.Errorf("the key is %s's", name)
		}
	}
}

// A stream is read only when it is a PGS subtitle of the film itself in a
// language that has a pack; the pack comes from the stream the index names. The
// streams are the ones a stored reading gives the engine, which name a PGS
// track's codec differently from the track.
func TestOCRPackOfAStreamOfTheFile(t *testing.T) {
	reading := media.Reading{Picture: &media.Picture{Index: 0, Codec: "hevc"}, Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "fra", Image: true},
		{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "jpn", Image: true},
		{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "eng", Image: true, Beside: true},
		{Index: 4, Kind: "subtitle", Codec: "subrip", Language: "eng", Text: true},
		{Index: 5, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "nob", Image: true},
		{Index: 6, Kind: "subtitle", Codec: "dvd_subtitle", Language: "eng", Image: true},
		{Index: 7, Kind: "subtitle", Codec: "dvb_subtitle", Language: "eng", Image: true},
		{Index: 8, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true},
	}}
	src := media.Source{ID: "s", ETag: "film", Streams: reading.Streams()}
	for index, want := range map[int]string{1: "fra", 5: "nor", 0: "", 2: "", 3: "", 4: "", 6: "", 7: "", 8: "", 9: "", -1: ""} {
		if pack, ok := OCRPack(src, index); pack != want || ok != (want != "") {
			t.Errorf("stream %d: %q, %v; want %q", index, pack, ok, want)
		}
	}
}
