//go:build integration

package collection_test

// A disc image or folder can't be read yet, and is still the same title
// wherever it goes: its history depends on the same things as any film's.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"jellyscale/internal/store"
)

const (
	discStream = "/BDMV/STREAM/00000.m2ts"
	discExtra  = "/BDMV/STREAM/00001.m2ts"
)

// identityOf is the stored content identity of the present file at key.
func (deploy *rig) identityOf(key string) string {
	deploy.t.Helper()
	for _, file := range deploy.files() {
		if file.Key == key && file.State == "present" {
			return file.Identity
		}
	}
	deploy.t.Fatalf("no present file at %s; the files: %v", key, deploy.files())
	return ""
}

// renameDiscs gives a disc folder and a disc image new names and years, and has
// them scanned: each is still its title, known by the same content.
func renameDiscs(deploy *rig) []op {
	var folder, image string
	return []op{
		remember("folder", "films", "Old Folder (2001)"),
		remember("image", "films", "Old Image (2001).iso"),
		func(*scenario) {
			folder, image = deploy.identityOf("Old Folder (2001)"), deploy.identityOf("Old Image (2001).iso")
			if folder == "" || image == "" {
				deploy.t.Errorf("the disc folder is known by %q and the image by %q; want both known by their content", folder, image)
			}
		},
		rename("films", "Old Folder (2001)"+discStream, "New Folder (2002)"+discStream),
		rename("films", "Old Folder (2001)"+discExtra, "New Folder (2002)"+discExtra),
		rename("films", "Old Image (2001).iso", "New Image (2002).iso"),
		scanNow(),
		expectSameTitle("folder", "films", "New Folder (2002)"),
		expectSameTitle("image", "films", "New Image (2002).iso"),
		expectTitles(film("New Folder", 2002, "", "", ""), film("New Image", 2002, "", "", "")),
		func(*scenario) {
			if now := deploy.identityOf("New Folder (2002)"); now != folder {
				deploy.t.Errorf("the renamed folder is known by %q; want %q", now, folder)
			}
			if now := deploy.identityOf("New Image (2002).iso"); now != image {
				deploy.t.Errorf("the renamed image is known by %q; want %q", now, image)
			}
		},
	}
}

func TestARenamedDiscFolderOrImageKeepsItsTitle(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	steps := []op{
		put("films", "Old Folder (2001)"+discStream, content("disc-stream", 200_000)),
		put("films", "Old Folder (2001)"+discExtra, content("disc-extra", 4096)),
		put("films", "Old Image (2001).iso", content("disc-image", 200_000)),
		startWorker(),
	}
	runSteps(t, deploy, append(steps, renameDiscs(deploy)...)...)
}

// sampled is the identity the release before films were read gave a file small
// enough to be read whole, whose stream sizes are sizes.
func sampled(sizes string, body []byte) string {
	sum := sha256.Sum256(body)
	return "v1:" + sizes + ":" + hex.EncodeToString(sum[:])
}

