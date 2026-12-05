package collection

import (
	"cmp"
	"path"
	"slices"
	"strings"

	"jellyscale/internal/store"
)

// A title's picture is an image kept beside the film or in the show's folder.
// Its place and version are recorded; no bytes are copied and none is made.

// maxPictureBytes is the largest picture chosen: posters are sent as stored, to
// every device that shows a grid of them.
const maxPictureBytes = 10 << 20

const (
	namedAsFile   = iota // <file name>.<image>
	namedAsPoster        // <file name>-poster.<image>
	folderPoster         // poster.<image>
)

type picture struct {
	location        string
	object          store.Object
	rank, extension int
}

func byChoice(first, second picture) int {
	return cmp.Or(cmp.Compare(first.rank, second.rank), cmp.Compare(first.extension, second.extension),
		cmp.Compare(first.location, second.location), cmp.Compare(first.object.Key, second.object.Key))
}

// shelf finds the pictures of the locations a scan listed.
type shelf struct {
	// byName is each image by location and lower-case key.
	byName map[place]store.Object
	// holders are the films and episodes with a listed file in each folder.
	holders map[place]map[string]bool
}

func (known *catalogue) shelf() shelf {
	arranged := shelf{byName: map[place]store.Object{}, holders: map[place]map[string]bool{}}
	for location, images := range known.found.images {
		for key, object := range images {
			arranged.byName[place{location, strings.ToLower(key)}] = object
		}
	}
	for _, candidate := range known.rows {
		if !known.isListed(candidate) {
			continue
		}
		folder := place{candidate.Location, folderOf(candidate.Key)}
		if arranged.holders[folder] == nil {
			arranged.holders[folder] = map[string]bool{}
		}
		arranged.holders[folder][candidate.Title] = true
	}
	return arranged
}

// named are the pictures called name, with any image extension.
func (arranged shelf) named(location, name string, rank int) []picture {
	var out []picture
	for index, extension := range imageExtensions {
		if object, ok := arranged.byName[place{location, strings.ToLower(name + extension)}]; ok {
			out = append(out, picture{location, object, rank, index})
		}
	}
	return out
}

// besideFilm are the pictures kept with one file of a film.
func (arranged shelf) besideFilm(file *row, film string) []picture {
	folder := folderOf(file.Key)
	disc := !isVideo(file.Key) // A disc folder's key is the folder.
	stem := path.Base(file.Key)
	if !disc {
		stem = strings.TrimSuffix(stem, path.Ext(stem))
	}
	out := arranged.named(file.Location, path.Join(folder, stem), namedAsFile)
	out = append(out, arranged.named(file.Location, path.Join(folder, stem+"-poster"), namedAsPoster)...)
	holders := arranged.holders[place{file.Location, folder}]
	if len(holders) == 1 && holders[film] {
		out = append(out, arranged.named(file.Location, path.Join(folder, "poster"), folderPoster)...)
	}
	if disc {
		out = append(out, arranged.named(file.Location, path.Join(file.Key, "poster"), folderPoster)...)
	}
	return out
}

// inShowFolder are the pictures of the folder of a show that holds a file: the
// folder above its season folder, else its own if that bears the show's name.
func (arranged shelf) inShowFolder(file *row, show *title) []picture {
	folder := folderOf(file.Key)
	if _, inSeason := seasonOfFolder(baseOf(folder)); inSeason {
		folder = folderOf(folder)
	} else if fold(parseName(baseOf(folder)).Name) != fold(show.Name) {
		return nil
	}
	if folder == "" {
		return nil
	}
	return arranged.named(file.Location, path.Join(folder, "poster"), folderPoster)
}

// choosePictures records each listed film's and show's picture, and reports the
// ones passed over. A hidden title keeps its picture.
func (known *catalogue) choosePictures() []string {
	arranged := known.shelf()
	var notes []string
	for _, owner := range known.live(kindFilm, kindShow) {
		if owner.Hidden {
			continue
		}
		var candidates []picture
		files := known.rowsOf[owner.ID]
		if owner.Kind == kindShow {
			files = nil
			for _, episode := range known.episodesOf(owner) {
				files = append(files, known.rowsOf[episode.ID]...)
			}
		}
		for _, file := range files {
			switch {
			case !known.isListed(file):
			case owner.Kind == kindShow:
				candidates = append(candidates, arranged.inShowFolder(file, owner)...)
			default:
				candidates = append(candidates, arranged.besideFilm(file, owner.ID)...)
			}
		}
		notes = append(notes, known.choosePicture(owner, candidates)...)
	}
	return notes
}

func (known *catalogue) choosePicture(owner *title, candidates []picture) []string {
	slices.SortFunc(candidates, byChoice)
	candidates = slices.Compact(candidates)
	var tooLarge, usable []picture
	for _, candidate := range candidates {
		if candidate.object.Size > maxPictureBytes {
			tooLarge = append(tooLarge, candidate)
			continue
		}
		usable = append(usable, candidate)
	}
	var lines []string
	for _, large := range tooLarge {
		lines = append(lines, "Picture "+large.object.Key+" is not used: it is larger than 10 MiB.")
	}
	if len(usable) == 0 {
		// The picture kept may be in a location that is only away.
		if owner.PictureKey != "" && (known.pictureGone(owner) || known.pictureTooLarge(owner)) {
			owner.PictureLocation, owner.PictureKey, owner.PictureVersion = "", "", ""
		}
		return lines
	}
	chosen := usable[0]
	owner.PictureLocation, owner.PictureKey, owner.PictureVersion = chosen.location, chosen.object.Key, chosen.object.ETag
	for _, passed := range usable[1:] {
		lines = append(lines, "Picture "+passed.object.Key+" is not used: "+chosen.object.Key+" comes first.")
	}
	return lines
}

// pictureGone says whether a picture's file is gone from a location that
// answered, or the location is no longer declared.
func (known *catalogue) pictureGone(owner *title) bool {
	if !known.found.inScope(owner.PictureLocation, owner.PictureKey) {
		return false
	}
	_, there := known.found.images[owner.PictureLocation][owner.PictureKey]
	return !there
}

// pictureTooLarge says whether a picture's file was found grown past the largest
// picture chosen.
func (known *catalogue) pictureTooLarge(owner *title) bool {
	object, there := known.found.images[owner.PictureLocation][owner.PictureKey]
	return there && object.Size > maxPictureBytes
}
