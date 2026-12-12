// The generated client contract reference: reasons, actions, operations
// with their refusals and optional fields, written from the contract JSON
// a server published — never by hand. Regenerate with
// `go run ./tools/conformance docs -target URL`; a test regenerates from
// the joined contract and fails when the committed file differs.
package main

import (
	"fmt"
	"strings"
)

// docsHeader is the generated file's head. It is the one place the suite
// states what it is, in the docs as in its reports.
const docsHeader = "# Client contract reference\n" +
	"\n" +
	"<!-- Generated from a server's live contract (GET /api/v1/contract) by tools/conformance. Do not edit by hand: regenerate with `go run ./tools/conformance docs -target URL` against a server. -->\n" +
	"\n" +
	"Generated documentation of the published contract: every reason, action and operation a client can meet, exactly as the server states them. The conformance suite that generates this is an oracle for comparing a client by hand, not a certificate.\n"

// generateDocs renders the client contract reference from one contract
// document's bytes.
func generateDocs(body []byte) (string, error) {
	doc, err := parseContract(body)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString(docsHeader)
	out.WriteString("\n## Reasons\n\n")
	out.WriteString("| Reason | Status | Action | Meaning |\n|---|---:|---|---|\n")
	for _, name := range doc.sortedReasons() {
		found := doc.Reasons[name]
		fmt.Fprintf(&out, "| %s | %d | %s | %s |\n", name, found.Status, found.Action, cell(found.Meaning))
	}
	out.WriteString("\n## Actions\n\n")
	out.WriteString("| Action | Meaning |\n|---|---|\n")
	for _, name := range doc.sortedActions() {
		fmt.Fprintf(&out, "| %s | %s |\n", name, cell(doc.Actions[name]))
	}
	out.WriteString("\n## Operations\n\n")
	out.WriteString("| Operation | Method | Path | Who may call | Refuses with | Optional fields |\n|---|---|---|---|---|---|\n")
	for _, id := range doc.sortedOperations() {
		op := doc.Operations[id]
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
	out.WriteString("\nThe full document, schemas included, is the server's contract at `GET /api/v1/contract`; this page is its reasons, actions and operations, generated so the two cannot drift apart unnoticed.\n")
	return out.String(), nil
}

// cell escapes one markdown table cell.
func cell(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "|", `\|`), "\n", " ")
}
