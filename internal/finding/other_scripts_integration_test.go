//go:build integration

package finding_test

import "testing"

// A name in a script whose words are written with marks is one word, ordered by
// those marks, and what is not seen in a name does not split it. The names are
// invented.
func TestNamesWrittenWithMarksSortAsOneWord(t *testing.T) {
	deploy := started(t)
	films := []group{
		// A soft hyphen is not seen: "marnock" follows "marnobb".
		{"M", []string{"Marnobb Quay", "Marn­ock Quay"}},
		// The numero sign reads as "no".
		{"N", []string{"№7 Quill Yard"}},
		{"other", []string{
			// Arabic: a hamza stays on its letter; a tatweel and a zero-width
			// non-joiner are not seen.
			"أب 417", "إا 417", "مب 417", "مـت 417", "م‌ث 417",
			// Hindi vowel signs.
			"कमल 417", "काला 417", "दम 417", "दिल 417", "सर 417", "सारा 417",
			// Thai, then Lao: the vowel am comes before the vowel i.
			"กบ 417", "กำ 417", "กิน 417", "ນຳ 417", "ນິ 417",
			// Japanese voiced marks, and the long vowel mark.
			"カサ 417", "ガス 417", "コト 417", "ゴマ 417", "ハシ 417", "バス 417", "ルア 417", "ルー 417",
		}},
	}
	for _, each := range films {
		for _, name := range each.titles {
			deploy.put(name + " (2001).mkv")
		}
	}
	deploy.scan()

	checkLetters(t, deploy, "films", "asc", films)
	checkLetters(t, deploy, "films", "desc", descending(films))
}
