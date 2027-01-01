package config

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"slices"
	"strings"
)

// A fingerprint tells whether two processes declare the same places. It holds
// no secret, and no target can be read back from it.

// MadeFingerprint is the fingerprint of the location for what the server makes.
func (cfg Config) MadeFingerprint() string {
	for _, location := range cfg.Locations {
		if location.Name == cfg.Made {
			return fingerprint(location.target())
		}
	}
	return ""
}

// FilmsFingerprint is the fingerprint of the films locations, names included.
func (cfg Config) FilmsFingerprint() string {
	films := cfg.Films()
	slices.SortFunc(films, func(first, second Location) int { return strings.Compare(first.Name, second.Name) })
	var parts []string
	for _, location := range films {
		parts = append(parts, location.Name, location.target())
	}
	return fingerprint(strings.Join(parts, "\n"))
}

// Films are the locations films are kept in: every one but the made location.
func (cfg Config) Films() []Location {
	return slices.DeleteFunc(slices.Clone(cfg.Locations), func(location Location) bool { return location.Name == cfg.Made })
}

// Prepared names the films locations whose 4K versions are prepared ahead as 1080p SDR renditions.
func (cfg Config) Prepared() []string {
	var names []string
	for _, location := range cfg.Films() {
		if location.PreparesTarget("1080p") {
			names = append(names, location.Name)
		}
	}
	return names
}

// PreparedHDR names the films locations whose HDR versions are prepared ahead as 10-bit HDR renditions up to 4K.
func (cfg Config) PreparedHDR() []string {
	var names []string
	for _, location := range cfg.Films() {
		if location.PreparesTarget("4k-hdr") {
			names = append(names, location.Name)
		}
	}
	return names
}

// ChapterPictured names the films locations whose films are to have chapter pictures.
func (cfg Config) ChapterPictured() []string {
	var names []string
	for _, location := range cfg.Films() {
		if location.MakesChapterPictures() {
			names = append(names, location.Name)
		}
	}
	return names
}

// target says where a location is, one fact to a line.
func (location Location) target() string {
	if location.Kind == "disk" {
		return "disk\n" + location.Path
	}
	host, port, err := net.SplitHostPort(hostAndPort(location.Endpoint))
	if err != nil {
		host, port = location.Endpoint, ""
	}
	return strings.Join([]string{"s3", host, port, location.Bucket, location.Prefix}, "\n")
}

func fingerprint(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
