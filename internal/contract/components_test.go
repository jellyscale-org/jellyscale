package contract

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// The join refuses a components section it does not know, as it refuses an unknown
// top-level section. One it dropped would be missing from the published contract, with
// no word about it.
func TestJoinRefusesComponentsItDoesNotKnow(t *testing.T) {
	published := publishedFragments(t)
	if _, err := join(published); err != nil {
		t.Fatalf("the published fragments do not join: %v", err)
	}
	for _, component := range []string{"parameters", "securitySchemes"} {
		t.Run(component, func(t *testing.T) {
			_, err := join(withComponent(t, published, component))
			if err == nil {
				t.Fatalf("a fragment with components.%s joined", component)
			}
			if !strings.Contains(err.Error(), component) {
				t.Errorf("the refusal does not name %s: %v", component, err)
			}
		})
	}
}

// publishedFragments is the set of fragments the server embeds, as a file system join reads.
func publishedFragments(t *testing.T) fstest.MapFS {
	t.Helper()
	source := fstest.MapFS{}
	for _, name := range []string{"v1/contract.json", "v1/operations.json"} {
		data, err := fs.ReadFile(fragments, name)
		if err != nil {
			t.Fatal(err)
		}
		source[name] = &fstest.MapFile{Data: data}
	}
	return source
}

// withComponent is the published fragments with one more key under components. The
// components section is in operations.json, beside the operations' schemas.
func withComponent(t *testing.T, published fstest.MapFS, component string) fstest.MapFS {
	t.Helper()
	const name = "v1/operations.json"
	source := fstest.MapFS{}
	for key, file := range published {
		source[key] = &fstest.MapFile{Data: append([]byte(nil), file.Data...)}
	}
	var document map[string]any
	if err := json.Unmarshal(source[name].Data, &document); err != nil {
		t.Fatal(err)
	}
	components, ok := document["components"].(map[string]any)
	if !ok {
		t.Fatalf("%s has no components section", name)
	}
	components[component] = map[string]any{}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	source[name] = &fstest.MapFile{Data: data}
	return source
}
