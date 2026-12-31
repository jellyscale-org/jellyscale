package contract

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"jellyscale/internal/people"
)

// tvApprovalPath is the page of Octave Web where a person approves a TV, agreed
// with Octave. The server serves no page: it only names it.
const tvApprovalPath = "/tv"

func init() {
	registerIn("people.json", "startTvSignIn", (*Server).startTvSignIn)
	registerIn("people.json", "finishTvSignIn", (*Server).finishTvSignIn)
	registerIn("people.json", "findTvApproval", (*Server).findTvApproval)
	registerIn("people.json", "approveTvSignIn", (*Server).approveTvSignIn)
}

func answerTime(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

func (server *Server) startTvSignIn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	var body struct {
		App       string          `json:"app"`
		Challenge string          `json:"challenge"`
		Name      json.RawMessage `json:"name"`
	}
	if !server.readBody(writer, request, "startTvSignIn", bodyLimit, &body) {
		return
	}
	if !people.IsTVApp(body.App) || !tokenShape.MatchString(body.Challenge) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	// A name that isn't text is no name: what a TV says of itself is never refused.
	name, _ := requestedDeviceName(body.Name)
	started, waited, err := server.deps.People.StartTVSignIn(request.Context(), body.App, body.Challenge, name)
	if waited {
		server.logFailure("startTvSignIn", "the TV sign-in request bound was reached")
	}
	if err != nil {
		server.refuseError(writer, "startTvSignIn", err)
		return
	}
	writeJSON(writer, http.StatusCreated, map[string]any{
		"code":      started.Code,
		"expiresAt": answerTime(started.ExpiresAt),
		"pollAfter": int(people.TVPollAfter.Seconds()),
		"approveAt": server.deps.PublicAddress + tvApprovalPath,
	})
}

func (server *Server) finishTvSignIn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	var body struct {
		Code     string `json:"code"`
		Verifier string `json:"verifier"`
	}
	if !server.readBody(writer, request, "finishTvSignIn", bodyLimit, &body) {
		return
	}
	if body.Code == "" || !unreservedShape.MatchString(body.Verifier) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	finished, waited, err := server.deps.People.FinishTVSignIn(request.Context(), body.Code, body.Verifier)
	if waited {
		server.logFailure("finishTvSignIn", "the TV sign-in request bound was reached")
	}
	if err != nil {
		server.refuseError(writer, "finishTvSignIn", err)
		return
	}
	if finished.Credential == "" {
		writeJSON(writer, http.StatusAccepted, map[string]any{
			"expiresAt": answerTime(finished.ExpiresAt),
			"pollAfter": int(people.TVPollAfter.Seconds()),
		})
		return
	}
	writeJSON(writer, http.StatusCreated, map[string]any{"credential": finished.Credential, "device": deviceAnswer(finished.Device)})
}

func (server *Server) findTvApproval(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	found, err := server.deps.People.FindTVApproval(request.Context(), viewerOf(request), params["code"])
	if err != nil {
		server.refuseError(writer, "findTvApproval", err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{
		"code":      found.Code,
		"app":       found.App,
		"name":      found.Name,
		"expiresAt": answerTime(found.ExpiresAt),
	})
}

func (server *Server) approveTvSignIn(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body struct {
		Proof     string `json:"proof"`
		ProfileID string `json:"profileId"`
		Pin       string `json:"pin"`
	}
	if !server.readBody(writer, request, "approveTvSignIn", bodyLimit, &body) {
		return
	}
	viewer := viewerOf(request)
	var proof people.WebProof
	if viewer.Web {
		proof = people.WebProof{Proof: body.Proof, PageKey: request.Header.Get(pageKeyHeader)}
		if pending, ok := server.webPendingOf(request); ok {
			proof.PendingState = pending.State
		}
	}
	err := server.deps.People.ApproveTVSignInWithOptions(request.Context(), viewer, params["code"], proof, people.TVApprovalOptions{
		ProfileID: body.ProfileID,
		Pin:       body.Pin,
	})
	if errors.Is(err, people.ErrProfileNotAvailable) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if err != nil {
		server.refuseError(writer, "approveTvSignIn", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}
