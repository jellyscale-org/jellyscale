package collection

import (
	"slices"
	"strings"
)

// Titles follow their files. A row is renamed when it took a file of the same
// bytes whose name reads otherwise. A version is a title's rows of one content.
// Files that merely disagree split nothing, identical bytes are never parted,
// and a split never takes a title's last present file.

// versionsOf groups rows by content, the one added first first. A mostly blank
// file is a version alone.
func versionsOf(rows []*row) [][]*row {
	sorted := slices.SortedStableFunc(slices.Values(rows), byAdded)
	var versions [][]*row
	at := map[string]int{}
	for _, candidate := range sorted {
		index, same := at[candidate.Identity]
		if same && candidate.Identity != "" {
			versions[index] = append(versions[index], candidate)
			continue
		}
		at[candidate.Identity] = len(versions)
		versions = append(versions, []*row{candidate})
	}
	return versions
}

// follower is how a title reads its files' names: key is what a row's name
// reads, and reads says whether that is still the title.
type follower struct {
	key   func(*row) string
	reads func(*row) bool
}

func (follows follower) oneKey(rows []*row) bool {
	return !slices.ContainsFunc(rows, func(candidate *row) bool { return follows.key(candidate) != follows.key(rows[0]) })
}

func (follows follower) renamed(version []*row) bool {
	return follows.oneKey(version) && slices.ContainsFunc(version, func(candidate *row) bool { return candidate.renamed })
}

// keyFrom is the file whose name a title takes, or nil to keep its own: all its
// files that are there read another one, or every version was renamed and none
// reads the title any more. present are the title's files that are there.
func (follows follower) keyFrom(present []*row) *row {
	reading := 0
	for _, candidate := range present {
		if follows.reads(candidate) {
			reading++
		}
	}
	if reading == len(present) {
		return nil
	}
	allRenamed := reading == 0 && !slices.ContainsFunc(versionsOf(present), func(version []*row) bool { return !follows.renamed(version) })
	if !follows.oneKey(present) && !allRenamed {
		return nil
	}
	return firstListed(present)
}

// firstListed is the file added first among those this scan read the name of.
func firstListed(rows []*row) *row {
	for _, candidate := range slices.SortedStableFunc(slices.Values(rows), byAdded) {
		if candidate.file != nil {
			return candidate
		}
	}
	return nil
}

func (known *catalogue) showOf(episode *title) *title {
	return known.titles[known.titles[episode.Parent].Parent]
}

func (known *catalogue) childrenOf(parent *title) []*title {
	return known.index.find(childEntry(parent.ID))
}

func (known *catalogue) episodesOf(show *title) []*title {
	var episodes []*title
	for _, season := range known.childrenOf(show) {
		episodes = append(episodes, known.childrenOf(season)...)
	}
	return episodes
}

// readsTitle says whether a row's name still reads the film or episode.
func (known *catalogue) readsTitle(candidate *row, owner *title) bool {
	if owner.Kind == kindFilm {
		return candidate.ReadKey == owner.NameKey
	}
	if owner.Kind == kindEpisode && candidate.stored != nil && candidate.foundAt.location == candidate.Location && candidate.foundAt.key == candidate.Key && !candidate.renamed {
		// Leave an unchanged episode path on its existing show so pre-upgrade
		// multi-folder shows are not split on scan.
		return candidate.file == nil || (candidate.file.read.Season == owner.Season && candidate.file.read.First == owner.First && candidate.file.read.Last == owner.Last)
	}
	show := known.showOf(owner)
	if candidate.file == nil {
		return candidate.ReadKey == episodeKey(show.NameKey, owner.Season, owner.First, owner.Last)
	}
	read := candidate.file.read
	return matchesShow(read.Show, show) && read.Season == owner.Season && read.First == owner.First && read.Last == owner.Last
}

func (known *catalogue) follows(owner *title) follower {
	return follower{
		key:   func(candidate *row) string { return candidate.ReadKey },
		reads: func(candidate *row) bool { return known.readsTitle(candidate, owner) },
	}
}

