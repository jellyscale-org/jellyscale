package contract

import (
	"fmt"
	"strings"
)

// joinOptionalFields takes the optional fields each operation declares for
// identity, refusing one that is neither a property of its request body nor
// one of its declared query parameters.
func joinOptionalFields(document map[string]any, routes []route) (map[string][]string, error) {
	optional := map[string][]string{}
	paths, _ := document["paths"].(map[string]any)
	for _, item := range routes {
		if len(item.operation.OptionalFields) == 0 {
			continue
		}
		methods, _ := paths[item.path].(map[string]any)
		published, _ := methods[item.method].(map[string]any)
		schema := bodySchema(published)
		queries := queryParameters(published)
		for _, field := range item.operation.OptionalFields {
			if !hasField(document, schema, field) && !queries[field] {
				return nil, fmt.Errorf("operation %s names optional field %s, which is neither a property of its request body nor one of its query parameters", item.operation.OperationID, field)
			}
		}
		optional[item.operation.OperationID] = item.operation.OptionalFields
	}
	return optional, nil
}

func bodySchema(published map[string]any) map[string]any {
	body, _ := published["requestBody"].(map[string]any)
	content, _ := body["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	schema, _ := media["schema"].(map[string]any)
	return schema
}

// hasField says whether the schema has the field, named by its path from the
// body: device.hls is the field hls of the field device.
func hasField(document, schema map[string]any, field string) bool {
	for _, name := range strings.Split(field, ".") {
		resolved := resolveSchema(document, schema)
		// A list's fields are its items': cannotPlay.picture is the picture of
		// one cannotPlay entry.
		if items, ok := resolved["items"].(map[string]any); ok {
			resolved = resolveSchema(document, items)
		}
		properties, _ := resolved["properties"].(map[string]any)
		next, ok := properties[name].(map[string]any)
		if !ok {
			return false
		}
		schema = next
	}
	return true
}

func queryParameters(published map[string]any) map[string]bool {
	names := map[string]bool{}
	parameters, _ := published["parameters"].([]any)
	for _, raw := range parameters {
		parameter, _ := raw.(map[string]any)
		name, _ := parameter["name"].(string)
		if parameter["in"] == "query" && name != "" {
			names[name] = true
		}
	}
	return names
}

func resolveSchema(document, schema map[string]any) map[string]any {
	reference, _ := schema["$ref"].(string)
	const prefix = "#/components/schemas/"
	if !strings.HasPrefix(reference, prefix) {
		return schema
	}
	components, _ := document["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	resolved, _ := schemas[strings.TrimPrefix(reference, prefix)].(map[string]any)
	return resolved
}
