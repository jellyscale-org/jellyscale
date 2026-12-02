package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// ListSidecars returns a film's tracks with the subtitle files beside it listed
// after its own. nearby is the files of the film's folder, own the film's own
// tracks, and old and counter what was stored before (nil and 0 for a film not
// read before). A file listed before keeps its index. next is the counter to
// store, and fingerprint changes when a file beside the film is added, changed
// or removed. Only the image subtitle files, which are small, are read.
func ListSidecars(ctx context.Context, films store.Store, video store.Object, nearby []store.Object, own, old []media.MediaStream, counter int, log *slog.Logger) (streams []media.MediaStream, next int, fingerprint string) {
	set := describe(ctx, films, sidecarsOf(video.Key, nearby), log)
	external, next := externalStreams(video, set, old, nextIndex(own), counter)
	streams = append(slices.Clone(own), external...)
	slices.SortFunc(streams, func(first, second media.MediaStream) int { return first.Index - second.Index })
	return streams, next, set.fingerprint
}

// subtitleCodecs maps the extensions of the subtitle files read beside a film
// to the codec name Jellyfin lists them with.
// A .sub is not here: it is half of a VobSub track, listed by its .idx.
var subtitleCodecs = map[string]string{".srt": "subrip", ".ass": "ass", ".ssa": "ass", ".vtt": "webvtt", ".sup": "PGSSUB", ".idx": "DVDSUB"}

// subtitleName is what a subtitle file's name says about it, in the way
// Jellyfin 12.4 reads it ("Film (2024).en.forced.srt").
type subtitleName struct {
	Codec                  string
	Language               string // ISO 639-3, or a tag such as pt-br; empty for none
	LanguageName           string
	Title                  string
	Default, Forced, Hears bool
	Commentary             bool
}

// parseSubtitleName reads the name of subtitle against video, which must be
// in the same directory. It is a sidecar of the video when its name is the
// video's name, then dot-separated words, then the extension.
func parseSubtitleName(video, subtitle string) (subtitleName, bool) {
	codec, ok := subtitleCodecs[strings.ToLower(path.Ext(subtitle))]
	if !ok {
		return subtitleName{}, false
	}
	name, ok := parseBesideName(video, subtitle)
	name.Codec = codec
	return name, ok
}

// parseBesideName reads the words of a file's name that follow the video's.
func parseBesideName(video, beside string) (subtitleName, bool) {
	stem := strings.TrimSuffix(path.Base(video), path.Ext(video))
	rest := strings.TrimSuffix(path.Base(beside), path.Ext(beside))
	if path.Dir(video) != path.Dir(beside) || len(rest) < len(stem) || !strings.EqualFold(rest[:len(stem)], stem) {
		return subtitleName{}, false
	}
	rest = rest[len(stem):]
	if rest != "" && rest[0] != '.' {
		return subtitleName{}, false
	}
	var name subtitleName
	var title []string
	for _, word := range strings.Split(rest, ".") {
		switch lower := strings.ToLower(word); {
		case word == "":
		case lower == "commentary":
			// It also stays in the title, as the other words that are no code do.
			name.Commentary = true
			title = append(title, word)
		case lower == "default":
			name.Default = true
		case lower == "forced" || lower == "foreign":
			name.Forced = true
		case lower == "cc" || lower == "hi" || lower == "sdh":
			name.Hears = true
		case name.Language == "":
			if code, label, ok := parseLanguage(lower); ok {
				name.Language, name.LanguageName = code, label
				continue
			}
			title = append(title, word)
		default:
			title = append(title, word)
		}
	}
	name.Title = strings.Join(title, " ")
	return name, true
}

// languageNames maps English language names to codes, so "Film.English.srt"
// reads like "Film.en.srt". Built once.
var languageNames = sync.OnceValue(func() map[string]string {
	names := map[string]string{}
	for a := 'a'; a <= 'z'; a++ {
		for b := 'a'; b <= 'z'; b++ {
			code := string([]rune{a, b})
			if tag, err := language.Parse(code); err == nil {
				names[strings.ToLower(display.English.Languages().Name(tag))] = code
			}
		}
	}
	return names
})

// specialLanguages are codes Jellyfin 12.4 lists as languages, in its names,
// that the display package has no name for or reads as another language ("und"
// as English).
var specialLanguages = map[string]string{"mis": "Uncoded languages", "und": "Undetermined", "mul": "Multiple languages", "zxx": "No linguistic content"}

