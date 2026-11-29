package collection

import (
	"regexp"
	"strings"
)

var (
	editionWords = regexp.MustCompile(`\b(director'?s cut|extended|unrated|uncut|theatrical|final cut|special edition|redux)\b`)
	partWords    = regexp.MustCompile(`\b(part|pt|cd|disc) ?(\d{1,2})\b`)
	notWords     = regexp.MustCompile(`[^a-z0-9']+`)
)

var editionLabels = map[string]string{
	"director's cut": "Director's Cut", "directors cut": "Director's Cut", "extended": "Extended", "unrated": "Unrated",
	"uncut": "Uncut", "theatrical": "Theatrical", "final cut": "Final Cut", "special edition": "Special Edition", "redux": "Redux",
}

var partLabels = map[string]string{"part": "Part", "pt": "Pt", "cd": "CD", "disc": "Disc"}

func labelWords(text string) string {
	text = strings.ReplaceAll(strings.ToLower(text), "’", "'")
	return notWords.ReplaceAllString(text, " ")
}

// labelIn reads the cut and the part named in what follows a film's year.
func labelIn(after string) string {
	words := labelWords(after)
	var labels []string
	if edition := editionWords.FindString(words); edition != "" {
		labels = append(labels, editionLabels[edition])
	}
	if part := partWords.FindStringSubmatch(words); part != nil {
		labels = append(labels, partLabels[part[1]]+" "+strings.TrimLeft(part[2], "0"))
	}
	return strings.Join(labels, " ")
}

// editionLabel is the label of an {edition-...} tag, which may name any cut.
func editionLabel(edition string) string {
	if known := labelIn(edition); known != "" {
		return known
	}
	return edition
}
