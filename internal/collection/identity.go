package collection

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"

	"jellyscale/internal/store"
)

const (
	blockSize = 32 << 10
	blocks    = 5
	// readsPerLocation bounds the files of one location read at once.
	readsPerLocation = 8
)

// contentIdentity is what a video is known by: its size and samples of its
// content, so that being sure is not proof. It is empty for a mostly blank file,
// which bytes can't tell from another.
func contentIdentity(ctx context.Context, files store.Store, found video) (string, error) {
	sampled := store.Object{Key: found.Key, Size: found.Size, ETag: found.Token}
	sizes := fmt.Sprint(found.Size)
	if found.Disc {
		// The blocks of the largest stream file; the first of equals.
		sampled = slices.MaxFunc(found.Streams, func(first, second store.Object) int { return cmp.Compare(first.Size, second.Size) })
		var each []string
		for _, stream := range found.Streams {
			each = append(each, fmt.Sprint(stream.Size))
		}
		sizes = strings.Join(each, ",")
	}
	sum, blank, err := sample(ctx, files, sampled)
	if err != nil || blank {
		return "", err
	}
	return "v1:" + sizes + ":" + sum, nil
}

// sample hashes five blocks of a file: the first, the last and those at each
// quarter. A small file is read whole.
func sample(ctx context.Context, files store.Store, object store.Object) (sum string, blank bool, err error) {
	if object.Size == 0 {
		return "", true, nil
	}
	offsets, length := []int64{0}, object.Size
	if object.Size > blocks*blockSize {
		length = blockSize
		offsets = []int64{0, object.Size / 4, object.Size / 2, object.Size / 4 * 3, object.Size - blockSize}
	}
	hash := sha256.New()
	var read [][]byte
	for _, offset := range offsets {
		block, err := files.ReadRange(ctx, object.Key, offset, length, object.ETag)
		if err != nil {
			return "", false, err
		}
		hash.Write(block)
		read = append(read, block)
	}
	inner := read
	if len(read) == blocks {
		inner = read[1 : blocks-1]
	}
	blank = !slices.ContainsFunc(inner, func(block []byte) bool { return !oneByteRepeated(block) })
	return hex.EncodeToString(hash.Sum(nil)), blank, nil
}

func oneByteRepeated(block []byte) bool { return bytes.Count(block, block[:1]) == len(block) }

// identify gives each listed video its identity: that of a row at its place
// with its version, so that an unchanged file is never read, else one read from
// it. A video that can't be read is left for the next scan.
func identify(ctx context.Context, found *listing, locations []Location, known *catalogue) error {
	stores := map[string]store.Store{}
	gates := map[string]chan struct{}{}
	for _, location := range locations {
		stores[location.Name] = location.Files
		gates[location.Name] = make(chan struct{}, readsPerLocation)
	}
	failures := make([]error, len(found.files))
	var reading sync.WaitGroup
	for index, file := range found.files {
		if file.Disc {
			continue
		}
		if identity, same := known.identityAt(file); same {
			file.Identity = identity
			continue
		}
		gate := gates[file.Location]
		gate <- struct{}{}
		reading.Add(1)
		go func() {
			defer reading.Done()
			defer func() { <-gate }()
			file.Identity, failures[index] = contentIdentity(ctx, stores[file.Location], file.video)
		}()
	}
	reading.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var read []*foundFile
	for index, file := range found.files {
		if failures[index] == nil {
			read = append(read, file)
			continue
		}
		found.unreadFiles = append(found.unreadFiles, file)
		found.untouched[file.Location] = append(found.untouched[file.Location], file.Key)
		found.unreadable[file.Location] = append(found.unreadable[file.Location], file.Key)
		found.notes = append(found.notes, fmt.Sprintf("Could not read %s in location %s: %s. It is taken at the next scan.",
			file.Key, file.Location, faultWords(failures[index])))
	}
	found.files = read
	return nil
}
