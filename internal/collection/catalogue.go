package collection

import (
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"
)

const (
	statePresent = "present"
	stateHeld    = "held"
	stateHidden  = "hidden"
)

// titleData is a title as the database holds it.
type titleData struct {
	Kind, Parent    string
	Name            string
	Year            int // 0 for none.
	NameKey         string
	Label           string
	TMDB, IMDb      string
	Season          int // -1 for none, as are the two below.
	First, Last     int
	LinkedTo        string
	MergedInto      string
	Hidden          bool
	PictureLocation string
	PictureKey      string
	PictureVersion  string
	Wide            WidePicture
}

type title struct {
	ID string
	titleData
	created      int64      // The order titles were made in: the older keeps a join.
	stored       *titleData // As the database holds it; nil for one not written yet.
	wasHidden    bool       // As the scan found it.
	hiddenSince  time.Time  // Zero when not hidden.
	chosenByHand bool       // Manual match overrides displayed name/year on items.
	manualName   string     // Displayed items.name while chosenByHand is true.
	manualYear   int        // Displayed items.year while chosenByHand is true (0 for none).
	displayDirty bool       // items.name/year differs from manualName/manualYear (needs self-heal).
}

// rowData is a stored file as the database holds it.
type rowData struct {
	Title            string
	Location, Key    string
	Token            string
	Size             int64
	Identity         string
	ReadKey          string
	State            string
	Awaited          bool // Hidden, and waited for where it was.
	lostSinceRequest bool
	lostLocation     string
}

type row struct {
	ID string
	rowData
	addedAt          time.Time
	finishedState    string
	finishedLocation string
	changedScan      int64
	stored           *rowData // nil for one not written yet.

	file    *foundFile // The listed video this row took in this scan.
	disc    bool       // The listed video is a disc image or folder.
	renamed bool       // It took a file of the same bytes that reads otherwise.
	// mayStillBeThere marks a file not listed that can't be believed gone.
	mayStillBeThere bool
	// deferredByGrace marks a missing row whose replacing/covering file was
	// deferred by a scheduled scan's grace window. It blocks renames and joins
	// like mayStillBeThere without printing a --gone prompt in waitingLines.
	deferredByGrace bool
	// foundAt is where the row was when the scan started.
	foundAt struct{ location, key string }
}

type place struct{ location, key string }

// note is a report line that is written with the changes of its title.
type note struct{ title, line string }

// catalogue is the collection while a scan decides what changed.
type catalogue struct {
	found            *listing
	titles           map[string]*title
	ordered          []*title // Oldest first.
	rows             []*row
	rowsAt           map[place][]*row
	byIdentity       map[string][]*row
	rowsOf           map[string][]*row // By title.
	index            titleIndex
	notes            []note
	listedPaths      map[place]bool
	scanStarts       map[int64]time.Time
	started          time.Time
	newest           int64
	unsure           int
	trigger          string
	scheduled        bool
	requested        bool
	grace            time.Duration
	pendingFirstSeen map[string]time.Time
	pendingLossSince map[string]time.Time
	pendingKept      map[string]time.Time
	pendingLossKept  map[string]time.Time
	pendingNoted     map[string]bool
	pendingSettled   map[string]bool
	deferredFiles    map[*foundFile]bool
	deferredIdentity map[string]bool
	deferredPaths    map[place]bool
	// nfoWrites is what finish records about NFO files.
	nfoWrites []nfoChange
}

func newCatalogue(started time.Time) *catalogue {
	return &catalogue{
		titles: map[string]*title{}, rowsAt: map[place][]*row{}, byIdentity: map[string][]*row{},
		rowsOf: map[string][]*row{}, index: titleIndex{}, listedPaths: map[place]bool{},
		scanStarts: map[int64]time.Time{}, started: started,
		pendingFirstSeen: map[string]time.Time{}, pendingLossSince: map[string]time.Time{},
		pendingKept: map[string]time.Time{}, pendingLossKept: map[string]time.Time{},
		pendingNoted: map[string]bool{}, pendingSettled: map[string]bool{},
		deferredFiles: map[*foundFile]bool{}, deferredIdentity: map[string]bool{}, deferredPaths: map[place]bool{},
	}
}

