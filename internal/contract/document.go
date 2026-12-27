package contract

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"
)

// v1/contract.json holds info, the actions and the shared reasons. Every other
// fragment holds a domain's paths, schemas and reasons. The server joins them
// at start, so a domain adds its operations without editing another's file.
// Contract's own two operations live in operations.json because contract.json
// is the shared part.
//
//go:embed v1/*.json
var fragments embed.FS

const version = "v1"

// streamPrefix is where every operation the stream role serves is, and no other.
const streamPrefix = "/api/stream/"

// ReasonAction is the action the published contract names for a reason, or ""
// when it names none. The operator's playback trace answers with it.
func ReasonAction(name string) string {
	document, err := join(fragments)
	if err != nil {
		return ""
	}
	return document.reasons[name].Action
}

type reason struct {
	Status  int    `json:"status"`
	Action  string `json:"action"`
	Owner   string `json:"owner"`
	Meaning string `json:"meaning"`
}

type operation struct {
	OperationID    string            `json:"operationId"`
	WhoMayCall     string            `json:"x-who-may-call"`
	WhyOpen        string            `json:"x-why-open"`
	ServedBy       string            `json:"x-served-by"`     // The role that serves it: "stream", or "" for api.
	ReturnAddress  map[string]string `json:"x-returnAddress"` // signIn's, by app value.
	OptionalFields []string          `json:"x-optional-fields"`
}

type fragment struct {
	Reasons    map[string]reason                     `json:"x-reasons"`
	Actions    map[string]json.RawMessage            `json:"x-actions"`
	Paths      map[string]map[string]json.RawMessage `json:"paths"`
	Components map[string]map[string]json.RawMessage `json:"components"`
}

type route struct {
	path      string
	method    string
	operation operation
}

type joined struct {
	document       []byte
	routes         []route
	reasons        map[string]reason
	operations     []string
	optionalFields map[string][]string
}

// knownWhoMayCall is the set the contract can name. A fragment naming anything
// else stops the start rather than serving an operation nobody understands.
var knownWhoMayCall = map[string]bool{
	"anyone-with-address": true,
	"signed-in-device":    true,
	"signed-in-operator":  true,
	"playback-link":       true,
}

// knownSections are the top-level parts of a fragment. A section a release
// does not know can only be a mistake: joining it would drop it quietly.
var knownSections = map[string]bool{
	"openapi":    true,
	"info":       true,
	"x-reasons":  true,
	"x-actions":  true,
	"paths":      true,
	"components": true,
}

