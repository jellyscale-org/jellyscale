package collection

import (
	"bytes"
	"encoding/xml"
	"io"
	"strconv"
	"strings"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// An NFO is the description other media software keeps beside a film or show.
// It is untrusted: only its TMDB and IMDb identifiers are taken, and nothing it
// names is opened.

// nfoFile is the identifiers one NFO gives.
type nfoFile struct {
	TMDB, IMDb string
	// Conflicting says it gives two of one kind.
	Conflicting bool
}

// readNFO reads an NFO whose root element is root, "movie" or "tvshow". A file
// that is not XML, or describes something else, gives nothing and no error. A
// broken one gives an error and nothing read before the fault. encoding/xml
// expands no entity a file declares and fetches nothing.
func readNFO(data []byte, root string) (nfoFile, error) {
	text, err := io.ReadAll(transform.NewReader(bytes.NewReader(data), unicode.BOMOverride(transform.Nop)))
	if err != nil {
		return nfoFile{}, err
	}
	if !bytes.HasPrefix(bytes.TrimSpace(text), []byte("<")) {
		return nfoFile{}, nil
	}
	decoder := xml.NewDecoder(bytes.NewReader(text))
	decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		// The byte order mark has already turned UTF-16 into UTF-8.
		if strings.HasPrefix(strings.ToLower(label), "utf-16") {
			return input, nil
		}
		encoding, err := htmlindex.Get(label)
		if err != nil {
			return nil, err
		}
		return encoding.NewDecoder().Reader(input), nil
	}
	var found nfoFile
	inRoot := false
	for {
		token, err := decoder.Token()
		if err != nil {
			return nfoFile{}, err
		}
		switch element := token.(type) {
		case xml.EndElement:
			// The root's: what follows it, such as a link, is not read.
			if found.Conflicting {
				return nfoFile{Conflicting: true}, nil
			}
			return found, nil
		case xml.StartElement:
			if !inRoot {
				if element.Name.Local != root {
					return nfoFile{}, nil
				}
				inRoot = true
				continue
			}
			kind := idKind(element, root)
			if kind == "" {
				err = decoder.Skip()
			} else {
				var value string
				err = decoder.DecodeElement(&value, &element)
				found.take(kind, value)
			}
			if err != nil {
				return nfoFile{}, err
			}
		}
	}
}

// idKind is which identifier a child of the root holds: "tmdb", "imdb", either
// of which "id" may turn out to be, or "". A show's bare id is a TVDB number.
func idKind(element xml.StartElement, root string) string {
	switch strings.ToLower(element.Name.Local) {
	case "tmdbid":
		return "tmdb"
	case "imdbid", "imdb_id":
		return "imdb"
	case "id":
		if root == "movie" {
			return "imdb"
		}
	case "uniqueid":
		for _, attribute := range element.Attr {
			kind := strings.ToLower(attribute.Value)
			if attribute.Name.Local == "type" && (kind == "tmdb" || kind == "imdb") {
				return kind
			}
		}
	}
	return ""
}

// take records a value that is an identifier of its kind.
func (found *nfoFile) take(kind, value string) {
	held := &found.IMDb
	if kind == "tmdb" {
		held = &found.TMDB
		id, ok := parseTMDBID(value)
		if !ok {
			return
		}
		value = strconv.FormatInt(id, 10)
	} else {
		id, ok := validIMDbID(value)
		if !ok {
			return
		}
		value = id
	}
	if *held != "" && *held != value {
		found.Conflicting = true
	}
	*held = value
}
