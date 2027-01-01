package subtitles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
)

// MaxFont is the largest font attachment kept. CJK fonts reach tens of MB.
// A variable for tests.
var MaxFont int64 = 64 << 20

// fontTypes are the MIME types jellyfin-web hands to its ASS renderer; it
// ignores any other attachment.
var fontTypes = []string{"application/vnd.ms-opentype", "application/x-truetype-font", "font/otf", "font/ttf", "font/woff", "font/woff2"}

// IsFont says whether a client draws an attachment of this MIME type.
func IsFont(mimeType string) bool { return slices.Contains(fontTypes, mimeType) }

// FontKey names a font in the library's asset store by the hash of its bytes,
// so the fonts that every episode of a season carries are stored once, not
// once per file.
func FontKey(sum string) string { return "fonts/" + sum }

// FontsKey is the object that lists the fonts of one version of a film, as the
// hash of each by attachment index. It is written last, after the fonts, so its
// being there says they all are.
func FontsKey(sourceID, etag string) string {
	return "attachments/" + sourceID + "/" + hashOf(etag) + ".fonts"
}

// ReadFonts returns the hash of each font of src by attachment index, if the
// fonts have been taken out of the film.
func ReadFonts(ctx context.Context, assets store.Store, src media.Source) (map[int]string, bool, error) {
	body, _, err := assets.Open(ctx, FontsKey(src.ID, src.ETag), 0, "")
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer body.Close()
	var listed map[int]string
	// A manifest that doesn't parse counts as missing, so the job replaces it.
	return listed, json.NewDecoder(body).Decode(&listed) == nil, nil
}

// Fonts are the fonts attached to src, by index, with their MIME types.
func Fonts(src media.Source) map[int]string {
	fonts := map[int]string{}
	for _, stream := range src.Streams {
		if stream.Type == "Attachment" && IsFont(stream.MimeType) {
			fonts[stream.Index] = stream.MimeType
		}
	}
	return fonts
}

// FillFonts takes the fonts out of src's file and puts them in the asset store,
// then the object that lists them. One ffmpeg run writes them to
// disk (it maps no frames, so it reads little more than the header), and each
// goes to the store from its file, so no font is held whole in memory. Only a
// worker calls it, through a fonts job. A zero timeout is DefaultTimeout.
func FillFonts(ctx context.Context, src media.Source, films, assets store.Store, timeout time.Duration, log *slog.Logger) error {
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "attachments-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// ffmpeg names an attachment by its position among them.
	args := []string{"-nostdin", "-v", "error"}
	position := 0
	for _, stream := range src.Streams {
		if stream.Type != "Attachment" {
			continue
		}
		if IsFont(stream.MimeType) {
			args = append(args, "-dump_attachment:t:"+strconv.Itoa(position), filepath.Join(dir, strconv.Itoa(stream.Index)))
		}
		position++
	}
	watched := &watchedStore{Store: films}
	input, closeInput, err := watched.input(ctx, src)
	if err != nil {
		return err
	}
	defer closeInput()
	args = append(args, "-i", input, "-map", "0:v:0", "-frames:v", "0", "-f", "null", "-")
	res, err := mediatool.Run(ctx, "ffmpeg", args, mediatool.Options{Background: true})
	out := res.Combined
	kept := map[int]string{}
	switch {
	case (err != nil || len(bytes.TrimSpace(out)) > 0) && watched.failed.Load():
		// The film reached ffmpeg cut short, which says nothing of the film.
		return watched.readError(fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(string(out))))
	case err == nil:
		// Warnings with a zero exit are not a failure: the fonts that were
		// written are good, and one that wasn't is left out like one over the cap.
		for index := range Fonts(src) {
			sum, err := putFont(ctx, assets, filepath.Join(dir, strconv.Itoa(index)))
			if err != nil {
				return err
			}
			if sum == "" {
				log.Warn("font not kept", "index", index)
				continue
			}
			kept[index] = sum
		}
	case mediatool.FileFailure(err):
		// The film's header is what it is, so asking again would only fail
		// again. The film is remembered as having no fonts for as long as this
		// version of it lasts (the key has its ETag), as a file that can't be
		// read is for as long as the file does, and a burn-in draws without them.
		log.Error("the film's fonts can't be taken out", "error", err, "output", strings.TrimSpace(string(out)))
	default:
		return fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(string(out)))
	}
	manifest, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return assets.Put(ctx, FontsKey(src.ID, src.ETag), bytes.NewReader(manifest))
}

// watchedStore watches ffmpeg's read of the film: whether one failed, since
// ffmpeg reports that as it does a film it can't parse, and how far it has come.
type watchedStore struct {
	store.Store
	failed atomic.Bool
	cause  atomic.Pointer[error] // The first read that failed.
	// read is the bytes the store has given, which is how a run that reads the
	// film through the loopback server shows it is working: the kernel counts
	// no read of a socket as one.
	read atomic.Int64
	// opened counts the reads asked of the store: one for each range ffmpeg asks the loopback server for.
	opened atomic.Int64
	// reading counts the reads in flight, and stalledReading is whether one was
	// when progress last found nothing new.
	reading, stalledReading atomic.Int32
}

// progress is the bytes read so far, for mediatool.Options.Progress.
func (w *watchedStore) progress() int64 {
	w.stalledReading.Store(w.reading.Load())
	return w.read.Load()
}

// input is the film as ffmpeg reads it, at the version the job is for.
func (watched *watchedStore) input(ctx context.Context, src media.Source) (string, func(), error) {
	return store.InputWithFailure(ctx, watched, src.Key, src.Size, src.ETag, func(failed error) {
		watched.cause.CompareAndSwap(nil, &failed)
		watched.failed.Store(true)
	})
}

// readError is a run that a failed read of the film spoiled. It carries the
// store's error, so that a file that changed is told apart.
func (watched *watchedStore) readError(run error) error {
	cause := run
	if first := watched.cause.Load(); first != nil {
		cause = *first
	}
	return fmt.Errorf("the film could not be read from the store: %w: %v", cause, run)
}

// spoiled is whether a failed read of the film is why the run under ctx failed. A read that failed only because the
// run's own time limit ended ctx is the limit's doing, not the store's; one the store had already failed stays its.
func (watched *watchedStore) spoiled(ctx context.Context) bool {
	if !watched.failed.Load() {
		return false
	}
	first := watched.cause.Load()
	ours := first != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) &&
		(errors.Is(*first, ctx.Err()) || errors.Is(*first, context.DeadlineExceeded))
	return !ours
}

func (watched *watchedStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := watched.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, store.Object{}, err
	}
	watched.opened.Add(1)
	return &watchedBody{ReadCloser: body, store: watched}, object, nil
}

type watchedBody struct {
	io.ReadCloser
	store *watchedStore
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.store.reading.Add(1)
	n, err := b.ReadCloser.Read(p)
	b.store.reading.Add(-1)
	b.store.read.Add(int64(n))
	return n, err
}

// putFont puts the font in file in the asset store under the hash of its bytes,
// and returns the hash; "" for a file that is
// missing, empty or over MaxFont. The file is read twice and never held whole in memory.
func putFont(ctx context.Context, assets store.Store, path string) (string, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil // ffmpeg exits 0 and writes no file for an attachment with no data.
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil || size == 0 || size > MaxFont {
		return "", err
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	// Put even if an object is there: one cut short sits under the same key, and
	// the key is a hash, so a whole one is the same bytes.
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	return sum, assets.Put(ctx, FontKey(sum), file)
}
