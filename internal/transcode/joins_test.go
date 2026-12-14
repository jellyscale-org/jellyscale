package transcode

import (
	"testing"

	playback "jellyscale/internal/spec"
)

// Only a refusal that real joining capacity could change is waited on: a film
// no machine can hold, a remembered failure, a slow store, a mismatch or a
// budget no worker has are not a reason to wait for one.
func TestOnlyAPlacementAJoinCanGiveIsWaitedOn(t *testing.T) {
	for _, each := range []struct {
		reason string
		want   bool
	}{
		{playback.NoWorkerRunning, true},
		{playback.NoWorkerOfThisOutputVersion, true},
		{playback.NoWorkerWithFreeCores, true},
		{playback.NoWorkerWithFreeMemory, true},
		{playback.NoWorkerWithFreeScratch, true},
		{playback.WorkersAtCopyBound, true},
		{playback.NoWorkerHoldsIt, false},
		{playback.NoWorkerHasTheMemory, false},
		{playback.NoWorkerHasTheScratch, false},
		{playback.JobNotPriced, false},
		{playback.StoreCannotKeepUp, false},
		{playback.RememberedFailure, false},
		{playback.TranscodeStoreMismatch, false},
		{"", false},
	} {
		if got := waitableAdmission(each.reason); got != each.want {
			t.Errorf("waitableAdmission(%q) = %v, want %v", each.reason, got, each.want)
		}
	}
}
