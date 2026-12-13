// The contract assertions: every one reads the target's live contract
// (through tools/internal/livecontract), so a server whose contract
// drifted from what the suite calls — a renamed operation, a moved path,
// a refusal outside the published list, a request field the current
// schema no longer has — is reported as drift, never silently passed by
// a copied snapshot.
package main

import (
	"fmt"
	"strings"

	"jellyscale/tools/internal/livecontract"
	"jellyscale/tools/internal/probeclient"
)

// usedOperationIDs are the operations the suite calls, by operationId.
// Their methods and paths are not copied here: probeclient.OperationCall
// builds the very paths the client calls from its one table, and the
// check below compares those against the live contract. One source of
// truth — a path changed in either place alone is drift.
var usedOperationIDs = []string{
	"identity", "contract", "startTvSignIn", "finishTvSignIn",
	"findTvApproval", "approveTvSignIn", "listFilms", "getTitle",
	"startPlayback", "reportPlayback", "endPlayback", "me",
}

// checkOperations is drift check one: every operation the suite calls is
// published, with the method and path the call goes to.
func checkOperations(doc *livecontract.Document, version string) []string {
	var problems []string
	for _, id := range usedOperationIDs {
		op, found := doc.OperationByID(id)
		if !found {
			problems = append(problems, fmt.Sprintf("operation %s is not in the live contract", id))
			continue
		}
		method, path, known := probeclient.OperationCall(id, version)
		if !known {
			problems = append(problems, fmt.Sprintf("the suite calls operation %s, which its client has no path for", id))
			continue
		}
		if !strings.EqualFold(op.Method, method) || op.PathAt(version) != path {
			problems = append(problems, fmt.Sprintf("operation %s is published as %s %s, the suite calls %s %s",
				id, strings.ToUpper(op.Method), op.Path, strings.ToUpper(method), path))
		}
	}
	return problems
}

// checkConsistency is drift check two: the live contract agrees with
// itself — every reason's action is published, and every operation's
// refusals are published reasons. (The reader checks the same while
// parsing; the suite reports it as a named check of the run.)
func checkConsistency(doc *livecontract.Document) []string {
	var problems []string
	for _, name := range sortedKeys(doc.Reasons) {
		action := doc.Reasons[name].Action
		if _, found := doc.Actions[action]; !found {
			problems = append(problems, fmt.Sprintf("reason %s publishes action %s, which the contract does not define", name, action))
		}
	}
	for index := range doc.Operations {
		op := &doc.Operations[index]
		for _, name := range op.Refusals {
			if _, found := doc.Reasons[name]; !found {
				problems = append(problems, fmt.Sprintf("operation %s refuses with %s, which the contract does not define as a reason", op.ID, name))
			}
		}
	}
	return problems
}

// checkRequestShape is drift check three: what the suite's Play asks for
// fits the live startPlayback schema — every field it sends is a property
// of the current schema, every required field is sent, and the device
// statement's fields are the current statement's fields.
func checkRequestShape(doc *livecontract.Document) []string {
	var problems []string
	properties, required, err := doc.RequestFields("startPlayback")
	if err != nil {
		return []string{err.Error()}
	}
	sent := []string{"titleId", "device"}
	for _, field := range sent {
		if !properties[field] {
			problems = append(problems, fmt.Sprintf("the suite sends startPlayback field %s, which the live schema does not have", field))
		}
	}
	for field := range required {
		sentIt := false
		for _, have := range sent {
			sentIt = sentIt || have == field
		}
		if !sentIt {
			problems = append(problems, fmt.Sprintf("the live startPlayback schema requires %s, which the suite does not send", field))
		}
	}
	device, err := doc.FieldSchema("startPlayback", "device")
	if err != nil {
		problems = append(problems, err.Error())
		return problems
	}
	deviceProps, _ := device["properties"].(map[string]any)
	for field := range probeclient.DeviceStatement([]string{"file", "hls"}) {
		if _, found := deviceProps[field]; !found {
			problems = append(problems, fmt.Sprintf("the suite's device statement sends field %s, which the live device schema does not have", field))
		}
	}
	return problems
}

// checkRefusal reads one refusal the server actually sent against the
// live contract: the reason is published, the status and action are the
// published ones, and the operation publishes refusing with it. An empty
// reason is no refusal and no problem.
func checkRefusal(doc *livecontract.Document, opID string, status int, reasonName, action string) []string {
	if doc == nil || reasonName == "" {
		// No contract was read: the run's contract checks already fail
		// by name for that, and a refusal against no document is
		// nothing to check — never a panic, never a skipped report.
		return nil
	}
	return append(checkRefusalReason(doc, opID, reasonName),
		checkRefusalStatusAction(doc, status, reasonName, action)...)
}

// checkRefusalReason is checkRefusal without a status to read (a refusal
// seen inside the browser player carries no HTTP status to the suite).
func checkRefusalReason(doc *livecontract.Document, opID, reasonName string) []string {
	if doc == nil || reasonName == "" {
		return nil
	}
	var problems []string
	if _, found := doc.Reasons[reasonName]; !found {
		// Server free text is never printed: a target echoing a
		// credential here must not leak it into a report. Its length
		// is all that is said.
		problems = append(problems, fmt.Sprintf("the server refused with a reason the live contract does not publish (length %d)", len(reasonName)))
		return problems
	}
	if opID != "" {
		if op, found := doc.OperationByID(opID); found {
			published := false
			for _, name := range op.Refusals {
				published = published || name == reasonName
			}
			if !published {
				problems = append(problems, fmt.Sprintf("operation %s refused with %s, which its live contract does not list", opID, reasonName))
			}
		}
	}
	return problems
}

func checkRefusalStatusAction(doc *livecontract.Document, status int, reasonName, action string) []string {
	published, found := doc.Reasons[reasonName]
	if !found {
		return nil
	}
	var problems []string
	if status != 0 && status != published.Status {
		problems = append(problems, fmt.Sprintf("reason %s was sent with status %d, the contract publishes %d", reasonName, status, published.Status))
	}
	if action != "" && action != published.Action {
		// The sent action is server text too: name the published one, never the sent one.
		problems = append(problems, fmt.Sprintf("reason %s was sent with a different action than the contract publishes (%s)", reasonName, published.Action))
	}
	return problems
}

// knownReason is a refusal reason safe to publish: itself when the live
// contract publishes it, else a plain placeholder — so no server free
// text ever reaches a report.
func knownReason(doc *livecontract.Document, reasonName string) string {
	if doc != nil {
		if _, found := doc.Reasons[reasonName]; found {
			return reasonName
		}
	}
	if reasonName == "" {
		return ""
	}
	return "reason-not-in-contract"
}

// playerRefusalReason lifts the contract reason out of a browser player's
// outcome reason ("play-refused-<reason>"), or "" when it carries none.
func playerRefusalReason(outcome string) string {
	const prefix = "play-refused-"
	if strings.HasPrefix(outcome, prefix) {
		reasonName := strings.TrimPrefix(outcome, prefix)
		if strings.HasPrefix(reasonName, "status-") {
			return ""
		}
		return reasonName
	}
	return ""
}
