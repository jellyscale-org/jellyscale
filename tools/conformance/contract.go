// The live contract, read from the target server at run time: reasons,
// actions, operations with their per-operation refusals and optional
// fields, and request schemas. Nothing here is copied from the server's
// contract fragments; a changed contract changes every check that uses
// this. When the pilot's live reader lands in tools/internal/livecontract
// this file moves there and merges with it into the one parser.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"jellyscale/tools/internal/probeclient"
)

// reason is one published refusal reason: its status, the action a client
// is told to take, who owns it and what it means.
type reason struct {
	Status  int    `json:"status"`
	Action  string `json:"action"`
	Owner   string `json:"owner"`
	Meaning string `json:"meaning"`
}

// operation is one published operation, as the contract states it.
type operation struct {
	ID             string
	Method         string
	Path           string
	WhoMayCall     string
	Refusals       []string
	OptionalFields []string
	requestSchema  any // the request body's schema, unresolved ($ref or inline)
}

// contract is the target server's published contract, parsed.
type contract struct {
	Reasons    map[string]reason
	Actions    map[string]string
	Operations map[string]*operation
	schemas    map[string]map[string]any
}

// fetchContract reads the target's identity for its version, then the
// contract at that version. Those two addresses — /api and
// /api/{version}/contract — are the well-known entry every client starts
// from; everything after them comes from the document itself.
func fetchContract(ctx context.Context, api *probeclient.Client) (*contract, string, []byte, error) {
	got, err := api.Send(ctx, "GET", "/api", "", nil)
	if err != nil {
		return nil, "", nil, err
	}
	if got.Status != 200 {
		return nil, "", nil, fmt.Errorf("reading identity: status %d", got.Status)
	}
	var identity struct {
		Versions []struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(got.Body, &identity); err != nil {
		return nil, "", nil, fmt.Errorf("reading identity: %w", err)
	}
	if len(identity.Versions) == 0 || identity.Versions[0].Version == "" {
		return nil, "", nil, fmt.Errorf("the identity names no contract version")
	}
	version := identity.Versions[0].Version
	got, err = api.Send(ctx, "GET", "/api/"+version+"/contract", "", nil)
	if err != nil {
		return nil, "", nil, err
	}
	if got.Status != 200 {
		return nil, "", nil, fmt.Errorf("reading the contract: status %d (%s)", got.Status, got.Reason)
	}
	parsed, err := parseContract(got.Body)
	if err != nil {
		return nil, "", nil, err
	}
	return parsed, version, got.Body, nil
}

// parseContract reads one contract document. A document that does not
// parse is drift of the worst kind: reported, never worked around.
func parseContract(body []byte) (*contract, error) {
	var raw struct {
		Reasons map[string]reason          `json:"x-reasons"`
		Actions map[string]json.RawMessage `json:"x-actions"`
		Paths   map[string]map[string]any  `json:"paths"`
		Comps   struct {
			Schemas map[string]map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("the contract is not JSON: %w", err)
	}
	parsed := &contract{
		Reasons:    raw.Reasons,
		Actions:    map[string]string{},
		Operations: map[string]*operation{},
		schemas:    raw.Comps.Schemas,
	}
	if parsed.Reasons == nil {
		return nil, fmt.Errorf("the contract publishes no x-reasons")
	}
	for name, value := range raw.Actions {
		var text string
		if err := json.Unmarshal(value, &text); err == nil {
			parsed.Actions[name] = text
		} else {
			parsed.Actions[name] = string(value)
		}
	}
	for path, methods := range raw.Paths {
		for method, value := range methods {
			op, err := parseOperation(method, path, value)
			if err != nil {
				return nil, err
			}
			if _, dup := parsed.Operations[op.ID]; dup {
				return nil, fmt.Errorf("the contract defines operation %s twice", op.ID)
			}
			parsed.Operations[op.ID] = op
		}
	}
	return parsed, nil
}

func parseOperation(method, path string, value any) (*operation, error) {
	var decoded struct {
		ID             string   `json:"operationId"`
		WhoMayCall     string   `json:"x-who-may-call"`
		Refusals       []string `json:"x-refusals"`
		OptionalFields []string `json:"x-optional-fields"`
		RequestBody    struct {
			Content map[string]struct {
				Schema any `json:"schema"`
			} `json:"content"`
		} `json:"requestBody"`
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, fmt.Errorf("operation at %s %s: %w", method, path, err)
	}
	if decoded.ID == "" {
		return nil, fmt.Errorf("the operation at %s %s names no operationId", method, path)
	}
	op := &operation{
		ID: decoded.ID, Method: method, Path: path, WhoMayCall: decoded.WhoMayCall,
		Refusals: decoded.Refusals, OptionalFields: decoded.OptionalFields,
	}
	if media, ok := decoded.RequestBody.Content["application/json"]; ok {
		op.requestSchema = media.Schema
	}
	return op, nil
}

// operation returns the published operation with this id.
func (doc *contract) operation(id string) (*operation, bool) {
	op, found := doc.Operations[id]
	return op, found
}

// pathFor is the operation's published path at version, as the suite calls it.
func (doc *contract) pathFor(op *operation, version string) string {
	return strings.ReplaceAll(op.Path, "{version}", version)
}

// sortedReasons, sortedActions and sortedOperations list the document's
// names in a stable order, for checks and generated docs alike.
func (doc *contract) sortedReasons() []string    { return sortedKeys(doc.Reasons) }
func (doc *contract) sortedActions() []string    { return sortedKeys(doc.Actions) }
func (doc *contract) sortedOperations() []string { return sortedKeys(doc.Operations) }

func sortedKeys[V any](table map[string]V) []string {
	names := make([]string, 0, len(table))
	for name := range table {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// resolve follows a schema $ref to its definition; any other schema is itself.
func (doc *contract) resolve(schema any) map[string]any {
	table, _ := schema.(map[string]any)
	if ref, ok := table["$ref"].(string); ok {
		if named, found := doc.schemas[strings.TrimPrefix(ref, "#/components/schemas/")]; found {
			return named
		}
	}
	return table
}

// requestFields is the operation's request properties and which of them
// are required, resolved through $ref against the live components.
func (doc *contract) requestFields(opID string) (properties, required map[string]bool, err error) {
	op, found := doc.operation(opID)
	if !found {
		return nil, nil, fmt.Errorf("the contract has no operation %s", opID)
	}
	if op.requestSchema == nil {
		return nil, nil, fmt.Errorf("operation %s publishes no request schema", opID)
	}
	schema := doc.resolve(op.requestSchema)
	properties, required = map[string]bool{}, map[string]bool{}
	for name := range schemaProps(schema) {
		properties[name] = true
	}
	for _, name := range schemaRequired(schema) {
		required[name] = true
	}
	return properties, required, nil
}

// fieldSchema is one property's schema inside the operation's request
// schema, resolved — the device statement's, for shape checks.
func (doc *contract) fieldSchema(opID, field string) (map[string]any, error) {
	op, found := doc.operation(opID)
	if !found {
		return nil, fmt.Errorf("the contract has no operation %s", opID)
	}
	schema := doc.resolve(op.requestSchema)
	prop, found := schemaProps(schema)[field]
	if !found {
		return nil, fmt.Errorf("operation %s has no request field %s", opID, field)
	}
	return doc.resolve(prop), nil
}

func schemaProps(schema map[string]any) map[string]any {
	props, _ := schema["properties"].(map[string]any)
	return props
}

func schemaRequired(schema map[string]any) []string {
	list, _ := schema["required"].([]any)
	names := make([]string, 0, len(list))
	for _, item := range list {
		if name, ok := item.(string); ok {
			names = append(names, name)
		}
	}
	return names
}
