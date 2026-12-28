package collection

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Films and shows that turn out to be one become one, under the older. Episodes
// never join: a scan partway through a renumbering would join two different
// ones for good.

// sharesIdentifier says that two titles share at least one non-empty identifier.
func sharesIdentifier(first, second *title) bool {
	return first.TMDB != "" && first.TMDB == second.TMDB || first.IMDb != "" && first.IMDb == second.IMDb
}

// filmPartners are the films one may be joined with: of its label, naming no
// different identifier, and either sharing an identifier or sharing a present
// file in the film's own folder (both with a year). Name and year alone never
// join two present films.
func (known *catalogue) filmPartners(film *title) []*title {
	var entries []string
	if film.Year != 0 {
		entries = append(entries, film.NameKey)
	}
	if film.TMDB != "" {
		entries = append(entries, identifierEntry(kindFilm, "tmdb", film.TMDB))
	}
	if film.IMDb != "" {
		entries = append(entries, identifierEntry(kindFilm, "imdb", film.IMDb))
	}
	return slices.DeleteFunc(known.index.find(entries...), func(other *title) bool {
		if other == film || other.Label != film.Label || !titlesAgree(film, other) {
			return true
		}
		if sharesIdentifier(film, other) {
			return film.NameKey != other.NameKey
		}
		return film.Year == 0 || other.Year == 0 || other.NameKey != film.NameKey || !known.shareOwnFilmFolder(film, other)
	})
}

// showPartners are the shows one matches: by name and year (or when neither
// has a year and no third show fits) with agreeing identifiers. An identifier
// alone never joins shows of different names or years.
func (known *catalogue) showPartners(show *title) []*title {
	sameName := known.index.find(showNameEntry(show.Name))
	undated := 0
	for _, other := range sameName {
		if other.Year == 0 {
			undated++
		}
	}
	var partners []*title
	for _, other := range sameName {
		if other.NameKey == show.NameKey && (show.Year != 0 || undated == 2) {
			partners = append(partners, other)
		}
	}
	return slices.DeleteFunc(partners, func(other *title) bool { return other == show || !titlesAgree(show, other) })
}

// ambiguous says that a title could join two that name different identifiers,
// so it is not known which it is.
func ambiguous(partners []*title) bool {
	for index, first := range partners {
		if slices.ContainsFunc(partners[index+1:], func(second *title) bool { return !titlesAgree(first, second) }) {
			return true
		}
	}
	return false
}

func (known *catalogue) joinAll(kind string, partnersOf func(*title) []*title) {
	unsure := map[*title]bool{}
	for _, candidate := range known.live(kind) {
		unsure[candidate] = ambiguous(partnersOf(candidate))
	}
	for _, keeper := range known.live(kind) {
		for keeper.MergedInto == "" && !unsure[keeper] && !known.waits(keeper) {
			partners := partnersOf(keeper)
			var joinable *title
			for _, other := range partners {
				if other.created <= keeper.created || unsure[other] || known.waits(other) {
					continue
				}
				keeperHeld := known.heldByGrace(keeper)
				otherHeld := known.heldByGrace(other)
				if keeperHeld || otherHeld {
					continue
				}
				joinable = other
				break
			}
			if joinable == nil {
				break
			}
			known.markSettled(keeper)
			known.markSettled(joinable)
			known.join(keeper, joinable)
		}
	}
}

// notJoined are the lines about the films and shows that no join takes, at every
// scan while it is so.
func (known *catalogue) notJoined() []string {
	var lines []string
	held := func(kind string, partnersOf func(*title) []*title) {
		for _, candidate := range known.live(kind) {
			if ambiguous(partnersOf(candidate)) {
				lines = append(lines, "Not joined: title "+candidate.ID+" could be one with titles that name different identifiers. Give its files the right identifier.")
			}
		}
	}
	held(kindShow, known.showPartners)
	held(kindFilm, known.filmPartners)
	lines = append(lines, known.sharedIDDifferentNames(kindShow, "folder's")...)
	lines = append(lines, known.sharedIDDifferentNames(kindFilm, "file's")...)
	return lines
}

