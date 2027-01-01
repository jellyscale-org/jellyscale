package collection

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/watch"
)

// Files is a location as a scan reads it.
type Files interface {
	store.Store
	// Check says in plain words why the location does not answer, or "".
	Check(ctx context.Context) string
}

// Answers says whether there is anything to queue jobs for at the location. One that lists nothing may be a disk that
// is not mounted, which Check does not tell from an empty folder.
func Answers(ctx context.Context, files Files) bool {
	if files.Check(ctx) != "" {
		return false
	}
	holds, err := files.Holds(ctx)
	return err == nil && holds
}

// Location is a declared place films are kept.
type Location struct {
	Name  string
	Files Files
	// Kind is "disk" or "s3". Empty defaults to local disk classification when
	// Path is unset.
	Kind string
	// Path is the mount path for disk locations, probed with watch.ProbeFS to
	// distinguish local filesystems from NAS mounts (SMB/NFS/FUSE/unknown).
	Path string
	// PrepareSubtitles overrides the storage-aware default for proactive
	// background subtitle preparation ("auto", "on", or "off").
	PrepareSubtitles string
	// ReadLimit is how many bytes a second background work may read whole films
	// from the location at, added up over all workers, and 0 for no limit.
	// ReadLimitFor gives it from the setting.
	ReadLimit int64
	// Class is the StorageClass worked out when the process started. Set, no
	// later question about the location looks at a filesystem, which a hung
	// mount would block on with a claim's transaction and turn held.
	Class string
	// ProbeFS and Mounts optionally override watch.ProbeFS and watch.MountsBelow
	// for disk classification.
	ProbeFS func(path string) watch.Capability
	Mounts  func(dir string) ([]string, error)
}

// foundFile is a video a scan lists: a file, or a whole disc folder.
type foundFile struct {
	video
	Location string
	Identity string // Empty for a mostly blank file.
	read     reading
	beside   []library.Beside // The files kept beside it.
	// doubt is why its bytes could not say which title it is.
	doubt string
}

// listing is what the declared locations hold.
type listing struct {
	// readBefore gives what the stored rows at a place read.
	readBefore func(location, key string) []string

	files    []*foundFile
	declared map[string]bool
	answered map[string]bool
	// untouched are the keys, by location, whose rows stay as they are: folders
	// and files that could not be read, and links.
	untouched map[string][]string
	// unreadable distinguishes what could not be read from skipped links.
	unreadable map[string][]string
	// unanswered are the lines about locations that did not answer.
	unanswered []string
	notes      []string
	images     map[string]map[string]store.Object // By location and key.
	nfos       map[place]store.Object             // By location and lower-case key.
	extras     int
	// unreadFiles are the videos that could not be read.
	unreadFiles []*foundFile
}

// listLocations lists every declared location and reads what its names say.
func listLocations(ctx context.Context, locations []Location, readBefore func(location, key string) []string) (*listing, error) {
	found := &listing{
		readBefore: readBefore,
		declared:   map[string]bool{}, answered: map[string]bool{},
		untouched: map[string][]string{}, unreadable: map[string][]string{},
		images: map[string]map[string]store.Object{}, nfos: map[place]store.Object{},
	}
	for _, location := range locations {
		found.declared[location.Name] = true
		objects, skipped, err := location.Files.List(ctx, "")
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			reason := cmp.Or(location.Files.Check(ctx), faultWords(err))
			found.unanswered = append(found.unanswered, unansweredLine(location.Name, reason))
			continue
		}
		found.answered[location.Name] = true
		found.skip(location.Name, skipped)
		found.add(location.Name, objects)
	}
	slices.SortFunc(found.files, func(first, second *foundFile) int {
		return cmp.Or(strings.Compare(first.Key, second.Key), strings.Compare(first.Location, second.Location))
	})
	return found, nil
}

func (found *listing) skip(location string, skipped []store.Skipped) {
	for _, entry := range skipped {
		switch entry.Kind {
		case "link":
			found.notes = append(found.notes, fmt.Sprintf("Skipped link %s in location %s: links are not followed.", entry.Key, location))
		case "unreadable":
			found.notes = append(found.notes, fmt.Sprintf("Folder %s in location %s could not be read: its films are left as they were.", entry.Key, location))
			found.unreadable[location] = append(found.unreadable[location], entry.Key)
		default:
			continue
		}
		found.untouched[location] = append(found.untouched[location], entry.Key)
	}
}

// within says whether key is inside folder.
func within(key, folder string) bool { return strings.HasPrefix(key, folder+"/") }

// isUntouched says whether the rows at key stay as they are. A disc folder's key
// holds keys of its own.
func (found *listing) isUntouched(location, key string) bool {
	return slices.ContainsFunc(found.untouched[location], func(skipped string) bool {
		return skipped == key || within(key, skipped) || within(skipped, key)
	})
}

func (found *listing) isUnreadable(location, key string) bool {
	return slices.ContainsFunc(found.unreadable[location], func(unread string) bool {
		return unread == key || within(key, unread) || within(unread, key)
	})
}

func (found *listing) hasUnreadable(location string) bool {
	return len(found.unreadable[location]) > 0
}

// inScope says whether a scan decides about the rows at key: they are in a
// location that answered, or in one no longer declared.
func (found *listing) inScope(location, key string) bool {
	if !found.declared[location] {
		return true
	}
	return found.answered[location] && !found.isUntouched(location, key)
}

func (found *listing) leftOut(location, key, reason string) {
	found.extras++
	found.notes = append(found.notes, fmt.Sprintf("Left out %s in location %s: %s.", key, location, reason))
}

func (found *listing) notListed(location, key, reason string) {
	found.notes = append(found.notes, fmt.Sprintf("Not listed %s in location %s: %s.", key, location, reason))
}

