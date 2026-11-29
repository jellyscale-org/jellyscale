package contract

import (
	"net/http"
	"testing"
)

// The server doesn't start with a handler the published contract has no
// operation for, whether the handler's fragment is published or not.
func TestServerRefusesAHandlerTheContractDoesNotDeclare(t *testing.T) {
	for _, fragment := range []string{"people.json", "absent.json"} {
		t.Run(fragment, func(t *testing.T) {
			registerIn(fragment, "undeclared-probe", func(*Server, http.ResponseWriter, *http.Request, map[string]string) {})
			t.Cleanup(func() {
				delete(handlers, "undeclared-probe")
				delete(fragmentOf, "undeclared-probe")
			})
			if _, err := New(&Dependencies{}); err == nil {
				t.Errorf("the server started with an undeclared handler of %s", fragment)
			}
		})
	}
}
