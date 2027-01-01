package collection

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
)

// PictureFile is a picture chosen for a film or show: where it is kept and the
// version of its file it was chosen at.
type PictureFile struct {
	Location, Key, Version string
	// Immutable is a picture the enricher caches in the made location, under a key
	// named by the digest of its bytes. That digest is its Version, not one the
	// store gives its file, so a read does not ask the store for it. A picture
	// beside the films is never immutable, whatever its key.
	Immutable bool
}

// Digest names the picture in its address, "" for none. It changes when the
// picture does. It is of the version alone: of a location and key too, a guess
// of a file's name could be checked against it.
func (file PictureFile) Digest() string {
	if file.Key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(file.Version))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// CopyFolder is where the made location keeps what is made of the picture.
func (file PictureFile) CopyFolder() string {
	sum := sha256.Sum256([]byte(file.Location + "\x00" + file.Key + "\x00" + file.Version))
	return "artwork/" + hex.EncodeToString(sum[:])
}

// CopyKey is the copy of a picture that is beside the films.
func (file PictureFile) CopyKey() string { return file.CopyFolder() + "/original" }

// SizeKey is the picture at a width smaller than its own, in a format.
func (file PictureFile) SizeKey(width int, format string) string {
	return file.CopyFolder() + "/" + strconv.Itoa(width) + "." + format
}

// WidePicture is the wide picture chosen for a film or show, none when zero.
type WidePicture struct {
	PictureFile
	Width, Height int  // As the picture is shown.
	Lettering     bool // Its file's name says it carries the title's lettering.
}
