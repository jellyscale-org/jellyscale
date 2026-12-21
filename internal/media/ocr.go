package media

import "strings"

// CodecPGS is the codec name ffprobe gives a Blu-ray picture subtitle, the only
// picture subtitle that is read into text. A stored track keeps this name; the
// stream the engine makes of it carries engineImageCodecs' name for it instead.
const CodecPGS = "hdmv_pgs_subtitle"

// ocrPacks maps the ISO 639-3 base code of a language to the Tesseract data pack
// that reads it. Norwegian is one pack for its Bokmål and Nynorsk codes. Every
// pack is a Latin-script one installed in the worker image.
var ocrPacks = map[string]string{
	"eng": "eng", "spa": "spa", "deu": "deu", "fra": "fra", "swe": "swe", "fin": "fin",
	"dan": "dan", "nor": "nor", "nob": "nor", "nno": "nor", "nld": "nld", "ita": "ita", "por": "por",
}

// OCRPack is the data pack that reads the picture subtitle of a film's own file
// with this codec, as a stored track or the engine's stream names it, and this
// language (as Track.Language gives it, with any script or region after the base
// code). ok is false for a file beside the film, any codec but PGS, and a
// language with no pack, which includes an undeclared one: a language is never
// guessed.
func OCRPack(codec, language string, beside bool) (string, bool) {
	base, _, _ := strings.Cut(language, "-")
	pack, found := ocrPacks[base]
	if !found || beside || (codec != CodecPGS && codec != engineImageCodecs[CodecPGS]) {
		return "", false
	}
	return pack, true
}
