package library

import (
	"context"
	"errors"
	"slices"
)

// webmCodecs are what WebM may hold, by kind of stream: a Matroska file holding
// anything else is no WebM, whatever its DocType says.
var webmCodecs = map[string][]string{
	"video":    {"vp8", "vp9", "av1"},
	"audio":    {"vorbis", "opus"},
	"subtitle": {"webvtt"},
}

// quickTimeBrand is the ftyp major brand of a QuickTime file.
const quickTimeBrand = "qt  "

// container tells WebM from other Matroska and QuickTime from other ISO media,
// which ffprobe names alike: WebM by its DocType and its streams, QuickTime by
// its brand, or by having no ftyp box at all, as an old QuickTime file has.
// Everything else read of the film is read alike for both of a pair.
func (film *Film) container(ctx context.Context, family string, parsed ffprobeOutput) (string, error) {
	switch family {
	case "mp4":
		if brand := parsed.Format.Tags["major_brand"]; brand == "" || brand == quickTimeBrand {
			return "mov", nil
		}
	case "mkv":
		docType, _, err := film.docType(ctx)
		if errors.Is(err, errUndescribed) || pastDescriptionBounds(err) {
			return family, nil
		}
		if err != nil {
			return "", err
		}
		if docType == "webm" && holdsOnlyWebM(parsed) {
			return "webm", nil
		}
	}
	return family, nil
}

func holdsOnlyWebM(parsed ffprobeOutput) bool {
	for _, stream := range parsed.Streams {
		if !slices.Contains(webmCodecs[stream.CodecType], stream.CodecName) {
			return false
		}
	}
	return true
}
