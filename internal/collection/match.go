package collection

import (
	"cmp"
	"slices"
)

// match gives the listed videos the rows that already stand for them, in
// passes: the same place, the same bytes, then a file replaced where it was.
func (known *catalogue) match() {
	known.matchSamePlace()
	known.matchSameBytes()
	known.matchReplacements()
}

// taken are the videos that a row stands for.
func (known *catalogue) taken() map[*foundFile]bool {
	taken := map[*foundFile]bool{}
	for _, candidate := range known.rows {
		if candidate.file != nil {
			taken[candidate.file] = true
		}
	}
	return taken
}

func (known *catalogue) unmatched() []*foundFile {
	taken := known.taken()
	var out []*foundFile
	for _, file := range known.found.files {
		if !taken[file] {
			out = append(out, file)
		}
	}
	return out
}

// freeAt are the free rows at a video's place whose titles are of its kind, a
// present one first.
func (known *catalogue) freeAt(file *foundFile) []*row {
	var out []*row
	for _, candidate := range known.rowsAt[place{file.Location, file.Key}] {
		if known.free(candidate) && known.titles[candidate.Title].Kind == file.read.Kind {
			out = append(out, candidate)
		}
	}
	slices.SortStableFunc(out, func(first, second *row) int { return cmp.Compare(stateOrder[first.State], stateOrder[second.State]) })
	return out
}

// matchSamePlace takes a row at the video's own place with its version or its
// bytes.
func (known *catalogue) matchSamePlace() {
	for _, file := range known.found.files {
		for _, candidate := range known.freeAt(file) {
			if candidate.Token != file.Token && (file.Identity == "" || candidate.Identity != file.Identity) {
				continue
			}
			known.take(file, candidate)
			break
		}
	}
}

// holders are the titles of a kind that have a file with an identity.
func (known *catalogue) holders(identity, kind string) []*title {
	var out []*title
	for _, candidate := range known.byIdentity[identity] {
		holder := known.titles[candidate.Title]
		if holder.Kind == kind && !slices.Contains(out, holder) {
			out = append(out, holder)
		}
	}
	return out
}

// matchSameBytes follows a file that was moved, renamed or copied. Bytes that
// more than one title holds, or a title under another identifier, say nothing.
func (known *catalogue) matchSameBytes() {
	for _, file := range known.unmatched() {
		if file.Identity == "" {
			continue
		}
		holders := known.holders(file.Identity, file.read.Kind)
		switch {
		case len(holders) == 0:
		case len(holders) > 1:
			file.doubt = "its bytes match files of more than one title"
		case file.read.Kind == kindFilm && !identifiersAgree(holders[0].TMDB, holders[0].IMDb, file.read.TMDB, file.read.IMDb) && !known.renamedIDChange(file, holders[0]):
			file.doubt = otherFilm(holders[0])
		default:
			known.followBytes(file, holders[0])
		}
	}
}

// renamedIDChange says whether file is the same film renamed in place to
// change its identifier rather than a copy added beside a file of the old one.
func (known *catalogue) renamedIDChange(file *foundFile, holder *title) bool {
	if file.read.Kind != kindFilm || file.read.Year == 0 || holder.NameKey != file.read.key() || known.waits(holder) {
		return false
	}
	for _, candidate := range known.presentRows(known.rowsOf[holder.ID]) {
		if candidate.file == nil || !identifiersAgree(candidate.file.read.TMDB, candidate.file.read.IMDb, file.read.TMDB, file.read.IMDb) {
			return false
		}
	}
	return slices.ContainsFunc(known.byIdentity[file.Identity], func(candidate *row) bool {
		return candidate.Title == holder.ID && known.free(candidate) && candidate.ReadKey == file.read.key()
	})
}

// followBytes takes a free row with the video's bytes, one that read the same
// first. With none free the video is a copy.
func (known *catalogue) followBytes(file *foundFile, holder *title) {
	var free []*row
	for _, candidate := range known.byIdentity[file.Identity] {
		if candidate.Title == holder.ID && known.free(candidate) {
			free = append(free, candidate)
		}
	}
	if len(free) == 0 {
		known.newRow(file, holder.ID)
		return
	}
	readKey := file.read.key()
	otherKey := func(candidate *row) int {
		if candidate.ReadKey == readKey {
			return 0
		}
		return 1
	}
	best := slices.MinFunc(free, func(first, second *row) int {
		return cmp.Or(cmp.Compare(otherKey(first), otherKey(second)), cmp.Compare(stateOrder[first.State], stateOrder[second.State]), byAdded(first, second))
	})
	best.renamed = best.ReadKey != readKey
	known.take(file, best)
}

// matchReplacements takes a file whose content changed where it is, if its name
// still reads the same: for a film, with a year.
func (known *catalogue) matchReplacements() {
	for _, file := range known.unmatched() {
		if file.read.Kind == kindFilm && file.read.Year == 0 {
			continue
		}
		for _, candidate := range known.freeAt(file) {
			if candidate.ReadKey != file.read.key() {
				continue
			}
			known.take(file, candidate)
			if candidate.Identity == "" && candidate.stored.Identity != "" {
				known.noteBlank(candidate)
			}
			break
		}
	}
}
