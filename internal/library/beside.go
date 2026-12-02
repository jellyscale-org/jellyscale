package library

import (
	"context"
	"path"
	"slices"
	"strings"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// audioExtensions are the sound files read beside a film.
var audioExtensions = []string{".mka", ".ac3", ".eac3", ".dts", ".thd", ".aac", ".m4a", ".flac"}

// maxBesideFiles is the most files beside one video that are listed.
const maxBesideFiles = 128

// Beside is a file kept beside a video. A VobSub pair is its .idx, with the
// .sub as Partner, whose key is empty for any other file.
type Beside struct {
	File, Partner store.Object
}

// BesideKind is "subtitle" or "audio" by a file's name, and "" for one that is
// never listed beside a film.
func BesideKind(key string) string {
	extension := strings.ToLower(path.Ext(key))
	if slices.Contains(audioExtensions, extension) {
		return "audio"
	}
	if _, ok := subtitleCodecs[extension]; ok {
		return "subtitle"
	}
	return ""
}

// IsTextBeside says whether the file is a text subtitle, whose track its name
// says everything about.
func IsTextBeside(key string) bool {
	codec := subtitleCodecs[strings.ToLower(path.Ext(key))]
	return codec != "" && codec != "PGSSUB" && codec != "DVDSUB"
}

// Token is the version of the file, and of its partner on a line of its own.
func (beside Beside) Token() string {
	if beside.Partner.Key == "" {
		return beside.File.ETag
	}
	return beside.File.ETag + "\n" + beside.Partner.ETag
}

// Version names one version of the file by its keys, sizes and versions. It is
// also what a converted track of it is kept under.
func (beside Beside) Version() string {
	combined := beside.File
	combined.Size += beside.Partner.Size
	combined.ETag += beside.Partner.ETag
	return fingerprintOf(combined)
}

// BesideIndex finds the files beside each video of one listing, without looking
// at every file of a folder for every video in it.
type BesideIndex struct {
	// named holds each file under every name a video it is beside could have.
	named map[string][]store.Object
	subs  map[string]store.Object // The .sub files, by key without the extension.
}

// IndexBeside indexes the objects of one listing.
func IndexBeside(objects []store.Object) BesideIndex {
	index := BesideIndex{named: map[string][]store.Object{}, subs: map[string]store.Object{}}
	for _, object := range objects {
		if strings.EqualFold(path.Ext(object.Key), ".sub") {
			index.subs[strings.TrimSuffix(object.Key, path.Ext(object.Key))] = object
		}
		if BesideKind(object.Key) == "" || strings.HasPrefix(path.Base(object.Key), ".") {
			continue
		}
		stem := strings.TrimSuffix(path.Base(object.Key), path.Ext(object.Key))
		for end := len(stem); end > 0; end = strings.LastIndexByte(stem[:end], '.') {
			name := path.Join(path.Dir(object.Key), strings.ToLower(stem[:end]))
			index.named[name] = append(index.named[name], object)
		}
	}
	return index
}

// Of lists the files beside a video in name order, and those past the most
// that are listed. An .idx without its .sub is no track.
func (index BesideIndex) Of(video string) (listed []Beside, unused []string) {
	stem := strings.TrimSuffix(path.Base(video), path.Ext(video))
	for _, object := range index.named[path.Join(path.Dir(video), strings.ToLower(stem))] {
		if _, ok := parseBesideName(video, object.Key); !ok || object.Key == video {
			continue
		}
		beside := Beside{File: object}
		if strings.EqualFold(path.Ext(object.Key), ".idx") {
			sub, paired := index.subs[strings.TrimSuffix(object.Key, path.Ext(object.Key))]
			if !paired {
				continue
			}
			beside.Partner = sub
		}
		listed = append(listed, beside)
	}
	slices.SortFunc(listed, func(first, second Beside) int {
		return strings.Compare(strings.ToLower(first.File.Key), strings.ToLower(second.File.Key))
	})
	for len(listed) > maxBesideFiles {
		unused = append(unused, listed[len(listed)-1].File.Key)
		listed = listed[:len(listed)-1]
	}
	return listed, unused
}

// StatBeside asks the store what a file beside a film, and its partner, are now.
func StatBeside(ctx context.Context, films store.Store, key, partner string) (found Beside, missing string, err error) {
	for _, each := range []struct {
		key  string
		into *store.Object
	}{{key, &found.File}, {partner, &found.Partner}} {
		if each.key == "" {
			continue
		}
		if *each.into, err = films.Stat(ctx, each.key); err != nil {
			return Beside{}, each.key, err
		}
	}
	return found, "", nil
}

// BesideStream is the part of a track that its file and name give.
func BesideStream(video string, beside Beside) media.MediaStream {
	name, _ := parseBesideName(video, beside.File.Key)
	return media.MediaStream{
		IsDefault: name.Default, IsForced: name.Forced, IsHearingImpaired: name.Hears, IsCommentary: name.Commentary,
		IsExternal: true, IsBeside: true, Language: name.Language, Title: name.Title,
		Path: beside.File.Key, Fingerprint: beside.Version(), FileSize: beside.File.Size, FileETag: beside.File.ETag,
		SubPath: beside.Partner.Key, SubSize: beside.Partner.Size, SubETag: beside.Partner.ETag,
	}
}
