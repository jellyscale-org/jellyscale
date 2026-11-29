package contract

import "net/http"

// The two Contract operations are open: an app can ask who it is talking to,
// and a developer can read the contract, before anyone signs in.
func init() {
	register("identity", func(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]string) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(s.identity) //nolint:errcheck
	})
	register("contract", func(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]string) {
		number, ok := parseVersion(params["version"])
		if !ok || number != 1 {
			action := "update-app"
			if number > 1 {
				action = "ask-operator"
			}
			s.refuse(w, "version-not-served", action)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(s.document) //nolint:errcheck
	})
}
