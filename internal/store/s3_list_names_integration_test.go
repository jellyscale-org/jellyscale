//go:build integration

package store_test

import (
	"context"
	"slices"
	"testing"
)

// Names a listing could carry wrongly, encoded or not, come back as they were
// stored, from a folder and from both object stores.
func TestAListingGivesOddNamesAsTheyWereStoredOnEveryBackend(test *testing.T) {
	names := []string{"odd/a b.mkv", "odd/a+b.mkv", "odd/100%.mkv", "odd/%41.mkv", "odd/a&b<c>.mkv", "odd/Ünï côde.mkv", "odd/q?#=;.mkv", "odd/tab\tbell\x07.mkv", "odd/deeper folder/c+d e.mkv"}
	for backendName, backend := range backends(test) {
		test.Run(backendName, func(test *testing.T) {
			for _, name := range names {
				putFile(test, backend, name, "x")
			}
			objects, skipped, err := backend.List(context.Background(), "odd")
			if err != nil {
				test.Fatal(err)
			}
			var listed []string
			for _, object := range objects {
				listed = append(listed, object.Key)
			}
			if want := slices.Sorted(slices.Values(names)); !slices.Equal(listed, want) || len(skipped) != 0 {
				test.Errorf("listed %q, skipped %+v; want %q", listed, skipped, want)
			}
			// What was listed can be read under the name it was listed by.
			for _, object := range objects {
				if got := contentOf(test, backend, object.Key); got != "x" {
					test.Errorf("%q reads %q", object.Key, got)
				}
			}
		})
	}
}
