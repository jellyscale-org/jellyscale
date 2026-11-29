package store_test

import (
	"context"
	"os"
	"testing"

	"jellyscale/internal/store"
)

// A folder that is there but can't be opened or read serves nothing, so it does
// not answer; one that can, empty or not, does.
func TestADiskLocationAnswersOnlyWhenItsFolderCanBeOpenedAndRead(test *testing.T) {
	rows := []struct {
		name string
		mode os.FileMode
		want string
	}{
		{"an empty folder", 0o755, ""},
		{"no permissions", 0, "permission is denied"},
		{"no permission to read it", 0o300, "permission is denied"},
		{"no permission to open what is in it", 0o400, "permission is denied"},
	}
	for _, row := range rows {
		test.Run(row.name, func(test *testing.T) {
			folder := test.TempDir()
			if err := os.Chmod(folder, row.mode); err != nil {
				test.Fatal(err)
			}
			test.Cleanup(func() {
				if err := os.Chmod(folder, 0o755); err != nil {
					test.Error(err)
				}
			})
			if got := store.NewPosix(folder).Check(context.Background()); got != row.want {
				test.Errorf("a folder with %s answers %q, want %q (this check needs a user that permissions apply to)", row.name, got, row.want)
			}
		})
	}
}