// add sorts a location's objects into videos, pictures and files left out, and
// reads the videos that are titles.
func (found *listing) add(location string, objects []store.Object) {
	found.images[location] = map[string]store.Object{}
	videos, discs := splitDiscs(objects)
	for _, object := range objects {
		if hasDotPart(object.Key) {
			continue
		}
		if isImage(object.Key) {
			found.images[location][object.Key] = object
		}
		if lower := strings.ToLower(object.Key); strings.HasSuffix(lower, ".nfo") {
			found.nfos[place{location, lower}] = object
		}
	}
	for _, folder := range discs {
		switch {
		case folder.Key == "":
			found.notListed(location, folder.part, "its disc folder is at the location's root, so it has no name")
		case found.isUntouched(location, folder.Key):
		case len(folder.Streams) == 0:
			found.notListed(location, folder.Key, "it has no stream file")
		default:
			videos = append(videos, folder.asVideo())
		}
	}
	var candidates []video
	for _, candidate := range videos {
		switch {
		case hasDotPart(candidate.Key):
			found.leftOut(location, candidate.Key, "a dot file")
		case candidate.Size == 0:
			found.leftOut(location, candidate.Key, "it is empty")
		default:
			candidates = append(candidates, candidate)
		}
	}
	listed := len(found.files)
	found.addTitles(location, candidates)
	found.addBeside(location, objects, found.files[listed:])
}

// addBeside finds the files kept beside each video of a location, from the
// listing that found it. A disc has none.
func (found *listing) addBeside(location string, objects []store.Object, files []*foundFile) {
	index := library.IndexBeside(objects)
	for _, file := range files {
		if file.unreadableKind() {
			continue
		}
		var unused []string
		file.beside, unused = index.Of(file.Key)
		if len(unused) > 0 {
			found.notes = append(found.notes, unusedBesideLine(file.Key, location, len(unused)))
		}
	}
}

// addTitles leaves out the extras and reads the rest.
func (found *listing) addTitles(location string, candidates []video) {
	holders := foldersOfTitles(candidates)
	beside := map[string][]string{}
	for _, candidate := range candidates {
		folder := folderOf(candidate.Key)
		beside[folder] = append(beside[folder], stemOf(candidate))
	}
	var kept []video
	for _, candidate := range candidates {
		folder := folderOf(candidate.Key)
		stem := stemOf(candidate)
		others := slices.DeleteFunc(slices.Clone(beside[folder]), func(other string) bool { return other == stem })
		switch {
		case inExtrasFolder(candidate, holders):
			found.leftOut(location, candidate.Key, "in an extras folder")
		case isExtraName(stem, baseOf(folder), others):
			found.leftOut(location, candidate.Key, "an extra")
		default:
			kept = append(kept, candidate)
		}
	}
	byFolder := map[string][]video{}
	for _, candidate := range kept {
		folder := folderOf(candidate.Key)
		byFolder[folder] = append(byFolder[folder], candidate)
	}
	for _, candidate := range kept {
		folder := folderOf(candidate.Key)
		dedicated := isDedicatedFilmFolder(folder, byFolder[folder])
		read, reason := readVideo(candidate, dedicated, found.readBefore(location, candidate.Key))
		if reason != "" {
			found.notListed(location, candidate.Key, reason)
			continue
		}
		found.files = append(found.files, &foundFile{video: candidate, Location: location, read: read})
	}
}

// isDedicatedFilmFolder reports whether a folder holds a single film: either
// one video, or multiple non-disc, non-episode versions sharing one common
// film name and matching the folder's year.
func isDedicatedFilmFolder(folder string, files []video) bool {
	if len(files) <= 1 {
		return len(files) == 1
	}
	if folder == "" {
		return false
	}
	named := parseName(baseOf(folder))
	if named.Name == "" || named.Year == 0 {
		return false
	}
	var common string
	for _, file := range files {
		if file.Disc {
			return false
		}
		stem := stemOf(file)
		if _, ok := codeOf(stem, baseOf(folder)); ok {
			return false
		}
		own := parseName(stem)
		if own.Name == "" || own.Year != named.Year {
			return false
		}
		folded := fold(own.Name)
		if common == "" {
			common = folded
		} else if folded != common {
			return false
		}
	}
	return common != ""
}

// extrasAt are the places in a video's key where an extras folder is named. One
// at a location's root is not one.
func extrasAt(candidate video) (folders []string, at []int) {
	folders = strings.Split(candidate.Key, "/")
	if !candidate.Disc {
		folders = folders[:len(folders)-1]
	}
	for index := 1; index < len(folders); index++ {
		if isExtrasFolder(folders[index]) {
			at = append(at, index)
		}
	}
	return folders, at
}

// foldersOfTitles are the film folders and show folders: those that hold films
// or episodes, a disc folder, and the folder above a season folder.
func foldersOfTitles(candidates []video) map[string]bool {
	holders := map[string]bool{}
	for _, candidate := range candidates {
		if _, at := extrasAt(candidate); len(at) > 0 {
			continue
		}
		folder := folderOf(candidate.Key)
		if candidate.Disc {
			holders[candidate.Key] = true
			continue
		}
		if isExtraName(stemOf(candidate), baseOf(folder), nil) {
			continue
		}
		holders[folder] = true
		if _, inSeason := seasonOfFolder(baseOf(folder)); inSeason {
			holders[folderOf(folder)] = true
		}
	}
	return holders
}

func inExtrasFolder(candidate video, holders map[string]bool) bool {
	folders, at := extrasAt(candidate)
	return slices.ContainsFunc(at, func(index int) bool { return holders[path.Join(folders[:index]...)] })
}

// faultWords are a store's fault in the operator's words.
func faultWords(err error) string {
	return storeWords(storeReason(err))
}
