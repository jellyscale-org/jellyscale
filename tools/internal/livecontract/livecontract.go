// Package livecontract reads the contract a jellyscale target publishes, so
// tools can work from what the deployment serves rather than a copied list.
// One Read makes one request and returns every part a tool needs: reasons with
// their status, actions and meanings, the actions themselves, and each
// operation's path, refusals, optional fields and request schema. More
// operation fields can be added to Operation as tools need them.
package livecontract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

var (
	// ErrUnreachable means the target did not answer with the contract.
	ErrUnreachable = errors.New("contract unreachable")
	// ErrMissingRefusals means the contract names no reasons or no operation refusals.
	ErrMissingRefusals = errors.New("contract refusal list missing")
	// ErrMalformed means the contract's refusal parts cannot be read as published.
	ErrMalformed = errors.New("contract malformed")
)

const contractPath = "/api/v1/contract"

// Reason is one published refusal reason and the actions an app may answer
// with: Action alone when there is one, Actions when there is more than one.
type Reason struct {
	Status  int      `json:"status"`
	Action  string   `json:"action"`
	Actions []string `json:"actions"`
	Owner   string   `json:"owner"`
	Meaning string   `json:"meaning"`
}

// Operation is one published operation and what it names: the refusals it
// can refuse with, who may call it, its optional request fields, and its
// request schema (kept for RequestFields and FieldSchema).
type Operation struct {
	ID             string   `json:"operationId"`
	Path           string   `json:"-"`
	Method         string   `json:"-"`
	Refusals       []string `json:"x-refusals"`
	WhoMayCall     string   `json:"x-who-may-call"`
	OptionalFields []string `json:"x-optional-fields"`

	requestSchema any
}

// PathAt is the operation's published path at version: its {version}
// placeholder substituted, as a caller addresses it.
func (op *Operation) PathAt(version string) string {
	return strings.ReplaceAll(op.Path, "{version}", version)
}

// Document is the published contract's parts tools work from.
type Document struct {
	Reasons    map[string]Reason
	Actions    map[string]string
	Operations []Operation

	schemas map[string]map[string]any
}

// OperationByID returns the published operation with this operationId.
func (doc *Document) OperationByID(id string) (*Operation, bool) {
	for index := range doc.Operations {
		if doc.Operations[index].ID == id {
			return &doc.Operations[index], true
		}
	}
	return nil, false
}

type rawDocument struct {
	Reasons map[string]Reason                     `json:"x-reasons"`
	Actions map[string]string                     `json:"x-actions"`
	Paths   map[string]map[string]json.RawMessage `json:"paths"`
	Comps   struct {
		Schemas map[string]map[string]any `json:"schemas"`
	} `json:"components"`
}

// Read fetches the target's contract once and checks that its refusal parts
// can be read: every reason's action is published, and every operation's
// refusal is a published reason. A failure leaves no partial document to use.
func Read(ctx context.Context, target string) (*Document, error) {
	client := &http.Client{
		Timeout:       2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(target, "/")+contractPath, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, plainError(err))
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, plainError(err))
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, plainError(err))
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: GET %s answered %d", ErrUnreachable, contractPath, response.StatusCode)
	}
	return Parse(body)
}

// Parse reads one contract document and checks that its refusal parts can
// be read, as Read does for a fetched one.
func Parse(body []byte) (*Document, error) {
	var raw rawDocument
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if len(raw.Reasons) == 0 {
		return nil, fmt.Errorf("%w: no x-reasons", ErrMissingRefusals)
	}
	for reason, item := range raw.Reasons {
		if _, ok := raw.Actions[item.Action]; !ok {
			return nil, fmt.Errorf("%w: %s names action %s, which x-actions does not publish", ErrMalformed, reason, item.Action)
		}
		for _, action := range item.Actions {
			if _, ok := raw.Actions[action]; !ok {
				return nil, fmt.Errorf("%w: %s names action %s, which x-actions does not publish", ErrMalformed, reason, action)
			}
		}
	}

	var operations []Operation
	refusals := 0
	for path, methods := range raw.Paths {
		for method, data := range methods {
			var operation Operation
			if err := json.Unmarshal(data, &operation); err != nil {
				return nil, fmt.Errorf("%w: %s %s: %v", ErrMalformed, method, path, err)
			}
			operation.Path, operation.Method = path, method
			var withBody struct {
				RequestBody struct {
					Content map[string]struct {
						Schema any `json:"schema"`
					} `json:"content"`
				} `json:"requestBody"`
			}
			if err := json.Unmarshal(data, &withBody); err != nil {
				return nil, fmt.Errorf("%w: %s %s: %v", ErrMalformed, method, path, err)
			}
			if media, ok := withBody.RequestBody.Content["application/json"]; ok {
				operation.requestSchema = media.Schema
			}
			for _, reason := range operation.Refusals {
				refusals++
				if _, ok := raw.Reasons[reason]; !ok {
					return nil, fmt.Errorf("%w: operation %s refuses with %s, which x-reasons does not publish", ErrMalformed, operation.ID, reason)
				}
			}
			operations = append(operations, operation)
		}
	}
	if refusals == 0 {
		return nil, fmt.Errorf("%w: no operation publishes x-refusals", ErrMissingRefusals)
	}
	sort.Slice(operations, func(first, second int) bool {
		return operations[first].Path+operations[first].Method < operations[second].Path+operations[second].Method
	})
	return &Document{Reasons: raw.Reasons, Actions: raw.Actions, Operations: operations, schemas: raw.Comps.Schemas}, nil
}

// resolve follows a schema $ref to its definition; any other schema is itself.
func (doc *Document) resolve(schema any) map[string]any {
	table, _ := schema.(map[string]any)
	if ref, ok := table["$ref"].(string); ok {
		if named, found := doc.schemas[strings.TrimPrefix(ref, "#/components/schemas/")]; found {
			return named
		}
	}
	return table
}

// RequestFields is the operation's request properties and which of them
// are required, resolved through $ref against the published components.
func (doc *Document) RequestFields(opID string) (properties, required map[string]bool, err error) {
	op, found := doc.OperationByID(opID)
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

// FieldSchema is one property's schema inside the operation's request
// schema, resolved — the device statement's, for shape checks.
func (doc *Document) FieldSchema(opID, field string) (map[string]any, error) {
	op, found := doc.OperationByID(opID)
	if !found {
		return nil, fmt.Errorf("the contract has no operation %s", opID)
	}
	prop, found := schemaProps(doc.resolve(op.requestSchema))[field]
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

// plainError drops the address from a request error: a target's address can
// carry a media link's permission, and must never reach a tool's error text.
func plainError(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		return fmt.Errorf("%s: %s", failed.Op, failed.Err)
	}
	return err
}
