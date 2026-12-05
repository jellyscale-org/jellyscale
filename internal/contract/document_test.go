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

func fragmentsForTest(t *testing.T, more ...string) fstest.MapFS {
	t.Helper()
	source := fstest.MapFS{}
	for _, name := range append([]string{"v1/contract.json", "v1/operations.json"}, more...) {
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

// Whatever sits in front of the roles sends /api/stream/ to stream and the rest
// to api, so the join refuses an operation on the wrong side of that line.
func TestJoinRefusesAnOperationOutsideItsRolesPrefix(t *testing.T) {
	valid := fragmentsForTest(t, "v1/finding.json", "v1/playback.json")
	if _, err := join(valid); err != nil {
		t.Fatalf("the published fragments do not join: %v", err)
	}
	cases := []struct{ what, fragment, from, to string }{
		{"a stream operation outside /api/stream/", "v1/finding.json",
			`"/api/stream/{version}/pictures/{titleId}/{pictureVersion}"`, `"/api/{version}/pictures/{titleId}/{pictureVersion}"`},
		{"an api operation under /api/stream/", "v1/finding.json",
			`"/api/{version}/titles/{titleId}"`, `"/api/stream/{version}/titles/{titleId}"`},
	}
	for _, each := range cases {
		t.Run(each.what, func(t *testing.T) {
			source := cloneFragments(t, valid)
			data := string(source[each.fragment].Data)
			moved := strings.Replace(data, each.from, each.to, 1)
			if moved == data {
				t.Fatalf("%s has no path %s", each.fragment, each.from)
			}
			source[each.fragment] = &fstest.MapFile{Data: []byte(moved)}
			if _, err := join(source); err == nil {
				t.Errorf("the join took %s", each.what)
			}
		})
	}
}
