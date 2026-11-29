package contract

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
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

type reason struct {
	Status  int    `json:"status"`
	Action  string `json:"action"`
	Owner   string `json:"owner"`
	Meaning string `json:"meaning"`
}

type operation struct {
	OperationID string `json:"operationId"`
	WhoMayCall  string `json:"x-who-may-call"`
	WhyOpen     string `json:"x-why-open"`
}

type fragment struct {
	Reasons    map[string]reason                     `json:"x-reasons"`
	Actions    map[string]json.RawMessage            `json:"x-actions"`
	Paths      map[string]map[string]json.RawMessage `json:"paths"`
	Components struct {
		Schemas map[string]json.RawMessage `json:"schemas"`
	} `json:"components"`
}

type route struct {
	path      string
	method    string
	operation operation
}

type joined struct {
	document   []byte
	routes     []route
	reasons    map[string]reason
	operations []string
}

// knownWhoMayCall is the set the contract can name. A fragment naming anything
// else stops the start rather than serving an operation nobody understands.
var knownWhoMayCall = map[string]bool{"anyone-with-address": true}

func join() (*joined, error) {
	entries, err := fs.ReadDir(fragments, "v1")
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
	actions := map[string]bool{}

	for _, name := range names {
		data, err := fragments.ReadFile("v1/" + name)
		if err != nil {
			return nil, err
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
		for schema := range part.Components.Schemas {
			if schemas[schema] {
				return nil, fmt.Errorf("schema %s is defined twice", schema)
			}
			schemas[schema] = true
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

	sort.Slice(result.routes, func(i, j int) bool {
		return result.routes[i].path+result.routes[i].method < result.routes[j].path+result.routes[j].method
	})
	for _, item := range result.routes {
		result.operations = append(result.operations, item.operation.OperationID)
	}
	if err := mergeDocument(document, fragments, names); err != nil {
		return nil, err
	}
	result.document, err = json.Marshal(document)
	if err != nil {
		return nil, err
	}
	return result, nil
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
			result.routes = append(result.routes, route{path: path, method: method, operation: operation})
		}
	}
	return nil
}

// mergeDocument puts each fragment's paths, schemas, reasons and actions into
// the one document. A duplicate key there would be a second definition of a
// name, which join has already refused.
func mergeDocument(document map[string]any, source embed.FS, names []string) error {
	for _, name := range names {
		if name == "contract.json" {
			continue
		}
		data, err := source.ReadFile("v1/" + name)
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
		if schemas, ok := component["schemas"]; ok {
			components, _ := document["components"].(map[string]any)
			if components == nil {
				components = map[string]any{}
				document["components"] = components
			}
			if err := mergeInto(components, "schemas", schemas); err != nil {
				return err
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
