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

// isBidiControl reports whether rune r is a Unicode Bidi_Control character.
func isBidiControl(r rune) bool {
	return r == 0x061C || r == 0x200E || r == 0x200F ||
		(r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2066 && r <= 0x2069)
}

// isUnsafeInvisible reports format characters that carry no visible script
// shaping and should be removed from stored and displayed names.
func isUnsafeInvisible(r rune) bool {
	return r == 0x00AD || r == 0x200B ||
		(r >= 0x2060 && r <= 0x2064) ||
		r == 0xFEFF ||
		(r >= 0xFFF9 && r <= 0xFFFB)
}

func isLineOrControl(r rune) bool {
	return unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

// isNonSpacingMark reports non-spacing and enclosing combining marks (Mn, Me).
// Spacing combining marks (Mc) are not counted toward the stacked-mark cap so
// scripts such as Burmese remain intact.
func isNonSpacingMark(r rune) bool {
	return unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r)
}

// filterRunes removes unsafe format/bidi runes and excess Mn/Me combining
// marks, and either drops or replaces Cc/Zl/Zp with a single ASCII space.
func filterRunes(value string, spaceControls bool) string {
	var out strings.Builder
	out.Grow(len(value))
	hasBase := false
	marks := 0
	for _, r := range value {
		if isLineOrControl(r) {
			if spaceControls {
				out.WriteByte(' ')
				hasBase = false
				marks = 0
			}
			continue
		}
		if isBidiControl(r) || isUnsafeInvisible(r) {
			continue
		}
		if isNonSpacingMark(r) {
			if !hasBase || marks >= maxNonSpacingMarks {
				continue
			}
			marks++
			out.WriteRune(r)
			continue
		}
		if unicode.Is(unicode.Mc, r) {
			if !hasBase {
				continue
			}
			out.WriteRune(r)
			continue
		}
		out.WriteRune(r)
		if unicode.IsSpace(r) {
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
	return strings.TrimFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || r == 0x200C || r == 0x200D
	})
}

func cutRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return value
}

func cleanDeviceName(name string) *string {
	cleaned := cutRunes(trimSpaceAndJoiners(filterRunes(name, false)), maxDeviceNameRunes)
	if cleaned == "" {
		return nil
	}
	return &cleaned
}

func cleanAccountText(value string, limit int) string {
	return cutRunes(trimSpaceAndJoiners(filterRunes(value, true)), limit)
}

// Printable keeps external text from breaking tab-separated columns, driving a
// terminal, reordering adjacent columns, or overflowing across lines while
// keeping ordinary names in every script (including right-to-left) intact.
func Printable(value string) string {
	return filterRunes(value, true)
}
