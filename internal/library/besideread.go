package library

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"path"
	"strconv"
	"strings"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

const (
	maxPairLanguages = 32
	// supHeadBytes is what of a PGS file says its canvas.
	supHeadBytes = 19
)

// BesideTracks are the tracks one file beside a film holds, each at its place
// in the file, and the limits of ours that left some out.
type BesideTracks struct {
	Tracks []media.MediaStream
	Limits []string
}

// ReadBeside reads the tracks of one version of a file beside a video. A text
// subtitle is known by its name; of the others only what says what they hold is
// read, within the bounds of an attempt.
func ReadBeside(ctx context.Context, films store.Store, video string, beside Beside) (BesideTracks, error) {
	key := beside.File.Key
	switch {
	case BesideKind(key) == "audio":
		return readBesideAudio(ctx, films, video, beside)
	case IsTextBeside(key):
		return TextBesideTrack(video, beside), nil
	case strings.EqualFold(path.Ext(key), ".sup"):
		return readBesideSup(ctx, films, video, beside)
	}
	return readBesidePair(ctx, films, video, beside)
}

func besideSubtitle(video string, beside Beside) media.MediaStream {
	name, _ := parseSubtitleName(video, beside.File.Key)
	stream := BesideStream(video, beside)
	stream.Type, stream.Codec, stream.SupportsExternalStream = "Subtitle", name.Codec, true
	stream.DisplayTitle = name.displayTitle()
	return stream
}

// TextBesideTrack is the track of a text subtitle file, which its name says
// everything about: nothing of the file is read.
func TextBesideTrack(video string, beside Beside) BesideTracks {
	stream := besideSubtitle(video, beside)
	stream.IsTextSubtitleStream = true
	return BesideTracks{Tracks: []media.MediaStream{stream}}
}

// notOfItsKind is a file whose content is not what its name says.
func notOfItsKind(what string) error { return fmt.Errorf("%w: %s", ErrInvalidData, what) }

func readBesideSup(ctx context.Context, films store.Store, video string, beside Beside) (BesideTracks, error) {
	if beside.File.Size < supHeadBytes {
		return BesideTracks{}, notOfItsKind("it is too short to be a PGS file")
	}
	head, err := films.ReadRange(ctx, beside.File.Key, 0, supHeadBytes, beside.File.ETag)
	if err != nil {
		return BesideTracks{}, err
	}
	// "PG", two times, then a presentation composition segment, whose first
	// fields are the canvas.
	if string(head[:2]) != "PG" || head[10] != 0x16 {
		return BesideTracks{}, notOfItsKind("it does not begin as a PGS file does")
	}
	stream := besideSubtitle(video, beside)
	stream.IsImageSubtitleStream = media.Ptr(true)
	stream.Width, stream.Height = int(binary.BigEndian.Uint16(head[13:])), int(binary.BigEndian.Uint16(head[15:]))
	return BesideTracks{Tracks: []media.MediaStream{stream}}, nil
}

// readBesidePair gives a track for each "id:" line of a VobSub index, with that
// language and its place in the pair.
func readBesidePair(ctx context.Context, films store.Store, video string, beside Beside) (BesideTracks, error) {
	if beside.File.Size > maxIndexFile {
		return BesideTracks{}, &Limit{What: "bytes"}
	}
	if beside.File.Size == 0 {
		return BesideTracks{}, notOfItsKind("it is empty")
	}
	data, err := films.ReadRange(ctx, beside.File.Key, 0, beside.File.Size, beside.File.ETag)
	if err != nil {
		return BesideTracks{}, err
	}
	var found BesideTracks
	var width, height int
	lines := bufio.NewScanner(bytes.NewReader(data))
	// The whole index is within its limit, so no one line has a smaller one.
	lines.Buffer(nil, maxIndexFile+1)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if size := indexSize.FindStringSubmatch(line); size != nil && width == 0 {
			width, _ = strconv.Atoi(size[1])
			height, _ = strconv.Atoi(size[2])
		}
		language := indexLanguage.FindStringSubmatch(line)
		switch {
		case language == nil:
		case len(found.Tracks) == maxPairLanguages:
			found.Limits = []string{"languages"}
		default:
			stream := besideSubtitle(video, beside)
			stream.IsImageSubtitleStream = media.Ptr(true)
			stream.PairPosition = len(found.Tracks)
			stream.Index = stream.PairPosition
			stream.Language = strings.ToLower(language[1])
			found.Tracks = append(found.Tracks, stream)
		}
	}
	if err := lines.Err(); err != nil {
		return BesideTracks{}, notOfItsKind(err.Error())
	}
	if len(found.Tracks) == 0 {
		return BesideTracks{}, notOfItsKind("it names no track")
	}
	for position := range found.Tracks {
		found.Tracks[position].Width, found.Tracks[position].Height = width, height
		found.Tracks[position].DisplayTitle = pairTitle(video, beside, found.Tracks[position].Language)
	}
	return found, nil
}

// pairTitle is the menu label of a track of a pair, whose language is the
// index's and not the file name's.
func pairTitle(video string, beside Beside, language string) string {
	name, _ := parseSubtitleName(video, beside.File.Key)
	name.Language = strings.ToLower(language)
	_, name.LanguageName, _ = parseLanguage(name.Language)
	return name.displayTitle()
}

// readBesideAudio probes a sound file as a film is probed. Each sound stream in
// it is a track: what the file says of it wins, and its name fills the rest.
func readBesideAudio(ctx context.Context, films store.Store, video string, beside Beside) (BesideTracks, error) {
	attempt := Open(films, beside.File)
	var probe Probe
	err := attempt.withInput(ctx, func(input string, _ *servedStore, reading *readingInput) (err error) {
		ignoreChapters := strings.EqualFold(path.Ext(beside.File.Key), ".m4a")
		probe, _, err = probeInput(ctx, input, ignoreChapters, nil, reading)
		return err
	})
	if err != nil {
		return BesideTracks{}, err
	}
	found := BesideTracks{Limits: probe.Limits}
	named := BesideStream(video, beside)
	for _, stream := range probe.Streams {
		if stream.Type != "Audio" {
			continue
		}
		found.Tracks = append(found.Tracks, besideSound(stream, named))
	}
	if len(found.Tracks) == 0 {
		return BesideTracks{}, notOfItsKind("it has no sound")
	}
	return found, nil
}

func besideSound(stream, named media.MediaStream) media.MediaStream {
	stream.IsExternal, stream.IsBeside = true, true
	stream.Path, stream.Fingerprint = named.Path, named.Fingerprint
	stream.FileSize, stream.FileETag = named.FileSize, named.FileETag
	if stream.Language == "" {
		stream.Language = named.Language
	}
	if stream.Title == "" {
		stream.Title = named.Title
	}
	stream.IsDefault = stream.IsDefault || named.IsDefault
	stream.IsForced = stream.IsForced || named.IsForced
	stream.IsHearingImpaired = stream.IsHearingImpaired || named.IsHearingImpaired
	stream.IsCommentary = stream.IsCommentary || named.IsCommentary
	return stream
}