func (known *catalogue) addTitle(added *title) {
	known.titles[added.ID] = added
	known.ordered = append(known.ordered, added)
	known.newest = max(known.newest, added.created)
}

func (known *catalogue) addRow(added *row) {
	known.rows = append(known.rows, added)
	known.rowsOf[added.Title] = append(known.rowsOf[added.Title], added)
	if added.Identity != "" {
		known.byIdentity[added.Identity] = append(known.byIdentity[added.Identity], added)
	}
	if added.stored != nil {
		at := place{added.Location, added.Key}
		known.rowsAt[at] = append(known.rowsAt[at], added)
	}
}

// newTitle makes a title, which has no files yet.
func (known *catalogue) newTitle(data titleData) *title {
	made := &title{ID: uuid.NewString(), titleData: data, created: known.newest + 1}
	known.addTitle(made)
	known.index.add(made)
	return made
}

// newRow adds a listed video to a title as a file of its own.
func (known *catalogue) newRow(file *foundFile, titleID string) *row {
	added := &row{ID: uuid.NewString(), addedAt: known.started}
	added.Title = titleID
	known.take(file, added)
	known.addRow(added)
	if added.Identity == "" {
		known.noteBlank(added)
	}
	return added
}

// take gives a row the listed video it is now.
func (known *catalogue) take(file *foundFile, taken *row) {
	taken.file = file
	taken.Location, taken.Key = file.Location, file.Key
	taken.Token, taken.Size, taken.Identity = file.Token, file.Size, file.Identity
	taken.ReadKey, taken.State, taken.Awaited = file.read.key(), statePresent, false
	taken.lostSinceRequest, taken.lostLocation = false, ""
	taken.disc = file.unreadableKind()
}

func (known *catalogue) moveRow(moved *row, to string) {
	known.rowsOf[moved.Title] = slices.DeleteFunc(known.rowsOf[moved.Title], func(other *row) bool { return other == moved })
	moved.Title = to
	known.rowsOf[to] = append(known.rowsOf[to], moved)
}

func (known *catalogue) note(titleID, line string) {
	known.notes = append(known.notes, note{titleID, line})
}

// live are the titles of a kind that no other has taken in, oldest first.
func (known *catalogue) live(kinds ...string) []*title {
	var out []*title
	for _, candidate := range known.ordered {
		if candidate.MergedInto == "" && slices.Contains(kinds, candidate.Kind) {
			out = append(out, candidate)
		}
	}
	return out
}

func (known *catalogue) inScope(candidate *row) bool {
	return known.found.inScope(candidate.Location, candidate.Key)
}

// free says whether a listed video may still take a row.
func (known *catalogue) free(candidate *row) bool {
	return candidate.file == nil && known.inScope(candidate)
}

// isPresent says whether a row's file is there: listed by this scan, or
// present before in a place the scan decides nothing about.
func (known *catalogue) isPresent(candidate *row) bool {
	return candidate.file != nil || !known.inScope(candidate) && candidate.State == statePresent
}

func (known *catalogue) presentRows(rows []*row) []*row {
	var present []*row
	for _, candidate := range rows {
		if known.isPresent(candidate) {
			present = append(present, candidate)
		}
	}
	return present
}

var stateOrder = map[string]int{statePresent: 0, stateHeld: 1, stateHidden: 2}

// byAdded orders rows by when they were added, then by key.
func byAdded(first, second *row) int {
	return cmp.Or(first.addedAt.Compare(second.addedAt), cmp.Compare(first.Key, second.Key), cmp.Compare(first.Location, second.Location))
}

// readKeysAt is what the stored rows at a place read.
func (known *catalogue) readKeysAt(location, key string) []string {
	var keys []string
	for _, candidate := range known.rowsAt[place{location, key}] {
		keys = append(keys, candidate.ReadKey)
	}
	return keys
}

// identityAt is the identity a row at a video's place with its version has: the
// video is unchanged.
func (known *catalogue) identityAt(file *foundFile) (identity string, same bool) {
	for _, candidate := range known.rowsAt[place{file.Location, file.Key}] {
		if candidate.Token == file.Token && candidate.Size == file.Size {
			return candidate.Identity, true
		}
	}
	return "", false
}
