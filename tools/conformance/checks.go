// The contract assertions: every one reads the target's live contract
// (through tools/internal/livecontract), so a server whose contract
// drifted from what the suite calls — a renamed operation, a moved path,
// a refusal outside the published list, a request field the current
// schema no longer has — is reported as drift, never silently passed by
// a copied snapshot.
package main

import (
	"encoding/json"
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
	"findTvApproval", "approveTvSignIn", "listFilms", "listDevices", "getTitle",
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

// checkCompleteness is drift check two: every published reason and
// action carries the text a client reads — a meaning, an owner, a sane
// status — and no two reasons share one meaning. (The reader already
// refuses a document whose actions or refusals do not resolve, so that
// is not checked twice; an empty or duplicated meaning passes the
// reader and fails here, by name.) The old contract-consistency check
// duplicated the reader's own refusal validation and could never fail
// on a document the reader had accepted; this replaces it.
func checkCompleteness(doc *livecontract.Document) []string {
	var problems []string
	meanings := map[string]string{}
	for _, name := range sortedKeys(doc.Reasons) {
		found := doc.Reasons[name]
		if strings.TrimSpace(found.Meaning) == "" {
			problems = append(problems, fmt.Sprintf("reason %s publishes no meaning", name))
		} else if other, dup := meanings[found.Meaning]; dup {
			problems = append(problems, fmt.Sprintf("reasons %s and %s publish the same meaning", other, name))
		} else {
			meanings[found.Meaning] = name
		}
		if strings.TrimSpace(found.Owner) == "" {
			problems = append(problems, fmt.Sprintf("reason %s publishes no owner", name))
		}
		if found.Status < 100 || found.Status > 599 {
			problems = append(problems, fmt.Sprintf("reason %s publishes status %d, outside 100-599", name, found.Status))
		}
	}
	for _, name := range sortedKeys(doc.Actions) {
		if strings.TrimSpace(doc.Actions[name]) == "" {
			problems = append(problems, fmt.Sprintf("action %s publishes no meaning", name))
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
	statement := probeclient.DeviceStatement([]string{"file", "hls"})
	for field := range statement {
		if _, found := deviceProps[field]; !found {
			problems = append(problems, fmt.Sprintf("the suite's device statement sends field %s, which the live device schema does not have", field))
		}
	}
	// Types too: a schema that changed a field's type under the suite
	// (delivery as a string, choosesAudio as a list) is drift the
	// presence check above cannot see.
	problems = append(problems, checkValueTypes(doc, "device", statement, device)...)
	return problems
}

// checkValueTypes walks one value the suite sends against its live
// schema, naming every place the value's JSON type is not the type the
// schema publishes. The value is round-tripped through JSON first, so
// Go types (a []string, an int) read as the wire types they are.
func checkValueTypes(doc *livecontract.Document, name string, value any, schema map[string]any) []string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", name, err)}
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return []string{fmt.Sprintf("%s: %v", name, err)}
	}
	return checkDecodedTypes(doc, name, decoded, schema)
}

func checkDecodedTypes(doc *livecontract.Document, name string, value any, schema map[string]any) []string {
	schema = doc.Resolve(schema)
	kind, _ := schema["type"].(string)
	var problems []string
	mismatch := func(want string) []string {
		return []string{fmt.Sprintf("%s is sent as %s, the live schema publishes %s", name, jsonKind(value), want)}
	}
	if kind == "" {
		if _, hasProps := schema["properties"]; hasProps {
			kind = "object"
		}
	}
	switch kind {
	case "object":
		table, ok := value.(map[string]any)
		if !ok {
			return mismatch("object")
		}
		props, _ := schema["properties"].(map[string]any)
		for field, sub := range table {
			if prop, found := props[field]; found {
				if propTable, ok := prop.(map[string]any); ok {
					problems = append(problems, checkDecodedTypes(doc, name+"."+field, sub, propTable)...)
				}
			}
		}
	case "array":
		list, ok := value.([]any)
		if !ok {
			return mismatch("array")
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for _, item := range list {
				problems = append(problems, checkDecodedTypes(doc, name+"[]", item, items)...)
			}
		}
	case "string":
		if _, ok := value.(string); !ok {
			return mismatch("string")
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return mismatch("boolean")
		}
	case "integer":
		number, ok := value.(float64)
		if !ok || number != float64(int64(number)) {
			return mismatch("integer")
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return mismatch("number")
		}
	}
	return problems
}

func jsonKind(value any) string {
	switch value.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64:
		return "number"
	case nil:
		return "null"
	default:
		return fmt.Sprintf("%T", value)
	}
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