// parseLanguage reads a two or three letter code, a code with a region
// ("pt-br") or an English name, and returns the code Jellyfin lists
// (ISO 639-3, or the tag as written for one with a region) and its name.
func parseLanguage(word string) (code, label string, ok bool) {
	if full, found := languageNames()[word]; found {
		word = full
	}
	if label, found := specialLanguages[word]; found {
		return word, label, true
	}
	if len(word) != 2 && len(word) != 3 && !(len(word) == 5 && word[2] == '-') {
		return "", "", false
	}
	tag, err := language.Parse(word)
	if err != nil {
		return "", "", false
	}
	base, _ := tag.Base()
	label = display.English.Languages().Name(language.Make(base.String()))
	if label == "" {
		// A code with no name ("cht", "qaa") is a word of the title, as Jellyfin
		// 12.4 reads it ("cht - Undefined - SUBRIP - External").
		return "", "", false
	}
	code = base.ISO3()
	if region, confidence := tag.Region(); len(word) == 5 && confidence == language.Exact {
		code = word
		label += " (" + display.English.Regions().Name(region) + ")"
	}
	return code, label, true
}

// displayTitle is the menu label: the title, language, then the flags, as
// Jellyfin writes it ("Japanese - Hearing Impaired - Default - Forced - SUBRIP - External").
func (n subtitleName) displayTitle() string {
	var parts []string
	if n.Title != "" {
		parts = append(parts, n.Title)
	}
	if n.Language == "" {
		parts = append(parts, "Undefined")
	} else {
		parts = append(parts, n.LanguageName)
	}
	if n.Hears {
		parts = append(parts, "Hearing Impaired")
	}
	if n.Default {
		parts = append(parts, "Default")
	}
	if n.Forced {
		parts = append(parts, "Forced")
	}
	return strings.Join(append(parts, strings.ToUpper(n.Codec), "External"), " - ")
}

// sidecarSet is the subtitle files beside one video, in file name order, which
// is the order new tracks are numbered in, and a fingerprint of all of them,
// which shows that a file was added, changed or removed without probing the
// film again.
//
// A VobSub track is two files. It is listed as its .idx, with the .sub in
// partners; an .idx with no .sub, or a .sub with no .idx, is not a track.
// describe fills in what the image files say.
type sidecarSet struct {
	files       []store.Object
	fingerprint string
	partners    map[string]store.Object // The .sub of an .idx, by the .idx's key.
	images      map[string]imageFile    // By key, for the files describe could read.
}

func sidecarsOf(video string, candidates []store.Object) sidecarSet {
	found := sidecarSet{partners: map[string]store.Object{}}
	subs := map[string]store.Object{} // By key without the extension.
	for _, file := range candidates {
		if strings.EqualFold(path.Ext(file.Key), ".sub") {
			subs[strings.TrimSuffix(file.Key, path.Ext(file.Key))] = file
		}
	}
	for _, file := range candidates {
		if _, ok := parseSubtitleName(video, file.Key); !ok {
			continue
		}
		if strings.EqualFold(path.Ext(file.Key), ".idx") {
			sub, paired := subs[strings.TrimSuffix(file.Key, path.Ext(file.Key))]
			if !paired {
				continue
			}
			found.partners[file.Key] = sub
		}
		found.files = append(found.files, file)
	}
	slices.SortFunc(found.files, func(a, b store.Object) int { return strings.Compare(strings.ToLower(a.Key), strings.ToLower(b.Key)) })
	if len(found.files) > 0 {
		hash := sha256.New()
		for _, file := range found.files {
			fmt.Fprintf(hash, "%s\n", fingerprintOf(file))
			if sub, ok := found.partners[file.Key]; ok {
				fmt.Fprintf(hash, "%s\n", fingerprintOf(sub))
			}
		}
		found.fingerprint = hex.EncodeToString(hash.Sum(nil))
	}
	return found
}

// fingerprintOf identifies one version of a subtitle file: its key, size and
// ETag. It names the converted track in the asset store, and a failure to read
// the file is remembered against it.
func fingerprintOf(file store.Object) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", file.Key, file.Size, file.ETag)))
	return hex.EncodeToString(sum[:8])
}

