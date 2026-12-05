package library_test

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// The image subtitle files beside a film are listed by what they say: a .sup
// with its canvas, a VobSub pair at its .idx with the canvas and language the
// .idx writes. Half a pair, and an .idx that is no index, are not tracks.
func TestImageSubtitleFilesBesideAFilmAreListedByWhatTheySay(t *testing.T) {
	dir := t.TempDir()
	cue := testenv.Cue{Start: 1, End: 2, X: 10, Y: 10, W: 100, H: 40}
	idx, sub := testenv.VobSub(720, 480, cue)
	for name, data := range map[string][]byte{
		"film.mkv":            []byte("film"),
		"film.de.sup":         testenv.PGS(1920, 1080, cue),
		"film.fr.idx":         idx,
		"film.fr.sub":         sub,
		"film.lone.sub":       sub,
		"film.alone.idx":      idx,
		"film.not.idx":        []byte("not an index"),
		"film.not.sub":        sub,
		"another film.de.sup": testenv.PGS(1920, 1080, cue),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	films := store.NewPosix(dir)
	nearby, _, err := films.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	own := []media.MediaStream{{Index: 0, Type: "Video"}}
	streams, next, _ := library.ListSidecars(context.Background(), films, store.Object{Key: "film.mkv"}, nearby, own, nil, 0, slog.New(slog.DiscardHandler))
	var listed []string
	for _, stream := range streams[len(own):] {
		listed = append(listed, fmt.Sprintf("%d %s %s %s %dx%d sub=%s image=%v", stream.Index, stream.Path, stream.Codec, stream.Language,
			stream.Width, stream.Height, stream.SubPath, stream.IsImage()))
	}
	// The .idx's own language, "en" (normalized to "eng"), wins over the "fr" of the pair's name.
	want := []string{
		"1 film.de.sup PGSSUB deu 1920x1080 sub= image=true",
		"2 film.fr.idx DVDSUB eng 720x480 sub=film.fr.sub image=true",
	}
	if strings.Join(listed, "\n") != strings.Join(want, "\n") || next != 3 {
		t.Errorf("listed, with the next index %d:\n%s\nwant, with 3:\n%s", next, strings.Join(listed, "\n"), strings.Join(want, "\n"))
	}
}
