package subtitles

import (
	"strconv"

	"jellyscale/internal/media"
)

// OCRVersion is the version of the text read from a picture subtitle. It is in
// the key, so a change to what is read from the same pictures raises it and
// the next ask makes the text again; the old object is left to the sweep.
const OCRVersion = 1

// DerivedKey names the WebVTT read from picture subtitle index of src's file,
// one object for a version of the file, of the reader and of the stream. It is
// also the key of the job that makes it.
func DerivedKey(src media.Source, index int) string {
	return "subtitles/" + src.ID + "/" + hashOf(src.ETag) + "/" + strconv.Itoa(index) + ".ocr" + strconv.Itoa(OCRVersion) + ".vtt"
}

// OCRPack is the data pack that reads stream index of src's file, ok false when
// none does: the stream is not a PGS subtitle of the film itself in a language
// with a pack (see media.OCRPack).
func OCRPack(src media.Source, index int) (string, bool) {
	for _, stream := range src.Streams {
		if stream.Type == "Subtitle" && stream.Index == index {
			return media.OCRPack(stream.Codec, stream.Language, stream.IsExternal || stream.IsBeside)
		}
	}
	return "", false
}