func join(source fs.FS) (*joined, error) {
	entries, err := fs.ReadDir(source, "v1")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	var document map[string]any
	result := &joined{reasons: map[string]reason{}}
	operations := map[string]bool{}
	schemas := map[string]bool{}
	securitySchemes := map[string]bool{}
	actions := map[string]bool{}

	for _, name := range names {
		data, err := fs.ReadFile(source, "v1/"+name)
		if err != nil {
			return nil, err
		}
		if err := checkFragment(data); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		var part fragment
		if err := json.Unmarshal(data, &part); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if name == "contract.json" {
			document = raw
		}
		if err := collectReasons(result.reasons, part.Reasons); err != nil {
			return nil, err
		}
		for action := range part.Actions {
			if actions[action] {
				return nil, fmt.Errorf("action %s is defined twice", action)
			}
			actions[action] = true
		}
		for component := range part.Components {
			if component != "schemas" && component != "securitySchemes" {
				return nil, fmt.Errorf("%s: components.%s is not a section this release knows", name, component)
			}
		}
		for schema := range part.Components["schemas"] {
			if schemas[schema] {
				return nil, fmt.Errorf("schema %s is defined twice", schema)
			}
			schemas[schema] = true
		}
		for scheme := range part.Components["securitySchemes"] {
			if securitySchemes[scheme] {
				return nil, fmt.Errorf("securityScheme %s is defined twice", scheme)
			}
			securitySchemes[scheme] = true
		}
		if err := collectRoutes(result, part.Paths, operations); err != nil {
			return nil, err
		}
	}

	if document == nil {
		return nil, fmt.Errorf("no contract.json fragment")
	}
	for _, item := range result.routes {
		if _, ok := handlers[item.operation.OperationID]; !ok {
			return nil, fmt.Errorf("operation %s has no handler", item.operation.OperationID)
		}
	}
	for name := range handlers {
		// A domain's handler answers to its own fragment; New checks that the
		// fragment is published.
		if fragment, domain := fragmentOf[name]; domain && !slices.Contains(names, fragment) {
			continue
		}
		found := false
		for _, item := range result.routes {
			if item.operation.OperationID == name {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("handler %s has no operation", name)
		}
	}

	sort.Slice(result.routes, func(left, right int) bool {
		return result.routes[left].path+result.routes[left].method < result.routes[right].path+result.routes[right].method
	})
	for _, item := range result.routes {
		result.operations = append(result.operations, item.operation.OperationID)
	}
	if err := mergeDocument(document, source, names); err != nil {
		return nil, err
	}
	result.optionalFields, err = joinOptionalFields(document, result.routes)
	if err != nil {
		return nil, err
	}
	if err := checkPickExamples(document, result.routes); err != nil {
		return nil, err
	}
	result.document, err = json.Marshal(document)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// checkFragment walks the tokens of one file. An object key written twice is
// a second definition of that name, and a section at the top level that join
// does not know would be dropped from the published document.
func checkFragment(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil {
		return err
	}
	if opening != json.Delim('{') {
		return fmt.Errorf("a fragment must be an object")
	}
	return walkObject(decoder, "", true)
}

func walkObject(decoder *json.Decoder, prefix string, top bool) error {
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		name, ok := token.(string)
		if !ok {
			return fmt.Errorf("an object key is not a string")
		}
		if seen[name] {
			return fmt.Errorf("%s%s is defined twice", prefix, name)
		}
		seen[name] = true
		if top && !knownSections[name] {
			return fmt.Errorf("%s is not a section this release knows", name)
		}
		next, err := decoder.Token()
		if err != nil {
			return err
		}
		if err := walkValue(decoder, prefix+name+".", next); err != nil {
			return err
		}
	}
	_, err := decoder.Token()
	return err
}

func walkValue(decoder *json.Decoder, prefix string, first json.Token) error {
	if opening, ok := first.(json.Delim); ok && opening == '{' {
		return walkObject(decoder, prefix, false)
	}
	if opening, ok := first.(json.Delim); ok && opening == '[' {
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			if err := walkValue(decoder, prefix, token); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	}
	return nil
}

func collectReasons(all, part map[string]reason) error {
	for name, item := range part {
		if _, ok := all[name]; ok {
			return fmt.Errorf("reason %s is defined twice", name)
		}
		all[name] = item
	}
	return nil
}

func collectRoutes(result *joined, paths map[string]map[string]json.RawMessage, operations map[string]bool) error {
	declared := map[string]bool{}
	for path, item := range paths {
		for method, raw := range item {
			var operation operation
			if err := json.Unmarshal(raw, &operation); err != nil {
				return fmt.Errorf("%s %s: %w", method, path, err)
			}
			name := method + " " + path
			if declared[name] {
				return fmt.Errorf("path and method %s is defined twice", name)
			}
			declared[name] = true
			if operations[operation.OperationID] {
				return fmt.Errorf("operation %s is defined twice", operation.OperationID)
			}
			operations[operation.OperationID] = true
			if !knownWhoMayCall[operation.WhoMayCall] {
				return fmt.Errorf("operation %s names an unknown x-who-may-call", operation.OperationID)
			}
			// The operator routes the stream prefix to stream and the rest to
			// api, so an operation on the other side would never be reached.
			underStream := strings.HasPrefix(path, streamPrefix)
			if underStream != (operation.ServedBy == "stream") {
				return fmt.Errorf("operation %s: an operation is under %s exactly when stream serves it", operation.OperationID, streamPrefix)
			}
			result.routes = append(result.routes, route{path: path, method: method, operation: operation})
		}
	}
	return nil
}

// mergeDocument puts each fragment's paths, schemas, reasons and actions into
// the one document. A duplicate key there would be a second definition of a
// name, which join has already refused.
func mergeDocument(document map[string]any, source fs.FS, names []string) error {
	for _, name := range names {
		if name == "contract.json" {
			continue
		}
		data, err := fs.ReadFile(source, "v1/"+name)
		if err != nil {
			return err
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		if err := mergePaths(document, raw["paths"]); err != nil {
			return err
		}
		if err := mergeInto(document, "x-reasons", raw["x-reasons"]); err != nil {
			return err
		}
		if err := mergeInto(document, "x-actions", raw["x-actions"]); err != nil {
			return err
		}
		component, _ := raw["components"].(map[string]any)
		for _, section := range []string{"schemas", "securitySchemes"} {
			if items, ok := component[section]; ok {
				components, _ := document["components"].(map[string]any)
				if components == nil {
					components = map[string]any{}
					document["components"] = components
				}
				if err := mergeInto(components, section, items); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// mergePaths merges path items method by method: the same path may hold several
// operations, but a path and method pair may be declared only once.
func mergePaths(document map[string]any, value any) error {
	if value == nil {
		return nil
	}
	paths, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("paths is not an object")
	}
	existing, _ := document["paths"].(map[string]any)
	if existing == nil {
		existing = map[string]any{}
		document["paths"] = existing
	}
	for path, item := range paths {
		methods, ok := item.(map[string]any)
		if !ok {
			return fmt.Errorf("path %s is not an object", path)
		}
		have, _ := existing[path].(map[string]any)
		if have == nil {
			have = map[string]any{}
			existing[path] = have
		}
		for method, operation := range methods {
			if _, ok := have[method]; ok {
				return fmt.Errorf("path and method %s %s is defined twice", method, path)
			}
			have[method] = operation
		}
	}
	return nil
}

func mergeInto(document map[string]any, key string, value any) error {
	if value == nil {
		return nil
	}
	additions, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s is not an object", key)
	}
	existing, _ := document[key].(map[string]any)
	if existing == nil {
		existing = map[string]any{}
		document[key] = existing
	}
	for name, item := range additions {
		if _, ok := existing[name]; ok {
			return fmt.Errorf("%s %s is defined twice", key, name)
		}
		existing[name] = item
	}
	return nil
}