func TestAfterAnUpgradeADiscKeepsWhatItIsKnownByAndItsTitle(t *testing.T) {
	deploy := newRig(t)
	films := deploy.disk("films")
	stream, extra, image := content("held-stream", 4096), content("held-extra", 2048), content("held-image", 4096)
	deploy.put("films", "Old Folder (2001)"+discStream, stream)
	deploy.put("films", "Old Folder (2001)"+discExtra, extra)
	deploy.put("films", "Old Image (2001).iso", image)
	pool := deploy.asBeforeReadings()
	stat := func(key string) store.Object {
		object, err := films.remote.Stat(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		return object
	}
	versions := sha256.New()
	for _, key := range []string{"Old Folder (2001)" + discStream, "Old Folder (2001)" + discExtra} {
		object := stat(key)
		fmt.Fprintf(versions, "%s\n%d\n%s\n", key, object.Size, object.ETag)
	}
	folder := store.Object{Size: int64(len(stream) + len(extra)), ETag: hex.EncodeToString(versions.Sum(nil))}
	held := map[string]string{"Old Folder (2001)": sampled("4096,2048", stream), "Old Image (2001).iso": sampled("4096", image)}
	deploy.holdFilm(pool, "Old Folder", "Old Folder (2001)", held["Old Folder (2001)"], folder)
	deploy.holdFilm(pool, "Old Image", "Old Image (2001).iso", held["Old Image (2001).iso"], stat("Old Image (2001).iso"))

	before := map[string]string{}
	for _, file := range deploy.files() {
		before[file.Key] = file.ItemID
	}
	steps := []op{
		startWorker(),
		func(scene *scenario) {
			for key, identity := range held {
				if now := deploy.identityOf(key); now != identity {
					t.Errorf("after the first scan %s is known by %q; want %q, as it was held", key, now, identity)
				}
				if now := scene.presentTitle("films", key); now != before[key] {
					t.Errorf("after the first scan %s is title %s; want %s", key, now, before[key])
				}
			}
		},
	}
	runSteps(t, deploy, append(steps, renameDiscs(deploy)...)...)
}

// A disc image is one file, so its name and place are read as any video's are.
func TestADiscImageIsNamedAndPlacedAsAnyVideoFileIs(t *testing.T) {
	onDiskFilms(t,
		put("films", "Boxed Series (2001)/Season 01/Boxed Series S01E02 Second.iso", content("episode-image", 4096)),
		put("films", "Boxed Film (2001)/Boxed Film (2001).iso", content("film-image", 4096)),
		put("films", "Boxed Film (2001)/Trailers/Boxed Teaser.mkv", content("teaser", 4096)),
		startWorker(),
		expectTitles(episode("Boxed Series", 2001, 1, 2, 2, "", "Second"), film("Boxed Film", 2001, "", "", "")),
		expectLines("Left out Boxed Film (2001)/Trailers/Boxed Teaser.mkv in location films: in an extras folder."),
	)
}

// The same bytes as a plain video can be read, whatever held them before.
func TestAPlainVideoThatTakesADiscsPlaceIsRead(t *testing.T) {
	t.Run("a disc folder's one stream, kept as a file", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		stream := smallFilm(t, ".ts", "red")
		runSteps(t, deploy,
			put("films", "Unpacked (2001)"+discStream, stream),
			startWorker(),
			remember("film", "films", "Unpacked (2001)"),
			remove("films", "Unpacked (2001)"+discStream),
			put("films", "Unpacked (2001).m2ts", stream),
			scanNow(),
			expectSameTitle("film", "films", "Unpacked (2001).m2ts"),
		)
		deploy.awaitRead("films", "Unpacked (2001).m2ts")
	})
	t.Run("an image renamed to the film it is", func(t *testing.T) {
		deploy := newRig(t)
		films := deploy.disk("films")
		deploy.put("films", "Misnamed (2001).iso", smallFilm(t, ".mp4", "blue"))
		worker := deploy.startOn()
		deploy.awaitReading("films", "Misnamed (2001).iso")
		// The disk's own rename keeps the file's version.
		if err := os.Rename(filepath.Join(films.folder, "Misnamed (2001).iso"), filepath.Join(films.folder, "Misnamed (2001).mp4")); err != nil {
			t.Fatal(err)
		}
		deploy.scan(worker)
		deploy.awaitRead("films", "Misnamed (2001).mp4")
	})
}

func TestAHalfCopiedMP4IsNotAVideoAndIsNotTriedAgain(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	whole := madeFilm(t, ".mp4", append(picture("320x180", "8"), "-c:v", "libx264", "-preset", "ultrafast")...)
	deploy.put("films", "Half (2001).mp4", whole[:len(whole)/2])
	deploy.startOn()
	deploy.expectFailed("Half (2001).mp4", "not-a-video")
	if retried := deploy.number("SELECT count(*) FROM readings WHERE retry_at IS NOT NULL OR state = 'waiting'"); retried != 0 {
		t.Errorf("%d readings of it are still to be tried", retried)
	}
}
