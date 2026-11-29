package contract

import (
	"encoding/json"
	"net/http"
)

// writeRefusal is the one writer of a refusal body: status aside, the service
// test in the body is what makes an answer jellyscale's own.
func writeRefusal(w http.ResponseWriter, status int, refusal, action string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"service": "jellyscale",
		"reason":  refusal,
		"action":  action,
	})
}

// refuse takes a reason's status and action from the published fragments. An
// operation may name another action from the published list instead.
func (s *Server) refuse(w http.ResponseWriter, name, action string) {
	item, ok := s.reasons[name]
	if !ok {
		writeRefusal(w, http.StatusInternalServerError, "failed", "retry")
		return
	}
	if action == "" {
		action = item.Action
	}
	writeRefusal(w, item.Status, name, action)
}

// recoverRefusal turns a panic into a named refusal rather than a broken answer.
func recoverRefusal(w http.ResponseWriter) {
	if recovered := recover(); recovered != nil {
		writeRefusal(w, http.StatusInternalServerError, "failed", "retry")
	}
}
