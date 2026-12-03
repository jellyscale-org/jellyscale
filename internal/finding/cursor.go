package finding

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
)

// maxCursor is the longest cursor taken. None given is longer: a sort name and
// the ordering part of a label are bounded.
const maxCursor = 1024

// position is what a cursor says: a place in one sort and order, by the values
// that order a title there. It gives no access to anything.
type position struct {
	Sort  string `json:"s"`
	Order string `json:"o"`
	Name  string `json:"n,omitempty"` // The sort name.
	Year  int32  `json:"y,omitempty"` // 0 for none.
	Label string `json:"l,omitempty"`
	Added int64  `json:"a,omitempty"`
	ID    string `json:"i"`
}

func (at position) encode() (string, error) {
	content, err := json.Marshal(at)
	return base64.RawURLEncoding.EncodeToString(content), err
}

// decode reads a cursor of the sort and order asked for.
func decode(cursor, sort, order string) (position, error) {
	var at position
	content, err := base64.RawURLEncoding.DecodeString(cursor)
	if len(cursor) > maxCursor || err != nil || json.Unmarshal(content, &at) != nil {
		return position{}, ErrInvalid
	}
	id, err := uuid.Parse(at.ID)
	// Postgres takes no text with a NUL in it.
	if err != nil || at.Sort != sort || at.Order != order || strings.ContainsRune(at.Name+at.Label, 0) {
		return position{}, ErrInvalid
	}
	at.ID = id.String()
	return at, nil
}