// sharedIDDifferentNames reports listed films or shows that share an identifier
// while having different names or years, grouping by identifier so the check
// stays linear in the number of titles with IDs.
func (known *catalogue) sharedIDDifferentNames(kind, where string) []string {
	byID := map[string][]*title{}
	for _, candidate := range known.live(kind) {
		if candidate.Hidden {
			continue
		}
		if candidate.TMDB != "" {
			key := "tmdb-" + candidate.TMDB
			byID[key] = append(byID[key], candidate)
		}
		if candidate.IMDb != "" {
			key := "imdb-" + candidate.IMDb
			byID[key] = append(byID[key], candidate)
		}
	}
	type pair struct{ first, second *title }
	var pairs []pair
	seen := map[[2]string]bool{}
	keys := make([]string, 0, len(byID))
	for key := range byID {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		group := byID[key]
		for i, first := range group {
			for _, second := range group[i+1:] {
				if (fold(first.Name) == fold(second.Name) && first.Year == second.Year) || !titlesAgree(first, second) {
					continue
				}
				idPair := [2]string{first.ID, second.ID}
				if seen[idPair] {
					continue
				}
				seen[idPair] = true
				pairs = append(pairs, pair{first, second})
			}
		}
	}
	var lines []string
	for _, p := range pairs {
		var shared []string
		if p.first.TMDB != "" && p.first.TMDB == p.second.TMDB {
			shared = append(shared, "tmdb-"+p.first.TMDB)
		}
		if p.first.IMDb != "" && p.first.IMDb == p.second.IMDb {
			shared = append(shared, "imdb-"+p.first.IMDb)
		}
		lines = append(lines, fmt.Sprintf("Not joined: %s (%s) and %s (%s) share identifier %s, but have different names or years. Both stay listed; check the identifier in each %s name.",
			p.first.ID, filmLabel(p.first), p.second.ID, filmLabel(p.second), strings.Join(shared, ", "), where))
	}
	return lines
}

func filmLabel(film *title) string {
	if film.Year != 0 {
		return fmt.Sprintf("%s, %d", film.Name, film.Year)
	}
	return film.Name
}

