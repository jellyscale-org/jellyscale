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

// usedOperation is one operation the suite calls, by its operationId and
// the method and path template the call goes to. The live contract must
// publish exactly that; anything else is drift between the suite and the
// server it was pointed at.
type usedOperation struct {
	id     string
	method string
	path   string
}

var usedOperations = []usedOperation{
	{"identity", "get", "/api"},
	{"contract", "get", "/api/{version}/contract"},
	{"startTvSignIn", "post", "/api/{version}/tv-sign-ins"},
	{"finishTvSignIn", "post", "/api/{version}/tv-sign-ins/finish"},
	{"findTvApproval", "get", "/api/{version}/tv-approvals/{code}"},
	{"approveTvSignIn", "post", "/api/{version}/tv-approvals/{code}"},
	{"listFilms", "get", "/api/{version}/films"},
	{"getTitle", "get", "/api/{version}/titles/{titleId}"},
	{"startPlayback", "post", "/api/{version}/playbacks"},
	{"reportPlayback", "post", "/api/{version}/playbacks/{playbackId}/reports"},
	{"endPlayback", "delete", "/api/{version}/playbacks/{playbackId}"},
	{"me", "get", "/api/{version}/me"},
}

// checkOperations is drift check one: every operation the suite calls is
// published, with the method and path the call goes to.
func checkOperations(doc *livecontract.Document, version string) []string {
	var problems []string
	for _, used := range usedOperations {
		op, found := doc.OperationByID(used.id)
		if !found {
			problems = append(problems, fmt.Sprintf("operation %s is not in the live contract", used.id))
			continue
		}
		wantPath := strings.ReplaceAll(used.path, "{version}", version)
		if !strings.EqualFold(op.Method, used.method) || op.PathAt(version) != wantPath {
			problems = append(problems, fmt.Sprintf("operation %s is published as %s %s, the suite calls %s %s",
				used.id, strings.ToUpper(op.Method), op.Path, strings.ToUpper(used.method), used.path))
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
	if reasonName == "" {
		return nil
	}
	return append(checkRefusalReason(doc, opID, reasonName),
		checkRefusalStatusAction(doc, status, reasonName, action)...)
}

// checkRefusalReason is checkRefusal without a status to read (a refusal
// seen inside the browser player carries no HTTP status to the suite).
func checkRefusalReason(doc *livecontract.Document, opID, reasonName string) []string {
	if reasonName == "" {
		return nil
	}
	var problems []string
	if _, found := doc.Reasons[reasonName]; !found {
		problems = append(problems, fmt.Sprintf("the server refused with %q, which the live contract does not publish as a reason", reasonName))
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
		problems = append(problems, fmt.Sprintf("reason %s was sent with action %s, the contract publishes %s", reasonName, action, published.Action))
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
