package collection

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/unicode/norm"
)

// SortNameBytes bounds a sort name, so that an index entry and a list's cursor
// stay bounded whatever a file is called.
const SortNameBytes = 400

// SortRule numbers the rules that make a sort name. A list's cursor carries it, so
// a change of the rules raises it and ships a migration that empties the sort facts.
const SortRule = 2

const fillBatch = 500

// Latin letters readers meet that decomposition leaves outside a to z.
var sortLetters = strings.NewReplacer(
	"ø", "o", "ł", "l", "æ", "ae", "œ", "oe", "ß", "ss", "ẞ", "ss", "ı", "i", "đ", "d", "ð", "d",
	"ħ", "h", "ŧ", "t", "ŋ", "n", "þ", "th", "ə", "e", "ǝ", "e", "ɛ", "e")

// tatweel only stretches an Arabic word.
const tatweel = '\u0640'

// invisible are the characters that are not seen, such as a soft hyphen, a
// zero-width non-joiner and a variation selector.
var invisible = []*unicode.RangeTable{unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point}

// Decomposing splits the Thai and Lao vowel am in two, and composing does not
// join it again.
var amVowels = strings.NewReplacer("\u0e4d\u0e32", "\u0e33", "\u0ecd\u0eb2", "\u0eb3")

var digitRuns = regexp.MustCompile(`[0-9]+`)

// byValue writes a run of digits so that code-point order is the order of its
// value: how many digits it has without leading zeros, then those digits. A count
// is written as a 9 for each nine in it and then the rest, so that a longer number
// always reads higher.
func byValue(run string) string {
	digits := strings.TrimLeft(run, "0")
	return strings.Repeat("9", len(digits)/9) + strconv.Itoa(len(digits)%9) + digits
}

// sortFacts is a name as a list sorts it, as people read it, and the letter it
// is found under: #, A to Z, or other.
func sortFacts(name string) (sortName, group string) {
	// Lower case again: decomposing a sign such as № gives capitals.
	decomposed := strings.ToLower(norm.NFKD.String(numbersApart(strings.ToLower(name))))
	read := strings.Map(sortRune, sortLetters.Replace(strings.Map(withoutAccents, decomposed)))
	var words []string
	for _, word := range strings.Fields(read) {
		// A mark with no letter or digit to sit on is not part of a name.
		if word = strings.TrimLeftFunc(word, unicode.IsMark); word != "" {
			words = append(words, word)
		}
	}
	sortName = amVowels.Replace(norm.NFC.String(strings.Join(withoutArticle(words), " ")))
	// Before the cut, which then bounds a name of many numbers too.
	sortName = digitRuns.ReplaceAllStringFunc(sortName, byValue)
	if len(sortName) > SortNameBytes {
		// A letter cut in two is dropped.
		sortName = strings.ToValidUTF8(sortName[:SortNameBytes], "")
	}
	return sortName, groupOf(sortName)
}

// numbersApart puts a space where decomposing would join two numbers into one:
// beside a character that reads as digits without being one, such as ½ or ².
// Forms of a digit, such as a full-width one, are digits and still join.
func numbersApart(name string) string {
	var apart strings.Builder
	var afterNumber, afterDigit bool // What the last character that is seen read as and was.
	for _, letter := range name {
		read := strings.Map(sortRune, strings.Map(withoutAccents, norm.NFKD.String(string(letter))))
		if read == "" {
			apart.WriteRune(letter)
			continue
		}
		digit := unicode.IsDigit(letter)
		if afterNumber && isNumeral(rune(read[0])) && !(digit && afterDigit) {
			apart.WriteByte(' ')
		}
		apart.WriteRune(letter)
		afterNumber, afterDigit = isNumeral(rune(read[len(read)-1])), digit
	}
	return apart.String()
}

// isNumeral is a digit that counts by its value in a sort name.
func isNumeral(letter rune) bool {
	return letter >= '0' && letter <= '9'
}

func withoutAccents(letter rune) rune {
	if letter >= 0x300 && letter <= 0x36f {
		return -1
	}
	return letter
}

// sortRune keeps letters, their marks and digits, and removes what is not seen
// as part of a word. A sign becomes a space, as does a Latin letter that is still
// not a to z.
func sortRune(letter rune) rune {
	switch {
	case letter == '\'' || letter == '’' || letter == tatweel || unicode.In(letter, invisible...):
		return -1
	// The Japanese long vowel mark belongs to no script of its own.
	case letter >= 'a' && letter <= 'z' || letter == 'ー' || unicode.IsMark(letter):
		return letter
	case unicode.IsLetter(letter) && unicode.In(letter, unicode.Latin, unicode.Common):
		return ' '
	case unicode.IsLetter(letter) || unicode.IsDigit(letter):
		return letter
	}
	return ' '
}

// withoutArticle drops a leading article. "A" before a single letter is not
// taken for one, so "A.I." keeps it.
func withoutArticle(words []string) []string {
	if len(words) < 2 {
		return words
	}
	switch {
	case words[0] == "the":
		return words[1:]
	case (words[0] == "a" || words[0] == "an") && utf8.RuneCountInString(words[1]) > 1:
		return words[1:]
	}
	return words
}

func groupOf(sortName string) string {
	first, _ := utf8.DecodeRuneInString(sortName)
	switch {
	case sortName == "" || first >= '0' && first <= '9':
		return "#"
	case first >= 'a' && first <= 'z':
		return string(unicode.ToUpper(first))
	}
	return "other"
}

// FillSortFacts writes the sort facts of the films and shows that have none:
// those stored before there were any, or emptied by a change of the rules. Every
// replica may run it at once; a title renamed meanwhile is read again.
func FillSortFacts(ctx context.Context, pool *pgxpool.Pool) error {
	for {
		filled, err := fillSortBatch(ctx, pool)
		if err != nil || filled == 0 {
			return err
		}
	}
}

func fillSortBatch(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	// In the order of their IDs, so that two replicas never deadlock.
	rows, err := pool.Query(ctx, `SELECT id::text, name FROM items
		WHERE kind IN ('film', 'show') AND sort_group IS NULL ORDER BY id LIMIT $1`, fillBatch)
	if err != nil {
		return 0, err
	}
	batch := &pgx.Batch{}
	var id, name string
	_, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error {
		sortName, group := sortFacts(name)
		batch.Queue(`UPDATE items SET sort_name = $3, sort_group = $4
			WHERE id = $1 AND name = $2 AND sort_group IS NULL`, id, name, sortName, group)
		return nil
	})
	if err != nil || batch.Len() == 0 {
		return 0, err
	}
	return batch.Len(), pool.SendBatch(ctx, batch).Close()
}
