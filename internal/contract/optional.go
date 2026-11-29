package contract

import (
	"fmt"
	"strings"
)

// joinOptionalFields takes the request fields each operation declares for
// identity, refusing one its request body does not have.
func joinOptionalFields(document map[string]any, routes []route) (map[string][]string, error) {
	optional := map[string][]string{}
	paths, _ := document["paths"].(map[string]any)
	for _, item := range routes {
		if len(item.operation.OptionalFields) == 0 {
			continue
		}
		methods, _ := paths[item.path].(map[string]any)
		published, _ := methods[item.method].(map[string]any)
		body, _ := published["requestBody"].(map[string]any)
		content, _ := body["content"].(map[string]any)
		media, _ := content["application/json"].(map[string]any)
		schema, _ := media["schema"].(map[string]any)
		schema = resolveSchema(document, schema)
		properties, _ := schema["properties"].(map[string]any)
		for _, field := range item.operation.OptionalFields {
			if _, ok := properties[field]; !ok {
				return nil, fmt.Errorf("operation %s names optional request field %s, which is not a property of its request body", item.operation.OperationID, field)
			}
		}
		optional[item.operation.OperationID] = item.operation.OptionalFields
	}
	return optional, nil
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
