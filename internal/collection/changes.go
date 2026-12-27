package collection

import (
	"cmp"
	"maps"
	"slices"
)

// batchFiles is how many files one transaction writes, each with its title.
const batchFiles = 500

// changes are what is to be written together.
type changes struct {
	titles []*title
	rows   []*row
	notes  []note
}

func (known *catalogue) changes() changes {
	var pending changes
	for _, candidate := range known.ordered {
		if candidate.stored == nil || candidate.titleData != *candidate.stored || candidate.displayDirty {
			pending.titles = append(pending.titles, candidate)
		}
	}
	for _, candidate := range known.rows {
		if candidate.stored == nil || candidate.rowData != *candidate.stored {
			pending.rows = append(pending.rows, candidate)
		}
	}
	pending.notes = known.notes
	return pending
}

// groups joins the IDs of titles that must be written together.
type groups map[string]string

func (joined groups) of(id string) string {
	parent, ok := joined[id]
	if !ok || parent == id {
		return id
	}
	root := joined.of(parent)
	joined[id] = root
	return root
}

func (joined groups) union(first, second string) {
	if first != "" && second != "" {
		joined[joined.of(first)] = joined.of(second)
	}
}

// related puts a title with those it gives rows to or takes them from, with
// those it is joined with, and with a new or changed season or show.
func (pending changes) related() groups {
	together := groups{}
	for _, changed := range pending.rows {
		if changed.stored != nil {
			together.union(changed.stored.Title, changed.Title)
		}
	}
	for _, changed := range pending.titles {
		if changed.stored == nil || changed.stored.Parent != changed.Parent {
			together.union(changed.ID, changed.Parent)
		}
		if changed.stored != nil && changed.stored.Parent != changed.Parent {
			together.union(changed.ID, changed.stored.Parent)
		}
		if changed.stored == nil || changed.stored.MergedInto != changed.MergedInto {
			together.union(changed.ID, changed.MergedInto)
		}
	}
	return together
}

// batches splits the changes into transactions of about batchFiles files, in key
// order. A title, its rows and any title split from or joined with it are in
// one, so that a scan that stops never records a rename without acting on it.
func (pending changes) batches() []changes {
	together := pending.related()
	units := map[string]*changes{}
	unit := func(id string) *changes {
		root := together.of(id)
		if units[root] == nil {
			units[root] = &changes{}
		}
		return units[root]
	}
	for _, changed := range pending.titles {
		into := unit(changed.ID)
		into.titles = append(into.titles, changed)
	}
	for _, changed := range pending.rows {
		into := unit(changed.Title)
		into.rows = append(into.rows, changed)
	}
	for _, line := range pending.notes {
		into := unit(line.title)
		into.notes = append(into.notes, line)
	}
	byKey := func(first, second *row) int {
		return cmp.Or(cmp.Compare(first.Key, second.Key), cmp.Compare(first.Location, second.Location))
	}
	ordered := slices.Collect(maps.Values(units))
	for _, each := range ordered {
		slices.SortFunc(each.rows, byKey)
	}
	// Those with no file of their own come first.
	slices.SortStableFunc(ordered, func(first, second *changes) int {
		if len(first.rows) == 0 || len(second.rows) == 0 {
			return cmp.Compare(len(first.rows), len(second.rows))
		}
		return byKey(first.rows[0], second.rows[0])
	})
	var batches []changes
	var batch changes
	for _, each := range ordered {
		if len(batch.rows) > 0 && len(batch.rows)+len(each.rows) > batchFiles {
			batches = append(batches, batch)
			batch = changes{}
		}
		batch.titles = append(batch.titles, each.titles...)
		batch.rows = append(batch.rows, each.rows...)
		batch.notes = append(batch.notes, each.notes...)
	}
	if len(batch.titles) > 0 || len(batch.rows) > 0 || len(batch.notes) > 0 {
		batches = append(batches, batch)
	}
	return batches
}
