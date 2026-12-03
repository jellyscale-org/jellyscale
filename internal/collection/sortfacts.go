package collection

import (
	"context"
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

const fillBatch = 500

// Latin letters readers meet that decomposition leaves outside a to z.
var sortLetters = strings.NewReplacer(
	"ø", "o", "ł", "l", "æ", "ae", "œ", "oe", "ß", "ss", "ẞ", "ss", "ı", "i", "đ", "d", "ð", "d",
	"ħ", "h", "ŧ", "t", "ŋ", "n", "þ", "th", "ə", "e", "ǝ", "e", "ɛ", "e")

// sortFacts is a name as a list sorts it, as people read it, and the letter it
// is found under: #, A to Z, or other.
func sortFacts(name string) (sortName, group string) {
	read := strings.Map(withoutAccents, norm.NFKD.String(strings.ToLower(name)))
	words := strings.Fields(strings.Map(sortRune, sortLetters.Replace(read)))
	sortName = strings.Join(withoutArticle(words), " ")
	if len(sortName) > SortNameBytes {
		// A letter cut in two is dropped.
		sortName = strings.ToValidUTF8(sortName[:SortNameBytes], "")
	}
	return sortName, groupOf(sortName)
}

func withoutAccents(letter rune) rune {
	if letter >= 0x300 && letter <= 0x36f {
		return -1
	}
	return letter
}

// sortRune keeps letters and digits; a sign becomes a space, as does a Latin
// letter that is still not a to z.
func sortRune(letter rune) rune {
	switch {
	case letter == '\'' || letter == '’':
		return -1
	case letter >= 'a' && letter <= 'z':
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
