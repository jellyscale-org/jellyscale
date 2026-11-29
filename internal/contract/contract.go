package contract

import "net/http"

// The two Contract operations are open: an app can ask who it is talking to,
// and a developer can read the contract, before anyone signs in.
func init() {
	register("identity", func(server *Server, writer http.ResponseWriter, _ *http.Request, _ map[string]string) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(server.identity)
	})
	register("contract", func(server *Server, writer http.ResponseWriter, _ *http.Request, params map[string]string) {
		number, ok := parseVersion(params["version"])
		if !ok || number != 1 {
			action := "update-app"
			if number > 1 {
				action = "ask-operator"
			}
			server.refuse(writer, "version-not-served", action)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(server.document)
	})
}
