package finding

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
)

// maxCursor is the longest cursor taken. None given is longer: a sort name and
// the ordering part of a label are bounded.
const maxCursor = 1024

// position is what a cursor says: a place in one sort and order, by the values
// that order a title there and, where a name is one, the rule that made it. It
// gives no access to anything. For filtered lists, Sort carries "<sort>+<hash>"
// so an older server on rollback refuses the cursor rather than continuing
// unfiltered; unfiltered cursors keep Sort unchanged.
type position struct {
	Sort  string `json:"s"`
	Order string `json:"o"`
	Name  string `json:"n,omitempty"` // The sort name.
	Year  int32  `json:"y,omitempty"` // 0 for none.
	Label string `json:"l,omitempty"`
	Added int64  `json:"a,omitempty"`
	Rule  int    `json:"v,omitempty"` // The sort rule of the name.
	Tier  int    `json:"t,omitempty"` // How well a search found the title.
	ID    string `json:"i"`
}

func cursorSort(sort, filter string) string {
	if filter == "" {
		return sort
	}
	return sort + "+" + filter
}

func (at position) encode() (string, error) {
	content, err := json.Marshal(at)
	return base64.RawURLEncoding.EncodeToString(content), err
}

// decode reads a cursor of the sort, order and filter fingerprint asked for.
func decode(cursor, sort, order, filter string) (position, error) {
	var at position
	content, err := base64.RawURLEncoding.DecodeString(cursor)
	if len(cursor) > maxCursor || err != nil || json.Unmarshal(content, &at) != nil {
		return position{}, ErrInvalid
	}
	id, err := uuid.Parse(at.ID)
	// Postgres takes no text with a NUL in it.
	if err != nil || at.Sort != cursorSort(sort, filter) || at.Order != order || strings.ContainsRune(at.Name+at.Label, 0) || at.Tier < 0 || at.Tier > lastTier {
		return position{}, ErrInvalid
	}
	// Only a search says how well it found a title.
	if sort != searchSort && at.Tier != 0 {
		return position{}, ErrInvalid
	}
	// The added order holds no name, so its cursors outlive the name rules.
	if sort != "added" && at.Rule != collection.SortRule {
		return position{}, ErrListChanged
	}
	at.ID = id.String()
	return at, nil
}
