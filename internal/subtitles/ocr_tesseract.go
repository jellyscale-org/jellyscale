package subtitles

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"jellyscale/internal/mediatool"
)

// PictureReader reads the text of pictures. The server's is Tesseract.
type PictureReader interface {
	// Check says whether pack can be read now. It is asked before the film is
	// read, so that a worker that cannot read a picture does not read a film
	// for nothing.
	Check(pack string) error
	// Read returns the text of each picture, which is a PGM file, in the
	// language of pack, one text for each picture and in their order.
	Read(ctx context.Context, pack string, pictures [][]byte) ([]string, error)
}

const (
	// tesseractMemory is the address space a child may take. One reading a
	// picture holds about 50 MiB.
	tesseractMemory = 1 << 30
	// A run has 10 seconds and 5 more for each megapixel it reads, to bound a
	// run that hangs, not to measure the speed of one: it reads a megapixel in
	// about a tenth of a second.
	tesseractBase          = 10 * time.Second
	tesseractPerMegapixel  = 5 * time.Second
	tesseractStderrToQuote = 300
)

// Tesseract reads pictures with the Tesseract of the server's image. Its zero
// value is that: the binary on the PATH and the packs the image holds, which
// are the only ones it reads (--tessdata-dir), one language to a child. One
// child reads many pictures, in one thread: a list of files is one run.
type Tesseract struct {
	Binary string // Default tesseract.
	Data   string // Default /usr/local/share/tessdata.
}

func (t Tesseract) binary() string {
	if t.Binary == "" {
		return "tesseract"
	}
	return t.Binary
}

func (t Tesseract) data() string {
	if t.Data == "" {
		return "/usr/local/share/tessdata"
	}
	return t.Data
}

func (t Tesseract) Check(pack string) error {
	if _, err := exec.LookPath(t.binary()); err != nil {
		return fmt.Errorf("the text of picture subtitles can't be read: %w", err)
	}
	if _, err := os.Stat(filepath.Join(t.data(), pack+".traineddata")); err != nil {
		return fmt.Errorf("the text of picture subtitles can't be read: no language pack: %w", err)
	}
	return nil
}

func (t Tesseract) Read(ctx context.Context, pack string, pictures [][]byte) ([]string, error) {
	// A folder of the run's own, so that nothing else's files can be named or read.
	dir, err := os.MkdirTemp("", "ocr-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	var list strings.Builder
	var pixels int
	for i, picture := range pictures {
		name := strconv.Itoa(i) + ".pgm"
		if err := os.WriteFile(filepath.Join(dir, name), picture, 0o600); err != nil {
			return nil, err
		}
		list.WriteString(name + "\n")
		pixels += len(picture)
	}
	if err := os.WriteFile(filepath.Join(dir, "list.txt"), []byte(list.String()), 0o600); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, tesseractBase+time.Duration(pixels)*tesseractPerMegapixel/1_000_000)
	defer cancel()
	args := []string{"list.txt", "stdout", "-l", pack, "--oem", "1", "--psm", "6", "--tessdata-dir", t.data()}
	// It writes what it could not make of a picture (a font for its own notes) to the error output with
	// the status 0, so that is no failure.
	res, err := mediatool.Run(ctx, t.binary(), args, mediatool.Options{Dir: dir, Background: true, AddressSpace: tesseractMemory})
	if err != nil {
		stderr := strings.TrimSpace(string(res.Stderr))
		return nil, fmt.Errorf("tesseract: %w: %s", err, stderr[max(0, len(stderr)-tesseractStderrToQuote):])
	}
	// A form feed stands between the texts of two pictures.
	texts := strings.Split(string(res.Stdout), "\f")
	if len(texts) != len(pictures) {
		return nil, fmt.Errorf("tesseract: %d texts for %d pictures", len(texts), len(pictures))
	}
	return texts, nil
}
