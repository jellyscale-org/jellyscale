package people

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxDeviceNameRunes  = 64
	maxAccountNameRunes = 128
	maxEmailRunes       = 254
	maxNonSpacingMarks  = 8

	flagEngland  = "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F"
	flagScotland = "\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F"
	flagWales    = "\U0001F3F4\U000E0067\U000E0062\U000E0077\U000E006C\U000E0073\U000E007F"
)

// isBidiControl reports whether char is a Unicode Bidi_Control character.
func isBidiControl(char rune) bool {
	return char == 0x061C || char == 0x200E || char == 0x200F ||
		(char >= 0x202A && char <= 0x202E) ||
		(char >= 0x2066 && char <= 0x2069)
}

func isUnicodeTag(char rune) bool {
	return char == 0xE0001 || (char >= 0xE0020 && char <= 0xE007F)
}

func isIncompleteTag(char rune) bool {
	return char >= 0xE0020 && char <= 0xE007E
}

// isUnsafeInvisible reports format characters that carry no visible script
// shaping and should be removed from stored and displayed names.
func isUnsafeInvisible(char rune) bool {
	return char == 0x00AD || char == 0x180E || char == 0x200B ||
		(char >= 0x2060 && char <= 0x2064) ||
		char == 0xFEFF ||
		(char >= 0xFFF9 && char <= 0xFFFB) ||
		isUnicodeTag(char)
}

// subdivisionFlagPrefix matches only the three RGI subdivision flag sequences
// so arbitrary tag payloads hidden after U+1F3F4 are still stripped.
func subdivisionFlagPrefix(value string) (string, bool) {
	switch {
	case strings.HasPrefix(value, flagEngland):
		return flagEngland, true
	case strings.HasPrefix(value, flagScotland):
		return flagScotland, true
	case strings.HasPrefix(value, flagWales):
		return flagWales, true
	default:
		return "", false
	}
}

func isLineOrControl(char rune) bool {
	return unicode.Is(unicode.Cc, char) || unicode.Is(unicode.Zl, char) || unicode.Is(unicode.Zp, char)
}

// isNonSpacingMark reports non-spacing and enclosing combining marks (Mn, Me).
// Spacing combining marks (Mc) are not counted toward the stacked-mark cap so
// scripts such as Burmese remain intact.
func isNonSpacingMark(char rune) bool {
	return unicode.Is(unicode.Mn, char) || unicode.Is(unicode.Me, char)
}

func isCombiningMark(char rune) bool {
	return isNonSpacingMark(char) || unicode.Is(unicode.Mc, char)
}

// filterRunes removes unsafe format/bidi runes and excess Mn/Me combining
// marks, and either drops or replaces Cc/Zl/Zp with a single ASCII space.
// Preserved Unicode format characters (Cf) neither act as a base rune nor reset
// the combining-mark counter. Only the three RGI subdivision flags keep tag
// characters; all other Unicode Tag characters are dropped.
func filterRunes(value string, spaceControls bool) string {
	var out strings.Builder
	out.Grow(len(value))
	hasBase := false
	marks := 0
	for i := 0; i < len(value); {
		if flag, ok := subdivisionFlagPrefix(value[i:]); ok {
			out.WriteString(flag)
			i += len(flag)
			hasBase = true
			marks = 0
			continue
		}
		char, size := utf8.DecodeRuneInString(value[i:])
		i += size
		if isLineOrControl(char) {
			if spaceControls {
				out.WriteByte(' ')
				hasBase = false
				marks = 0
			}
			continue
		}
		if isBidiControl(char) || isUnsafeInvisible(char) {
			continue
		}
		if unicode.Is(unicode.Cf, char) {
			out.WriteRune(char)
			continue
		}
		if isNonSpacingMark(char) {
			if !hasBase || marks >= maxNonSpacingMarks {
				continue
			}
			marks++
			out.WriteRune(char)
			continue
		}
		if unicode.Is(unicode.Mc, char) {
			if !hasBase {
				continue
			}
			out.WriteRune(char)
			continue
		}
		out.WriteRune(char)
		if unicode.IsSpace(char) {
			hasBase = false
			marks = 0
		} else {
			hasBase = true
			marks = 0
		}
	}
	return out.String()
}

func trimSpaceAndJoiners(value string) string {
	return strings.TrimFunc(value, func(char rune) bool {
		return unicode.IsSpace(char) || char == 0x200C || char == 0x200D
	})
}

func dropLeadingMarks(value string) string {
	return strings.TrimLeftFunc(value, isCombiningMark)
}

func cutRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	// Dropping trailing non-terminator tag runes keeps a cut inside an RGI
	// subdivision flag from leaving a dangling partial tag sequence.
	return strings.TrimRightFunc(string(runes[:limit]), isIncompleteTag)
}

func cleanText(value string, limit int, spaceControls bool) string {
	return trimSpaceAndJoiners(cutRunes(dropLeadingMarks(trimSpaceAndJoiners(filterRunes(value, spaceControls))), limit))
}

func cleanDeviceName(name string) *string {
	cleaned := cleanText(name, maxDeviceNameRunes, false)
	if cleaned == "" {
		return nil
	}
	return &cleaned
}

func cleanAccountText(value string, limit int) string {
	return cleanText(value, limit, true)
}

// CleanName cleans external name text by replacing line/control characters
// with spaces, removing unsafe invisible and bidi format characters, and
// trimming surrounding whitespace and joiners without truncating.
func CleanName(value string) string {
	return trimSpaceAndJoiners(dropLeadingMarks(trimSpaceAndJoiners(filterRunes(value, true))))
}

// Printable keeps external text from breaking tab-separated columns, driving a
// terminal, reordering adjacent columns, or overflowing across lines while
// keeping ordinary names in every script (including right-to-left) intact.
func Printable(value string) string {
	return filterRunes(value, true)
}
