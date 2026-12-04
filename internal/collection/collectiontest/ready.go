// Package collectiontest puts a collection in the states another domain's
// checks need and the server can't be made to hold still: a version waiting to
// be read, or a copy being checked. Collection owns the rows it changes.
package collectiontest

import (
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Unread puts the version of the copy at key back to waiting to be read, as a
// new film's is. Only a check with no worker running keeps it so.
func Unread(t *testing.T, database, key string) {
	t.Helper()
	changeOne(t, database, `UPDATE readings SET state = 'waiting'
		WHERE id = (SELECT reading_id FROM media_sources WHERE store_key = $1)`, key)
}

// BeingChecked marks the copy at key as being checked, as a copy seen with
// another version of its file is. Only a check with no worker running keeps it so.
func BeingChecked(t *testing.T, database, key string) {
	t.Helper()
	changeOne(t, database, `UPDATE media_sources SET checked_token = NULL WHERE store_key = $1`, key)
}

func changeOne(t *testing.T, database, statement, key string) {
	t.Helper()
	if got := servertest.CountRows(t, database, "WITH changed AS ("+statement+" RETURNING 1) SELECT count(*) FROM changed", key); got != 1 {
		t.Fatalf("%s changed %d rows for %q, want 1", statement, got, key)
	}
}
