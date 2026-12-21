package subtitles

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeTesseract installs a tesseract that answers each picture of its list with the picture's own bytes,
// so that what a test sends is what it gets back. It refuses any command line but the one a read is
// meant to make, and records the folder it ran in. A body replaces the answer.
func fakeTesseract(t *testing.T, pack, body string) (reader Tesseract, ranIn string) {
	t.Helper()
	dir := t.TempDir()
	data := filepath.Join(dir, "tessdata")
	if err := os.Mkdir(data, 0o755); err != nil {
		t.Fatal(err)
	}
	ranIn = filepath.Join(dir, "ran-in")
	if body == "" {
		body = `first=1
while read -r name; do
	[ $first = 1 ] || printf '\f'
	first=0
	cat "$name"
	echo
done < list.txt`
	}
	script := fmt.Sprintf("#!/bin/sh\necho \"$PWD\" > %q\n[ \"$*\" = %q ] || { echo \"run as: $*\" >&2; exit 2; }\n%s\n",
		ranIn, "list.txt stdout -l "+pack+" --oem 1 --psm 6 --tessdata-dir "+data, body)
	binary := filepath.Join(dir, "tesseract")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return Tesseract{Binary: binary, Data: data}, ranIn
}

func folderOf(t *testing.T, ranIn string) string {
	t.Helper()
	b, err := os.ReadFile(ranIn)
	if err != nil {
		t.Fatalf("the reader did not run: %v", err)
	}
	return strings.TrimSpace(string(b))
}

func TestTesseractReadsEachPictureOfAListInOrder(t *testing.T) {
	reader, ranIn := fakeTesseract(t, "spa", "")
	got, err := reader.Read(context.Background(), "spa", [][]byte{[]byte("first"), []byte("second\nline"), []byte("third")})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"first\n", "second\nline\n", "third\n"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("texts = %q, want %q", got, want)
	}
	if _, err := os.Stat(folderOf(t, ranIn)); !os.IsNotExist(err) {
		t.Fatalf("the folder of the run is left behind: %v", err)
	}
}

func TestTesseractRefusesWhatItCouldNotReadAndLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"the program fails", "echo 'no memory for a page' >&2; exit 3", "no memory for a page"},
		{"it answers for fewer pictures", "echo only one", "1 texts for 2 pictures"},
		{"it answers for more pictures", "printf 'a\\fb\\fc\\n'", "3 texts for 2 pictures"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, ranIn := fakeTesseract(t, "eng", tc.body)
			got, err := reader.Read(context.Background(), "eng", [][]byte{[]byte("a"), []byte("b")})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Read = %q, %v; want an error with %q", got, err, tc.want)
			}
			if _, err := os.Stat(folderOf(t, ranIn)); !os.IsNotExist(err) {
				t.Fatalf("the folder of the run is left behind: %v", err)
			}
		})
	}
}

func TestTesseractDoesNotStartForAnEndedContext(t *testing.T) {
	reader, ranIn := fakeTesseract(t, "eng", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := reader.Read(ctx, "eng", [][]byte{[]byte("a")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read = %v, want %v", err, context.Canceled)
	}
	if _, err := os.Stat(ranIn); !os.IsNotExist(err) {
		t.Fatalf("the reader ran: %v", err)
	}
}

func TestTesseractCheckNamesWhatIsMissing(t *testing.T) {
	reader, _ := fakeTesseract(t, "eng", "")
	if err := os.WriteFile(filepath.Join(reader.Data, "eng.traineddata"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reader.Check("eng"); err != nil {
		t.Fatalf("Check(eng) = %v, want a reader that can read it", err)
	}
	if err := reader.Check("fra"); err == nil || !strings.Contains(err.Error(), "fra.traineddata") {
		t.Fatalf("Check(fra) = %v, want the missing pack named", err)
	}
	reader.Binary = filepath.Join(filepath.Dir(reader.Binary), "no-such-tesseract")
	if err := reader.Check("eng"); err == nil || !strings.Contains(err.Error(), "no-such-tesseract") {
		t.Fatalf("Check with no program = %v, want the program named", err)
	}
}

// The image holds the program on its PATH and the packs in one folder; a Tesseract that is not told
// otherwise looks there. The pack asked for is one no image holds, so that what the folder holds on
// the machine that runs this (the image's own, in CI) cannot change the answer.
func TestTesseractLooksWhereTheImageKeepsItsFiles(t *testing.T) {
	reader, _ := fakeTesseract(t, "eng", "")
	t.Setenv("PATH", filepath.Dir(reader.Binary))
	err := Tesseract{}.Check("none")
	if err == nil || !strings.Contains(err.Error(), "/usr/local/share/tessdata/none.traineddata") {
		t.Fatalf("Check = %v, want the program found by its name and the pack looked for in the image's folder", err)
	}
}