// externalStreams lists the subtitle files as streams. A file that was listed
// before (old, by key) keeps its index, so a viewer who holds one never finds
// another file's text under it; a new file takes the next index of the film's
// counter, which only grows, so the index of a removed file is never given
// again. floor is the number of the film's own streams, which the files come
// after, and counter the last next. next is the counter to store.
func externalStreams(video store.Object, set sidecarSet, old []media.MediaStream, floor, counter int) (streams []media.MediaStream, next int) {
	before := map[string]media.MediaStream{}
	for _, stream := range old {
		if stream.IsExternal && stream.Path != "" {
			before[stream.Path] = stream
		}
	}
	next = max(counter, floor, nextIndex(old))
	for _, file := range set.files {
		name, _ := parseSubtitleName(video.Key, file.Key)
		image, isImage := set.images[file.Key]
		if (name.Codec == "PGSSUB" || name.Codec == "DVDSUB") && !isImage {
			continue // Unreadable for good (describe), or not yet.
		}
		fingerprint := fingerprintOf(file)
		if sub, paired := set.partners[file.Key]; paired {
			fingerprint = fingerprintOf(store.Object{Key: file.Key, Size: file.Size + sub.Size, ETag: file.ETag + sub.ETag})
		}
		index, unreadable := -1, false
		// A film that was replaced by one with more streams of its own can
		// have taken the index; the file is then numbered again.
		if prev, ok := before[file.Key]; ok && prev.Index >= floor {
			index = prev.Index
			unreadable = prev.Unreadable && prev.Fingerprint == fingerprint
		}
		if index < 0 {
			index, next = next, next+1
		}
		stream := media.MediaStream{
			Index: index, Type: "Subtitle", Codec: name.Codec,
			IsDefault: name.Default, IsForced: name.Forced, IsHearingImpaired: name.Hears,
			IsExternal: true, IsTextSubtitleStream: true, SupportsExternalStream: true,
			Path: file.Key, Fingerprint: fingerprint, DisplayTitle: name.displayTitle(),
		}
		if isImage {
			stream.IsTextSubtitleStream, stream.IsImageSubtitleStream = false, media.Ptr(true)
			stream.FileSize, stream.FileETag = file.Size, file.ETag
			if image.Width > 0 && image.Height > 0 {
				stream.Width, stream.Height = image.Width, image.Height
			}
			if sub, paired := set.partners[file.Key]; paired {
				stream.SubPath, stream.SubSize = sub.Key, sub.Size
				// A pair's language is the one in its .idx, as Jellyfin has it, and
				// not the file name's.
				name.Language, name.LanguageName = image.Language, image.LanguageName
				stream.DisplayTitle = name.displayTitle()
			}
		}
		stream.Language = name.Language
		stream.Title = name.Title
		// A file that can't be read for good stays hidden until it changes,
		// and so does not cost a job every time it is listed.
		stream.Unreadable = unreadable
		streams = append(streams, stream)
	}
	return streams, next
}

// MarkUnreadable hides one track of the source's reading if that source is
// still checked at the version the worker read. A stale worker changes nothing.
func MarkUnreadable(ctx context.Context, pool *pgxpool.Pool, source media.Source, index int, fingerprint string) error {
	if source.ReadingID == "" {
		return nil
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var checked bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM checked_sources
			WHERE id = $1::uuid AND reading_id = $2::uuid AND object_etag = $3)`, source.ID, source.ReadingID, source.ETag).Scan(&checked)
		if err != nil || !checked {
			return err
		}
		var raw []byte
		if err := tx.QueryRow(ctx, "SELECT tracks FROM readings WHERE id = $1::uuid FOR UPDATE", source.ReadingID).Scan(&raw); err != nil {
			return err
		}
		var reading media.Reading
		if err := json.Unmarshal(raw, &reading); err != nil {
			return err
		}
		changed := false
		for position, stream := range reading.Tracks {
			if stream.Index == index && stream.Fingerprint == fingerprint && !stream.Unreadable {
				reading.Tracks[position].Unreadable = true
				changed = true
			}
		}
		if changed {
			_, err = tx.Exec(ctx, "UPDATE readings SET tracks = $2 WHERE id = $1::uuid", source.ReadingID, reading)
			return err
		}
		if fingerprint == "" {
			return nil
		}
		return markBesideUnreadable(ctx, tx, source.ID, index, fingerprint)
	})
}

// markBesideUnreadable hides a track of a file beside the copy, in that file's
// own reading.
func markBesideUnreadable(ctx context.Context, tx pgx.Tx, mediaSourceID string, index int, fingerprint string) error {
	var readingID string
	var position int
	err := tx.QueryRow(ctx, `SELECT r.id::text, track.position - 1
		FROM side_files s JOIN readings r ON r.id = s.reading_id,
			jsonb_array_elements(r.tracks -> 'tracks') WITH ORDINALITY AS track(stored, position)
		WHERE s.media_source_id = $1::uuid AND s.checked_token IS NOT NULL
			AND s.numbers[track.position] = $2 AND track.stored ->> 'Fingerprint' = $3
		FOR UPDATE OF r`, mediaSourceID, index, fingerprint).Scan(&readingID, &position)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE readings SET tracks = jsonb_set(tracks, ARRAY['tracks', $2::text, 'Unreadable'], 'true')
		WHERE id = $1::uuid`, readingID, strconv.Itoa(position))
	return err
}

// nextIndex is the index after the last of streams that are listed as tracks.
// Attachments are not: ffprobe numbers them after the tracks, they are listed
// apart (MediaAttachments), and counting them would leave a gap in the
// MediaStreams a client reads DefaultSubtitleStreamIndex from by position.
func nextIndex(streams []media.MediaStream) int {
	next := 0
	for _, stream := range streams {
		if stream.Type != "Attachment" {
			next = max(next, stream.Index+1)
		}
	}
	return next
}
