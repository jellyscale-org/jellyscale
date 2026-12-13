// The generated client contract reference: reasons, actions, operations
// with their refusals and optional fields, written from the live
// contract a server publishes — never by hand. Regenerate with
// `go run ./tools/conformance docs -target URL`; a test regenerates it
// from the joined contract and fails when the committed file differs.
package main

import (
	"fmt"
	"sort"
	"strings"

	"jellyscale/tools/internal/livecontract"
)

// docsHeader is the generated file's head. It is the one place the suite
// states what it is, in the docs as in its reports.
const docsHeader = "# Client contract reference\n" +
	"\n" +
	"<!-- Generated from a server's live contract, read at the version the target's identity publishes, by tools/conformance. Do not edit by hand: regenerate with `go run ./tools/conformance docs -target URL` against a server. -->\n" +
	"\n" +
	"Generated documentation of the published contract: every reason, action and operation a client can meet, exactly as the server states them. The conformance suite that generates this is an oracle for comparing a client by hand, not a certificate.\n"

// generateDocs renders the client contract reference from one parsed
// live contract.
func generateDocs(doc *livecontract.Document) string {
	var out strings.Builder
	out.WriteString(docsHeader)
	out.WriteString("\n## Reasons\n\n")
	out.WriteString("| Reason | Status | Action | Meaning |\n|---|---:|---|---|\n")
	for _, name := range sortedKeys(doc.Reasons) {
		found := doc.Reasons[name]
		fmt.Fprintf(&out, "| %s | %d | %s | %s |\n", name, found.Status, found.Action, cell(found.Meaning))
	}
	out.WriteString("\n## Actions\n\n")
	out.WriteString("| Action | Meaning |\n|---|---|\n")
	for _, name := range sortedKeys(doc.Actions) {
		fmt.Fprintf(&out, "| %s | %s |\n", name, cell(doc.Actions[name]))
	}
	out.WriteString("\n## Operations\n\n")
	out.WriteString("| Operation | Method | Path | Who may call | Refuses with | Optional fields |\n|---|---|---|---|---|---|\n")
	operations := append([]livecontract.Operation{}, doc.Operations...)
	sort.Slice(operations, func(first, second int) bool { return operations[first].ID < operations[second].ID })
	for index := range operations {
		op := &operations[index]
		refusals := "-"
		if len(op.Refusals) > 0 {
			refusals = strings.Join(op.Refusals, ", ")
		}
		optional := "-"
		if len(op.OptionalFields) > 0 {
			optional = strings.Join(op.OptionalFields, ", ")
		}
		fmt.Fprintf(&out, "| %s | %s | %s | %s | %s | %s |\n",
			op.ID, strings.ToUpper(op.Method), op.Path, op.WhoMayCall, refusals, optional)
	}
	out.WriteString("\nThe full document, schemas included, is the server's contract at `GET /api/{version}/contract` (at the version its identity publishes); this page is its reasons, actions and operations, generated so the two cannot drift apart unnoticed.\n")
	return out.String()
}

// cell escapes one markdown table cell.
func cell(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "|", `\|`), "\n", " ")
}
