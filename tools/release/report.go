package main

import (
	"fmt"
	"strings"
)

// finding is one thing about the release record itself that was checked.
type finding struct{ name, problem string }

type platformResult struct {
	platform string
	checks   []check
}

func (p platformResult) failed() int {
	failed := 0
	for _, c := range p.checks {
		if c.problem() != "" {
			failed++
		}
	}
	return failed
}

// report is what a verification found, ready to read as Markdown.
type report struct {
	rec       record
	published string // the published image, by digest
	rebuilt   string
	record    []finding
	platforms []platformResult
	skipped   []string // published platforms that were not asked for
}

// failures counts the checks that failed, and all of them.
func (r report) failures() (failed, total int) {
	for _, f := range r.record {
		total++
		if f.problem != "" {
			failed++
		}
	}
	for _, p := range r.platforms {
		total += len(p.checks)
		failed += p.failed()
	}
	return failed, total
}

func (r report) markdown() string {
	var text strings.Builder
	fmt.Fprintf(&text, "### Rebuild equivalence: jellyscale %s\n\n", r.rec.Version)
	fmt.Fprintf(&text, "Commit `%s`. Published `%s`, rebuilt `%s`.\n\n", r.rec.Commit, r.published, r.rebuilt)

	text.WriteString("| Release record | |\n|---|---|\n")
	for _, f := range r.record {
		fmt.Fprintf(&text, "| %s | %s |\n", cell(f.name), verdict(f.problem))
	}

	text.WriteString("\n| Platform | |\n|---|---|\n")
	for _, p := range r.platforms {
		fmt.Fprintf(&text, "| %s | %s |\n", p.platform, verdict(failedCount(p)))
	}
	for _, platform := range r.skipped {
		fmt.Fprintf(&text, "| %s | NOT CHECKED: it was not asked for |\n", platform)
	}

	for _, p := range r.platforms {
		fmt.Fprintf(&text, "\n#### %s\n\n| Check | Published | Rebuilt | |\n|---|---|---|---|\n", p.platform)
		for _, c := range p.checks {
			fmt.Fprintf(&text, "| %s | %s | %s | %s |\n", cell(c.name), shown(c.published), shown(c.rebuilt), verdict(c.problem()))
		}
	}
	text.WriteString("\nEquivalent means the same observable behaviour, not the same bytes: the rebuilt image has a digest of its own.\n")
	return text.String()
}

func failedCount(p platformResult) string {
	if n := p.failed(); n > 0 {
		return fmt.Sprintf("%d of %d checks failed", n, len(p.checks))
	}
	return ""
}

func verdict(problem string) string {
	if problem == "" {
		return "PASS"
	}
	return "FAIL: " + cell(problem)
}

// shown is an observation as a table cell.
func shown(o observation) string {
	switch {
	case o.err != nil:
		return "—"
	case o.value == "":
		return "(nothing)"
	}
	return "`" + strings.ReplaceAll(cell(o.value), "`", "'") + "`"
}

// maxCell is as much of a message as a table cell holds: docker's errors can run to pages.
const maxCell = 400

// cell is text that fits in one cell of a Markdown table.
func cell(text string) string {
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, "|", "/")), " ")
	if runes := []rune(text); len(runes) > maxCell {
		text = string(runes[:maxCell]) + "…"
	}
	return text
}