// followShows gives each show the name its episodes' files now read.
func (known *catalogue) followShows() {
	for _, show := range known.live(kindShow) {
		var rows []*row
		for _, episode := range known.episodesOf(show) {
			rows = append(rows, known.rowsOf[episode.ID]...)
		}
		present := known.presentRows(rows)
		if len(present) == 0 || known.waits(show) {
			continue
		}
		follows := follower{
			key: func(candidate *row) string { return showKeyOf(candidate.ReadKey) },
			reads: func(candidate *row) bool {
				if candidate.file == nil {
					return showKeyOf(candidate.ReadKey) == show.NameKey
				}
				return matchesShow(candidate.file.read.Show, show)
			},
		}
		from := follows.keyFrom(present)
		if from == nil || known.heldByGrace(show) {
			continue
		}
		known.markSettled(show)
		named := from.file.read.Show
		show.Name, show.Year, show.NameKey = named.Name, named.Year, showKey(named.Name, named.Year)
		if named.TMDB != "" {
			show.TMDB = named.TMDB
		}
		if named.IMDb != "" {
			show.IMDb = named.IMDb
		}
		known.index.add(show)
	}
}

// followTitles has films and episodes take the names their files now read, and
// then lets go of the versions that read another.
func (known *catalogue) followTitles() {
	for _, owner := range known.live(kindFilm, kindEpisode) {
		present := known.presentRows(known.rowsOf[owner.ID])
		if len(present) == 0 || known.waits(owner) {
			continue
		}
		if from := known.follows(owner).keyFrom(present); from != nil && !known.heldByGrace(owner) {
			known.markSettled(owner)
			known.takeName(owner, from.file.read)
		}
	}
	for _, owner := range known.live(kindFilm, kindEpisode) {
		known.splitVersions(owner)
	}
}

// takeName renames a film or an episode. An episode whose new name reads
// another show moves under that one.
func (known *catalogue) takeName(owner *title, read reading) {
	defer known.index.add(owner)
	if owner.Kind == kindFilm {
		owner.Name, owner.Year, owner.Label, owner.NameKey = read.Name, read.Year, read.Label, read.key()
		return
	}
	show := known.showOf(owner)
	if !matchesShow(read.Show, show) {
		show, _ = known.showFor(read.Show)
	}
	owner.Parent = known.seasonOf(show, read.Season).ID
	owner.Season, owner.First, owner.Last = read.Season, read.First, read.Last
	owner.Name, owner.Label = read.Name, read.Label
}

// leavingVersions are the versions that were renamed away from their title, each
// with all its rows. None leaves when that would take the title's last file
// that is there, as when it waits for a file and so keeps its name.
func (known *catalogue) leavingVersions(owner *title) [][]*row {
	follows := known.follows(owner)
	var leaving [][]*row
	taken := 0
	for _, version := range versionsOf(known.rowsOf[owner.ID]) {
		present := known.presentRows(version)
		if len(present) == 0 || !follows.renamed(present) || slices.ContainsFunc(present, follows.reads) || firstListed(present) == nil {
			continue
		}
		leaving = append(leaving, version)
		taken += len(present)
	}
	if taken == len(known.presentRows(known.rowsOf[owner.ID])) {
		return nil
	}
	return leaving
}

// splitVersions moves each version that was renamed away from its title.
// Versions leaving one episode for one name stay together.
func (known *catalogue) splitVersions(owner *title) {
	leaving := known.leavingVersions(owner)
	if len(leaving) == 0 || known.heldByGrace(owner) {
		return
	}
	known.markSettled(owner)
	episodes := map[string]*title{}
	for _, version := range leaving {
		present := known.presentRows(version)
		from := firstListed(present)
		var target *title
		switch {
		case owner.Kind == kindFilm:
			// A renamed version whose identifier still matches its own title
			// stays on it rather than splitting into a second title with the
			// same identifier.
			read := from.file.read
			if (read.TMDB != "" && read.TMDB == owner.TMDB || read.IMDb != "" && read.IMDb == owner.IMDb) &&
				read.Label == owner.Label && identifiersAgree(owner.TMDB, owner.IMDb, read.TMDB, read.IMDb) {
				target = owner
			} else {
				target = known.filmForExcluding(from.file, owner)
			}
		case episodes[from.ReadKey] != nil:
			target = episodes[from.ReadKey]
		default:
			// Never an episode that is there: it may hold other content.
			show, _ := known.showFor(from.file.read.Show)
			target = known.newEpisode(known.seasonOf(show, from.file.read.Season), from.file.read)
			episodes[from.ReadKey] = target
		}
		if target == owner {
			continue
		}
		for _, leaving := range version {
			known.moveRow(leaving, target.ID)
		}
		slices.SortFunc(present, func(first, second *row) int { return strings.Compare(first.Key, second.Key) })
		for _, moved := range present {
			known.note(target.ID, splitLine(moved, owner.ID, target.ID))
		}
	}
}
