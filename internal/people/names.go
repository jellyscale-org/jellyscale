package people

import (
	"strings"
	"unicode"
)

const (
	maxDeviceNameRunes  = 64
	maxAccountNameRunes = 128
	maxEmailRunes       = 254
	maxNonSpacingMarks  = 8
)

// isBidiControl reports whether char is a Unicode Bidi_Control character.
func isBidiControl(char rune) bool {
	return char == 0x061C || char == 0x200E || char == 0x200F ||
		(char >= 0x202A && char <= 0x202E) ||
		(char >= 0x2066 && char <= 0x2069)
}

// isUnsafeInvisible reports format characters that carry no visible script
// shaping and should be removed from stored and displayed names.
func isUnsafeInvisible(char rune) bool {
	return char == 0x00AD || char == 0x200B ||
		(char >= 0x2060 && char <= 0x2064) ||
		char == 0xFEFF ||
		(char >= 0xFFF9 && char <= 0xFFFB)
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
// the combining-mark counter.
func filterRunes(value string, spaceControls bool) string {
	var out strings.Builder
	out.Grow(len(value))
	hasBase := false
	marks := 0
	for _, char := range value {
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
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return value
}

func cleanDeviceName(name string) *string {
	cleaned := cutRunes(dropLeadingMarks(trimSpaceAndJoiners(filterRunes(name, false))), maxDeviceNameRunes)
	if cleaned == "" {
		return nil
	}
	return &cleaned
}

func cleanAccountText(value string, limit int) string {
	return cutRunes(dropLeadingMarks(trimSpaceAndJoiners(filterRunes(value, true))), limit)
}

// Printable keeps external text from breaking tab-separated columns, driving a
// terminal, reordering adjacent columns, or overflowing across lines while
// keeping ordinary names in every script (including right-to-left) intact.
func Printable(value string) string {
	return filterRunes(value, true)
}
