package library

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"

	"jellyscale/internal/store"
)

// fingerprintVersion is raised by a build that changes what a fingerprint
// covers. Fingerprints of two versions are never equal, so such a build must
// also fingerprint copies again before it compares them.
const fingerprintVersion = "1"

// errUndescribed is a description that can't be parsed, or a container that has
// none that is read.
var errUndescribed = errors.New("the file's description can't be fingerprinted")

var errOutsideFile = errors.New("a part of the description lies outside the file")

// Unfingerprinted says a film's description can't be fingerprinted, because of
// the file or, when OurLimit is set, because it passes that limit of ours. The
// film is then read in full for each version of its file. It is never a fault
// of a store.
type Unfingerprinted struct {
	OurLimit string
	Cause    error
}

func (undescribed *Unfingerprinted) Error() string { return undescribed.Cause.Error() }
func (undescribed *Unfingerprinted) Unwrap() error { return undescribed.Cause }

// Film is one version of one stored film during one attempt at it. Its
// fingerprint and its facts come from the same reads of its description.
type Film struct {
	films       store.Store
	object      store.Object
	failure     readFailure
	index       boundedFile
	description *mp4Description
	isMP4       bool
	described   bool
	describeErr error
	chapters    *mp4ChapterData
}

// Open prepares one attempt at the film. Every read asks for object's version.
func Open(films store.Store, object store.Object) *Film {
	film := &Film{films: films, object: object}
	film.index = boundedFile{films: films, object: object, failure: &film.failure, readsAhead: true}
	return film
}

// Fingerprint is a hash of everything the file says of itself that a reading
// shows or names a track by. A failure of a store is returned as the store's,
// and a description that can't be fingerprinted as *Unfingerprinted.
func (film *Film) Fingerprint(ctx context.Context) (string, error) {
	hashed := sha256.New()
	kind, err := film.hashDescription(ctx, hashed)
	if failed := film.failure.first(); failed != nil {
		return "", failed
	}
	switch {
	case err == nil:
		return fingerprintVersion + ":" + kind + ":" + hex.EncodeToString(hashed.Sum(nil)), nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case storeFault(err):
		return "", err
	}
	undescribed := &Unfingerprinted{Cause: err}
	var limit interface{ Limit() string }
	if errors.As(err, &limit) {
		undescribed.OurLimit = limit.Limit()
	}
	return "", undescribed
}

func (film *Film) hashDescription(ctx context.Context, into hash.Hash) (string, error) {
	if film.object.Size < 8 {
		return "", errUndescribed
	}
	head, err := film.index.at(ctx, 0, min(headBytes, film.object.Size))
	if err != nil {
		return "", err
	}
	if binary.BigEndian.Uint32(head) == ebmlHeader {
		return "mkv", film.hashMatroska(ctx, into)
	}
	description, isMP4, err := film.mp4Description(ctx)
	if err != nil {
		return "", err
	}
	// A compressed index hides the places of the chapter names from us.
	if !isMP4 || description == nil || inside(description.moov[8:], "cmov") != nil {
		return "", errUndescribed
	}
	chapters, err := film.mp4Chapters(ctx)
	if err != nil {
		return "", err
	}
	hashPart(into, description.moov)
	for _, entry := range chapters.entries {
		hashPart(into, entry.data)
	}
	return "mp4", nil
}

// hashPart adds a part with its length, so that no two lists of parts hash alike.
func hashPart(into hash.Hash, part []byte) {
	into.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
	into.Write(part)
}

func (film *Film) mp4Description(ctx context.Context) (*mp4Description, bool, error) {
	if !film.described {
		film.described = true
		film.description, film.isMP4, film.describeErr = describeMP4(ctx, &film.index)
	}
	return film.description, film.isMP4, film.describeErr
}

// mp4Chapters reads the chapter entries once for the fingerprint and the facts.
func (film *Film) mp4Chapters(ctx context.Context) (*mp4ChapterData, error) {
	if film.chapters != nil {
		return film.chapters, nil
	}
	chapters, err := film.description.readChapters(ctx, film.films, film.object, &film.failure)
	if err != nil {
		return nil, err
	}
	film.chapters = chapters
	return chapters, nil
}
