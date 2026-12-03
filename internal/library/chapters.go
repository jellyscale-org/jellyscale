package library

import (
	"fmt"
	"math"
	"strconv"

	"jellyscale/internal/media"
)

const maxChapters = 2_000

// ChapterLimit says that chapter text passed one of its own bounds. It is not a
// finding that the file is damaged.
type ChapterLimit struct{ What string }

func (limit *ChapterLimit) Error() string {
	return fmt.Sprintf("chapter text passes jellyscale's limit on %s", limit.What)
}

// Limit names the operator-facing limit for the collection's reading result.
func (limit *ChapterLimit) Limit() string { return limit.What }

type namedChapter struct {
	startMs int64
	name    string
}

func chapterList(chapters []namedChapter) []media.Chapter {
	facts := make([]media.Chapter, 0, len(chapters))
	for _, chapter := range chapters {
		facts = append(facts, chapterFact(chapter))
	}
	return facts
}

func chapterFact(chapter namedChapter) media.Chapter {
	var name *string
	if chapter.name != "" {
		name = &chapter.name
	}
	return media.Chapter{StartMs: chapter.startMs, Name: name}
}

type chapterSet struct {
	byID  map[int]namedChapter
	order []int
}

func (chapters *chapterSet) put(id int, chapter namedChapter) error {
	if _, exists := chapters.byID[id]; exists {
		chapters.byID[id] = chapter
		return nil
	}
	if len(chapters.order) == maxChapters {
		return &ChapterLimit{What: "chapters"}
	}
	if chapters.byID == nil {
		chapters.byID = map[int]namedChapter{}
	}
	chapters.byID[id] = chapter
	chapters.order = append(chapters.order, id)
	return nil
}

func (chapters *chapterSet) list() []media.Chapter {
	facts := make([]media.Chapter, 0, len(chapters.order))
	for _, id := range chapters.order {
		facts = append(facts, chapterFact(chapters.byID[id]))
	}
	return facts
}

// storedChaptersOf is the reading's form: whole milliseconds on the file's
// clock and a null name for an untitled chapter. ffprobe remains the source for
// containers other than MP4. cut says a name was longer than it may be kept.
func storedChaptersOf(parsed ffprobeOutput) (chapters []media.Chapter, cut bool, err error) {
	if len(parsed.Chapters) > maxChapters {
		return nil, false, &ChapterLimit{What: "chapters"}
	}
	facts := make([]namedChapter, 0, len(parsed.Chapters))
	for _, chapter := range parsed.Chapters {
		start, err := strconv.ParseFloat(chapter.StartTime, 64)
		if err != nil || math.IsNaN(start) || math.IsInf(start, 0) || start < 0 {
			continue
		}
		name, nameCut := cleanChapterName(chapter.Tags["title"])
		cut = cut || nameCut
		facts = append(facts, namedChapter{
			startMs: int64(min(start, maxDuration) * 1000),
			name:    name,
		})
	}
	return chapterList(facts), cut, nil
}

// cleanChapterName makes a chapter's name valid text of no more than the name
// limit; cut says a longer one was dropped.
func cleanChapterName(name string) (string, bool) {
	return cutName(name)
}
