package contract_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"jellyscale/internal/contract"
	"jellyscale/internal/spec"
)

// An app reads the server's largest picture before a Play, as the width and
// height a Play takes, or that there is none.
func TestIdentityNamesTheServersLargestPicture(t *testing.T) {
	for name, each := range map[string]struct {
		box  spec.Box
		want string
	}{
		"a limit":  {spec.Box{Width: 1920, Height: 1080}, `{"startPlayback":{"maxPicture":{"height":1080,"width":1920}}}`},
		"no limit": {},
	} {
		t.Run(name, func(t *testing.T) {
			server, err := contract.New(&contract.Dependencies{MaxPicture: each.box})
			if err != nil {
				t.Fatal(err)
			}
			server.Ready()
			answer := httptest.NewRecorder()
			server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api", nil))
			var identity struct {
				Versions []struct{ Maximums json.RawMessage }
			}
			if err := json.Unmarshal(answer.Body.Bytes(), &identity); err != nil || len(identity.Versions) != 1 {
				t.Fatalf("identity is %d %q: %v", answer.Code, answer.Body, err)
			}
			if got := string(identity.Versions[0].Maximums); got != each.want {
				t.Errorf("maximums = %s, want %s", got, each.want)
			}
		})
	}
}
