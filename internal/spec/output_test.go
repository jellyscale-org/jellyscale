package spec

import "testing"

// Prepared renditions encode with a different preset and CRF and store under a prepared spec hash; an older worker
// at output version 13 would drop the Prepared field and write live-encoded segments under the prepared hash, so
// OutputVersion must be above 13.
func TestOutputVersionIsRaisedForPreparedRenditions(t *testing.T) {
	if OutputVersion <= 13 {
		t.Errorf("OutputVersion = %d, want more than 13: a worker that does not know prepared renditions must not claim a prepared job", OutputVersion)
	}
}
