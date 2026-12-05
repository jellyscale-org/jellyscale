package collection

import (
	"crypto/sha256"
	"encoding/base64"
)

// Poster is the picture chosen for a film or show: where it is kept and the
// version of its file it was chosen at.
type Poster struct {
	Location, Key, Version string
}

// Digest names the poster in its address. It changes when the picture does. It
// is of the version alone: of a location and key too, a guess of a file's name
// could be checked against it.
func (poster Poster) Digest() string {
	if poster.Key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(poster.Version))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
