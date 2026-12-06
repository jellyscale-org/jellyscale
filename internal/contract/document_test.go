package contract

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// A fragment may only hold the sections the join knows. A section added by
// mistake must stop the start rather than be silently dropped.
func TestJoinRefusesUnknownSectionsAndRepeatedKeys(t *testing.T) {
	valid := fragmentsForTest(t)
	if _, err := join(valid); err != nil {
		t.Fatalf("the published fragments do not join: %v", err)
	}

	t.Run("an unknown section", func(t *testing.T) {
		source := cloneFragments(t, valid)
		name := "v1/operations.json"
		data, err := fs.ReadFile(source, name)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]any
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		document["x-something-else"] = map[string]any{}
		data, err = json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		source[name] = &fstest.MapFile{Data: data}
		if _, err := join(source); err == nil {
			t.Error("a fragment with an unknown section joined")
		}
	})

	t.Run("a repeated section key", func(t *testing.T) {
		source := cloneFragments(t, valid)
		name := "v1/contract.json"
		data, err := fs.ReadFile(source, name)
		if err != nil {
			t.Fatal(err)
		}
		repeated := strings.Replace(string(data), `"x-reasons": {`, `"x-reasons": {}, "x-reasons": {`, 1)
		if repeated == string(data) {
			t.Fatal("the published contract has no x-reasons to repeat")
		}
		source[name] = &fstest.MapFile{Data: []byte(repeated)}
		_, err = join(source)
		if err == nil || !strings.Contains(err.Error(), "twice") {
			t.Errorf("join with a repeated key returned %v, want a refusal naming a second definition", err)
		}
	})
}

// identity lists an optional field only when the operation takes it, in its
// body or its query; a field it takes nowhere else, or only in its path,
// stops the start.
func TestAnOptionalFieldMustBeTakenInTheBodyOrTheQuery(t *testing.T) {
	withOptional := func(t *testing.T, field string, parameters []any) (*joined, error) {
		t.Helper()
		source := cloneFragments(t, fragmentsForTest(t))
		name := "v1/operations.json"
		data, err := fs.ReadFile(source, name)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]any
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		contract := document["paths"].(map[string]any)["/api/{version}/contract"].(map[string]any)["get"].(map[string]any)
		contract["x-optional-fields"] = []any{field}
		contract["parameters"] = parameters
		data, err = json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		source[name] = &fstest.MapFile{Data: data}
		return join(source)
	}
	version := map[string]any{"name": "version", "in": "path", "required": true, "schema": map[string]any{"type": "string"}}
	detail := map[string]any{"name": "detail", "in": "query", "required": false, "schema": map[string]any{"type": "string"}}

	joined, err := withOptional(t, "detail", []any{version, detail})
	if err != nil {
		t.Fatalf("an optional query parameter the operation declares: %v", err)
	}
	if got := joined.optionalFields["contract"]; len(got) != 1 || got[0] != "detail" {
		t.Fatalf("identity's optional fields for the operation are %v, want [detail]", got)
	}
	if _, err := withOptional(t, "detail", []any{version}); err == nil {
		t.Fatal("an optional field the operation takes neither in its body nor its query joined")
	}
	if _, err := withOptional(t, "version", []any{version, detail}); err == nil {
		t.Fatal("an optional field that is the operation's path parameter joined")
	}
}

func fragmentsForTest(t *testing.T) fstest.MapFS {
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

func cloneFragments(t *testing.T, source fstest.MapFS) fstest.MapFS {
	t.Helper()
	clone := fstest.MapFS{}
	for name, file := range source {
		clone[name] = &fstest.MapFile{Data: append([]byte(nil), file.Data...)}
	}
	return clone
}
