package contract

import (
	"net/http"
	"testing"
	"testing/fstest"
)

// The server doesn't start with an operation the stream role serves outside
// /api/stream/{version}/, nor with one under that prefix that api serves: the
// operator routes the prefix to stream and everything else to api, so either
// would never be reached.
func TestJoinRefusesAStreamOperationOutsideItsPrefixAndAnApiOperationInsideIt(t *testing.T) {
	register("stream-prefix-probe", func(*Server, http.ResponseWriter, *http.Request, map[string]string) {})
	t.Cleanup(func() { delete(handlers, "stream-prefix-probe") })
	withProbe := func(path, servedBy string) fstest.MapFS {
		source := cloneFragments(t, fragmentsForTest(t))
		operation := `{"operationId": "stream-prefix-probe", "x-who-may-call": "anyone-with-address"`
		if servedBy != "" {
			operation += `, "x-served-by": "` + servedBy + `"`
		}
		source["v1/probe.json"] = &fstest.MapFile{Data: []byte(`{"paths": {"` + path + `": {"get": ` + operation + `}}}}`)}
		return source
	}

	if _, err := join(withProbe("/api/stream/{version}/probe", "stream")); err != nil {
		t.Fatalf("a stream operation under /api/stream/{version}/ did not join: %v", err)
	}
	refused := map[string]fstest.MapFS{
		"a stream operation outside /api/stream/{version}/": withProbe("/api/{version}/probe", "stream"),
		"an api operation under /api/stream/{version}/":     withProbe("/api/stream/{version}/probe", ""),
	}
	for what, source := range refused {
		if _, err := join(source); err == nil {
			t.Errorf("%s joined", what)
		}
	}
}
