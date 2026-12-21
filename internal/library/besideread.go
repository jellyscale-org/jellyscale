package library

import (
	"bufio"
	"bytes"
	"cmp"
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
	Tracks []media.Track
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

func besideSubtitle(video string, beside Beside) media.Track {
	name, _ := parseSubtitleName(video, beside.File.Key)
	track := BesideStream(video, beside)
	track.Kind, track.Codec = "subtitle", name.Codec
	return track
}

// TextBesideTrack is the track of a text subtitle file, which its name says
// everything about: nothing of the file is read.
func TextBesideTrack(video string, beside Beside) BesideTracks {
	track := besideSubtitle(video, beside)
	track.Text = true
	return BesideTracks{Tracks: []media.Track{track}}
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
	track := besideSubtitle(video, beside)
	track.Image = true
	track.Width, track.Height = int(binary.BigEndian.Uint16(head[13:])), int(binary.BigEndian.Uint16(head[15:]))
	return BesideTracks{Tracks: []media.Track{track}}, nil
}

// readBesidePair gives a track for each "id:" line of a VobSub index, with that
// language, or the one in the file's name when the index leaves it out, and its
// place in the pair.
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
	// An editor may put a byte order mark first; it belongs to no line.
	lines := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	// The whole index is within its limit, so no one line has a smaller one.
	lines.Buffer(nil, maxIndexFile+1)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if size := indexSize.FindStringSubmatch(line); size != nil && width == 0 {
			width, _ = strconv.Atoi(size[1])
			height, _ = strconv.Atoi(size[2])
		}
		id, isTrack := strings.CutPrefix(line, "id:")
		switch {
		case !isTrack:
		case len(found.Tracks) == maxPairLanguages:
			found.Limits = []string{"languages"}
		default:
			track := besideSubtitle(video, beside)
			track.Image = true
			track.PairPosition = len(found.Tracks)
			track.Index = track.PairPosition
			// What the index says of a language wins, and the name fills the rest.
			language, _, _ := strings.Cut(id, ",")
			track.Language = cmp.Or(NormalizeLanguage(language), track.Language)
			found.Tracks = append(found.Tracks, track)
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
	}
	return found, nil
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
	for _, track := range probe.Tracks {
		if track.Kind != "audio" {
			continue
		}
		found.Tracks = append(found.Tracks, besideSound(track, named))
	}
	if len(found.Tracks) == 0 {
		return BesideTracks{}, notOfItsKind("it has no sound")
	}
	return found, nil
}

func besideSound(track, named media.Track) media.Track {
	track.Beside = true
	track.Key, track.Version, track.Fingerprint = named.Key, named.Version, named.Fingerprint
	if track.Language == "" {
		track.Language = named.Language
	}
	if track.Title == "" {
		track.Title = named.Title
	}
	track.Default = track.Default || named.Default
	track.Forced = track.Forced || named.Forced
	track.HearingImpaired = track.HearingImpaired || named.HearingImpaired
	track.Commentary = track.Commentary || named.Commentary
	return track
}
