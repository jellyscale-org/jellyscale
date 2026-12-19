package collection

import (
	"context"
	"errors"
	"path"
	"strings"
	"sync"

	"jellyscale/internal/store"
)

// A title's wide picture is its background, kept beside the film or in the
// show's folder. It is chosen by name as a poster is, and its header is read for
// its width and height.

// wideReads is how many wide pictures a scan reads at once.
const wideReads = 8

// The names of a wide picture, in the order one is chosen by. A landscape
// carries the title's lettering, so any background comes before it.
const (
	fileFanart = iota
	fileBackdrop
	folderFanart
	folderBackdrop
	fileLandscape
	folderLandscape
)

func lettered(candidate picture) bool { return candidate.rank >= fileLandscape }

// wideBesideFilm are the wide pictures kept with one file of a film.
func (arranged shelf) wideBesideFilm(file *row, film string) []picture {
	folder := folderOf(file.Key)
	disc := !isVideo(file.Key) // A disc folder's key is the folder.
	stem := path.Base(file.Key)
	if !disc {
		stem = strings.TrimSuffix(stem, path.Ext(stem))
	}
	stem = path.Join(folder, stem)
	out := arranged.named(file.Location, stem+"-fanart", fileFanart)
	out = append(out, arranged.named(file.Location, stem+"-backdrop", fileBackdrop)...)
	out = append(out, arranged.named(file.Location, stem+"-landscape", fileLandscape)...)
	holders := arranged.holders[place{file.Location, folder}]
	if len(holders) == 1 && holders[film] {
		out = append(out, arranged.wideInFolder(file.Location, folder)...)
	}
	if disc {
		out = append(out, arranged.wideInFolder(file.Location, file.Key)...)
	}
	return out
}

func (arranged shelf) wideInFolder(location, folder string) []picture {
	out := arranged.named(location, path.Join(folder, "fanart"), folderFanart)
	out = append(out, arranged.named(location, path.Join(folder, "backdrop"), folderBackdrop)...)
	return append(out, arranged.named(location, path.Join(folder, "landscape"), folderLandscape)...)
}

func (arranged shelf) wideInShowFolder(file *row, show *title) []picture {
	folder, found := showFolder(file, show)
	if !found {
		return nil
	}
	return arranged.wideInFolder(file.Location, folder)
}

// chooseWidePictures records each listed film's and show's wide picture and
// returns the report's lines. A hidden title keeps its own. Nothing is chosen
// when ctx ends first.
func (known *catalogue) chooseWidePictures(ctx context.Context, locations []Location) ([]string, error) {
	files := map[string]store.Store{}
	for _, location := range locations {
		files[location.Name] = location.Files
	}
	arranged := known.shelf()
	owners := known.live(kindFilm, kindShow)
	lines := make([][]string, len(owners))
	slots := make(chan struct{}, wideReads)
	var working sync.WaitGroup
	for index, owner := range owners {
		if owner.Hidden {
			continue
		}
		candidates := known.candidates(owner, arranged.wideBesideFilm, arranged.wideInShowFolder)
		slots <- struct{}{}
		working.Go(func() {
			defer func() { <-slots }()
			lines[index] = known.chooseWidePicture(ctx, files, owner, candidates)
		})
	}
	working.Wait()
	var notes []string
	for _, each := range lines {
		notes = append(notes, each...)
	}
	return notes, ctx.Err()
}

// chooseWidePicture takes the first candidate that is wider than tall. A
// candidate that could not be read now leaves what is recorded, so that a
// passing fault never moves a title to a lower name.
func (known *catalogue) chooseWidePicture(ctx context.Context, files map[string]store.Store, owner *title, candidates []picture) []string {
	usable, lines := bySize(candidates)
	lost := owner.Wide.Key != "" && known.pictureLost(owner.Wide.Location, owner.Wide.Key)
	for index, candidate := range usable {
		if ctx.Err() != nil {
			return nil
		}
		chosen := WidePicture{PictureFile: PictureFile{Location: candidate.location, Key: candidate.object.Key, Version: candidate.object.ETag},
			Width: owner.Wide.Width, Height: owner.Wide.Height, Lettering: lettered(candidate)}
		if chosen.PictureFile != owner.Wide.PictureFile {
			var err error
			chosen.Width, chosen.Height, err = pictureSize(ctx, files[candidate.location], candidate.object)
			var bad badHeader
			if errors.As(err, &bad) {
				lines = append(lines, "Picture "+candidate.object.Key+" is not used: its width and height could not be read ("+
					bad.cause+"). It is tried again at the next scan.")
				lost = lost || isRecorded(owner, candidate)
				continue
			}
			if err != nil {
				if lost {
					owner.Wide = WidePicture{}
				}
				return append(lines, wideFaultLine(candidate, err))
			}
		}
		if chosen.Width <= chosen.Height {
			lines = append(lines, "Picture "+candidate.object.Key+" is not used: it is not wider than it is tall.")
			lost = lost || isRecorded(owner, candidate)
			continue
		}
		owner.Wide = chosen
		return append(lines, passedOver(candidate, usable[index+1:])...)
	}
	// The picture kept may be in a location that is only away.
	if lost {
		owner.Wide = WidePicture{}
	}
	return lines
}

// isRecorded says whether the candidate is the file of the title's wide picture.
func isRecorded(owner *title, candidate picture) bool {
	return owner.Wide.Location == candidate.location && owner.Wide.Key == candidate.object.Key
}

// passedOver names the pictures behind the chosen one. A landscape left for a
// background is as the operator meant, and gets no line.
func passedOver(chosen picture, rest []picture) []string {
	var lines []string
	for _, passed := range rest {
		if lettered(passed) && !lettered(chosen) {
			continue
		}
		lines = append(lines, "Picture "+passed.object.Key+" is not used: "+chosen.object.Key+" comes first.")
	}
	return lines
}

func wideFaultLine(candidate picture, err error) string {
	if errors.Is(err, store.ErrChanged) || errors.Is(err, store.ErrNotFound) {
		return "Picture " + candidate.object.Key + " changed while it was read. It is read at the next scan."
	}
	return "Picture " + candidate.object.Key + " could not be read in location " + candidate.location + ": " +
		faultWords(err) + ". The title keeps its wide picture until the next scan."
}
