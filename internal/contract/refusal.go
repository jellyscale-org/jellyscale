package contract

import (
	"cmp"
	"encoding/json"
	"net/http"
)

// writeRefusal is the one writer of a refusal body: status aside, the service
// test in the body is what makes an answer jellyscale's own.
func writeRefusal(writer http.ResponseWriter, status int, reason, action string, playsWithout ...string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	body := map[string]any{
		"service": "jellyscale",
		"reason":  reason,
		"action":  action,
	}
	if len(playsWithout) > 0 {
		body["playsWithout"] = playsWithout
	}
	_ = json.NewEncoder(writer).Encode(body)
}

// writeJSON writes an operation's answer.
func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

// refuse takes a reason's status and action from the published fragments. An
// operation may name another action from the published list instead.
func (server *Server) refuse(writer http.ResponseWriter, name, action string) {
	server.writeReason(writer, name, action, true)
}

func (server *Server) writeReason(writer http.ResponseWriter, name, action string, count bool, playsWithout ...string) {
	item, ok := server.reasons[name]
	if !ok {
		server.logFailure(cmp.Or(server.role, "api"), "an unexpected error at "+Location())
		writeRefusal(writer, http.StatusInternalServerError, "failed", "retry")
		return
	}
	if action == "" {
		action = item.Action
	}
	writeRefusal(writer, item.Status, name, action, playsWithout...)
	if count {
		server.logRefusal(name)
	}
}
