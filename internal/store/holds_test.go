package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestALocationHoldsSomethingOnlyWithAFileInIt(t *testing.T) {
	for name, s := range backends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if holds, err := s.Holds(ctx); err != nil || holds {
				t.Fatalf("an empty location holds = %v, %v", holds, err)
			}
			if err := s.Put(ctx, "a/b.bin", strings.NewReader("x")); err != nil {
				t.Fatal(err)
			}
			if holds, err := s.Holds(ctx); err != nil || !holds {
				t.Fatalf("a location with a file holds = %v, %v", holds, err)
			}
			if err := s.Delete(ctx, "a/b.bin"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A disk that is not mounted can leave what the system itself put there.
func TestAFolderWithOnlySystemFoldersHoldsNothing(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	if holds, err := NewPosix(root).Holds(context.Background()); err != nil || holds {
		t.Fatalf("holds = %v, %v", holds, err)
	}
	if holds, err := NewPosix(filepath.Join(root, "gone")).Holds(context.Background()); err == nil || holds {
		t.Fatalf("a folder that is not there holds = %v, %v", holds, err)
	}
}
