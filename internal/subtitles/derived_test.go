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
// language that has a pack; the pack comes from the stream the index names.
func TestOCRPackOfAStreamOfTheFile(t *testing.T) {
	src := media.Source{ID: "s", ETag: "film", Streams: []media.MediaStream{
		{Index: 0, Type: "Video", Codec: "hevc"},
		{Index: 1, Type: "Subtitle", Codec: media.CodecPGS, Language: "fra"},
		{Index: 2, Type: "Subtitle", Codec: media.CodecPGS, Language: "jpn"},
		{Index: 3, Type: "Subtitle", Codec: media.CodecPGS, Language: "eng", IsExternal: true},
		{Index: 4, Type: "Subtitle", Codec: media.CodecPGS, Language: "eng", IsBeside: true},
		{Index: 5, Type: "Subtitle", Codec: "subrip", Language: "eng"},
		{Index: 6, Type: "Subtitle", Codec: media.CodecPGS, Language: "nob"},
	}}
	for index, want := range map[int]string{1: "fra", 6: "nor", 0: "", 2: "", 3: "", 4: "", 5: "", 7: "", -1: ""} {
		if pack, ok := OCRPack(src, index); pack != want || ok != (want != "") {
			t.Errorf("stream %d: %q, %v; want %q", index, pack, ok, want)
		}
	}
}
