// What a run writes down: each flow it exercised and its result, each
// contract check and what drifted when it failed, and the flows it does
// not exercise — documented only. No credential, link or title reaches
// the report; a refusal is named only when the live contract publishes it.
package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// disclaimer is what the suite is, stated in its output and its docs: an
// oracle for comparing a client by hand, not a certificate.
const disclaimer = "This suite is an oracle for comparing a client by hand, not a certificate."

// flowResult is one flow's account: whether the run exercised it, and how
// that came out.
type flowResult struct {
	ID        string `json:"id"`
	Exercised bool   `json:"exercised"`
	Result    string `json:"result"` // pass, fail, not-exercised, or documented-only.
	Detail    string `json:"detail,omitempty"`
}

// checkResult is one contract check's account.
type checkResult struct {
	ID     string `json:"id"`
	Result string `json:"result"` // pass or fail.
	Detail string `json:"detail,omitempty"`
}

// report is everything one run writes.
type report struct {
	Target         string        `json:"target"`
	StartedAt      string        `json:"startedAt"`
	Disclaimer     string        `json:"disclaimer"`
	Contract       string        `json:"contractVersion,omitempty"`
	Flows          []flowResult  `json:"flows"`
	DocumentedOnly []flowResult  `json:"documentedOnly"`
	ContractChecks []checkResult `json:"contractChecks"`
}

// documentedOnly are the flows a client developer must still walk by
// hand: the suite describes them and never pretends to run them.
var documentedOnly = []flowResult{
	{
		ID: "web-sign-in", Exercised: false, Result: "documented-only",
		Detail: "Web proof sign-in needs a browser at the server's own address and the identity provider's fresh proof; walk it as docs/client-development.md describes, then compare your client against the same steps.",
	},
	{
		ID: "tv-approval-by-signed-in-person", Exercised: false, Result: "documented-only",
		Detail: "A TV code approved by a signed-in person (Octave Web or a phone app) is the attended path; this suite approves its own TV codes with a phone credential instead, and never drives a person's browser.",
	},
}

func newReport(target string) *report {
	return &report{
		Target: stripUserinfo(target), StartedAt: time.Now().Format(time.RFC3339), Disclaimer: disclaimer,
		DocumentedOnly: documentedOnly,
	}
}

// stripUserinfo removes any userinfo (a credential in the target URL)
// before a target is printed anywhere: reports, docs output, stdout.
// The client still calls the target as given; only the echo is cleaned.
func stripUserinfo(target string) string {
	parsed, err := url.Parse(target)
	if err != nil || parsed.User == nil {
		if err != nil {
			return "<unparseable target>"
		}
		return target
	}
	parsed.User = nil
	return parsed.String()
}

// failedProblems names everything that makes a finished run not clean:
// a failed flow or a failed contract check. Documented-only flows are
// listed, never problems.
func (rep *report) failedProblems() []string {
	var problems []string
	for _, flow := range rep.Flows {
		switch flow.Result {
		case "fail":
			problems = append(problems, "flow "+flow.ID+" fail")
		case "not-exercised":
			problems = append(problems, "flow "+flow.ID+" not-exercised")
		}
	}
	for _, check := range rep.ContractChecks {
		if check.Result == "fail" {
			problems = append(problems, "contract check "+check.ID+" fail")
		}
	}
	return problems
}

// write puts report.json and report.md in dir, and names them.
func (rep *report) write(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(rep.markdown()), 0o644)
}

func (rep *report) markdown() string {
	var out strings.Builder
	out.WriteString("# Conformance report\n\n")
	fmt.Fprintf(&out, "Target: %s. Started: %s.\n\n", rep.Target, rep.StartedAt)
	if rep.Contract != "" {
		fmt.Fprintf(&out, "Contract: %s, read live from the target at run time.\n\n", rep.Contract)
	}
	fmt.Fprintf(&out, "**%s**\n\n", rep.Disclaimer)
	out.WriteString("## Flows exercised\n\n")
	out.WriteString("| Flow | Exercised | Result | Detail |\n|---|---|---|---|\n")
	for _, flow := range rep.Flows {
		fmt.Fprintf(&out, "| %s | %t | %s | %s |\n", flow.ID, flow.Exercised, flow.Result, cell(flow.Detail))
	}
	out.WriteString("\n## Flows documented only\n\n")
	for _, flow := range documentedOnly {
		fmt.Fprintf(&out, "- %s: %s\n", flow.ID, flow.Detail)
	}
	out.WriteString("\n## Contract checks\n\n")
	out.WriteString("| Check | Result | Detail |\n|---|---|---|\n")
	for _, check := range rep.ContractChecks {
		fmt.Fprintf(&out, "| %s | %s | %s |\n", check.ID, check.Result, cell(check.Detail))
	}
	out.WriteString("\nEvery contract assertion above was read from the target's live contract (GET /api/v1/contract) during this run; nothing was copied from a snapshot.\n")
	return out.String()
}