// joinConfirmedReplacements continues a previously held or awaited film title
// in its lone same-name replacement once the loss is confirmed, provided that
// replacement was first listed after the title lost its last present file and
// no other namesake was listed before the loss began (ignoring only ones that
// were already hidden before the loss began).
func (known *catalogue) joinConfirmedReplacements() {
	for _, keeper := range known.live(kindFilm) {
		if keeper.Year == 0 || !known.isGone(keeper) {
			continue
		}
		var lostAt int64
		var hasWaiting, hadPresent bool
		for _, r := range known.rowsOf[keeper.ID] {
			if r.stored == nil {
				continue
			}
			switch {
			case r.stored.State == statePresent:
				hadPresent = true
			case r.stored.State == stateHeld || r.stored.Awaited:
				hasWaiting = true
				lostAt = max(lostAt, r.changedScan)
			case r.stored.State == stateHidden:
				lostAt = max(lostAt, r.changedScan)
			}
		}
		lossGraceSince, hadGraceLoss := known.pendingLossSince[keeper.ID]
		if !hasWaiting && !hadGraceLoss {
			continue
		}
		var lostSince time.Time
		lostKnown := true
		switch {
		case hadPresent && hadGraceLoss:
			lostSince = lossGraceSince
		case hadPresent:
			lostSince = known.started
		case lostAt > 0:
			lostSince, lostKnown = known.scanStarts[lostAt]
			if lostKnown && hadGraceLoss && lossGraceSince.Before(lostSince) {
				lostSince = lossGraceSince
			}
		case hadGraceLoss:
			lostSince = lossGraceSince
		default:
			lostKnown = false
		}
		var replacements []*title
		var candidates []*title
		blocked, waiting := false, false
		for _, other := range known.index.find(keeper.NameKey) {
			if other == keeper {
				continue
			}
			// Ignore only namesakes that were already hidden before the loss began;
			// any namesake listed before the loss blocks the join whatever its state now.
			if lostKnown && other.wasHidden && !other.hiddenSince.IsZero() && other.hiddenSince.Before(lostSince) {
				continue
			}
			rows := known.rowsOf[other.ID]
			if len(rows) == 0 {
				continue
			}
			first := slices.MinFunc(rows, byAdded)
			if lostKnown && first.addedAt.Before(lostSince) {
				blocked = true
				continue
			}
			if known.waits(other) {
				waiting = true
				continue
			}
			if other.wasHidden || len(known.presentRows(rows)) == 0 {
				continue
			}
			if !lostKnown {
				candidates = append(candidates, other)
				continue
			}
			replacements = append(replacements, other)
		}
		if !lostKnown {
			if len(candidates) > 0 {
				known.note(keeper.ID, "Confirmed gone title "+keeper.ID+" was not joined with its new namesake: the scan that held its missing file is no longer recorded. Give them the same identifier if they are one film.")
			}
			continue
		}
		if len(replacements) == 0 {
			continue
		}
		switch {
		case blocked:
			known.note(keeper.ID, "Confirmed gone title "+keeper.ID+" was not joined with its new namesake: another title with the same name and year existed before the loss began. Give them the same identifier if they are one film.")
		case waiting:
			known.note(keeper.ID, "Confirmed gone title "+keeper.ID+" was not joined with its new namesake: another title with the same name and year is waiting on a missing file. Give them the same identifier if they are one film.")
		case len(replacements) > 1:
			known.note(keeper.ID, "Confirmed gone title "+keeper.ID+" was not joined with its new namesakes: more than one replacement has the same name and year. Give them the same identifier if they are one film.")
		case !titlesAgree(keeper, replacements[0]):
			known.note(keeper.ID, "Confirmed gone title "+keeper.ID+" was not joined with "+replacements[0].ID+": their identifiers disagree.")
		default:
			keeperHeld := known.heldByGrace(keeper)
			if hadGraceLoss {
				if keeperHeld || known.hasPendingWait(replacements[0]) {
					continue
				}
			} else {
				replacementHeld := known.heldByGrace(replacements[0])
				if keeperHeld || replacementHeld {
					continue
				}
			}
			known.markSettled(keeper)
			known.markSettled(replacements[0])
			known.join(keeper, replacements[0])
		}
	}
}

// join makes two films, or two shows, one. The older keeps its ID, and the
// newer's resolves to it.
func (known *catalogue) join(keeper, joined *title) {
	joined.MergedInto = keeper.ID
	for _, earlier := range known.ordered {
		if earlier.MergedInto == joined.ID {
			earlier.MergedInto = keeper.ID
		}
	}
	keeper.TMDB, keeper.IMDb = cmp.Or(keeper.TMDB, joined.TMDB), cmp.Or(keeper.IMDb, joined.IMDb)
	if keeper.PictureKey == "" {
		keeper.PictureLocation, keeper.PictureKey, keeper.PictureVersion = joined.PictureLocation, joined.PictureKey, joined.PictureVersion
	}
	if keeper.Wide.Key == "" {
		keeper.Wide = joined.Wide
	}
	known.index.add(keeper)
	if keeper.Kind == kindShow {
		known.joinSeasons(keeper, joined)
	}
	for _, moved := range slices.Clone(known.rowsOf[joined.ID]) {
		known.moveRow(moved, keeper.ID)
	}
	known.note(keeper.ID, "Titles "+keeper.ID+" and "+joined.ID+" are one "+keeper.Kind+": "+joined.ID+" is joined into "+keeper.ID+".")
}

// joinSeasons moves the joined show's seasons under the keeper. A season both
// have becomes one; the episodes move as they are.
func (known *catalogue) joinSeasons(keeper, joined *title) {
	for _, season := range known.index.find(childEntry(joined.ID)) {
		kept := slices.IndexFunc(known.childrenOf(keeper), func(other *title) bool { return other.Season == season.Season })
		if kept < 0 {
			season.Parent = keeper.ID
			known.index.add(season)
			continue
		}
		into := known.childrenOf(keeper)[kept]
		for _, episode := range known.childrenOf(season) {
			episode.Parent = into.ID
			known.index.add(episode)
		}
		season.MergedInto = into.ID
	}
}
