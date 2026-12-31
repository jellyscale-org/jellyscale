package contract

import (
	"encoding/json"
	"io"
	"net/http"

	"jellyscale/internal/people"
)

func init() {
	registerIn("people.json", "getProtection", (*Server).getProtection)
	registerIn("people.json", "setProtectionPin", (*Server).setProtectionPin)
	registerIn("people.json", "removeProtectionPin", (*Server).removeProtectionPin)
	registerIn("people.json", "verifyProtectionPin", (*Server).verifyProtectionPin)
	registerIn("people.json", "openManagementSession", (*Server).openManagementSession)
	registerIn("people.json", "setProfileLimits", (*Server).setProfileLimits)
	registerIn("people.json", "setDeviceShared", (*Server).setDeviceShared)
}

func allowedWhilePinRequired(operationID string) bool {
	switch operationID {
	case "me", "listProfiles", "selectProfile", "getProtection",
		"verifyProtectionPin", "openManagementSession", "removeProtectionPin",
		"signOut", "endPlayback":
		return true
	}
	return false
}

func (server *Server) recordUserActivity(operationID string, request *http.Request) {
	if server.deps == nil || server.deps.People == nil {
		return
	}
	switch operationID {
	case "me", "getProtection", "listProfiles", "listDevices", "reportPlayback", "getPlaybackDelivery":
		return
	}
	server.deps.People.RecordActivity(viewerOf(request))
}

func (server *Server) getProtection(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	status, err := server.deps.People.Protection(request.Context(), viewerOf(request))
	if err != nil {
		server.refuseError(writer, "getProtection", err)
		return
	}
	answer := map[string]any{
		"pinEnabled":              status.PinEnabled,
		"pinRequired":             status.PinRequired,
		"limited":                 status.Limited,
		"shared":                  status.Shared,
		"managementPeriodSeconds": status.ManagementPeriodSeconds,
		"sharedIdleSeconds":       status.SharedIdleSeconds,
		"maxPinDelaySeconds":      status.MaxPinDelaySeconds,
		"householdGuard":          status.HouseholdGuard,
	}
	if status.ManagementUntil != nil {
		answer["managementUntil"] = answerTime(*status.ManagementUntil)
	}
	if status.LockedUntil != nil {
		answer["lockedUntil"] = answerTime(*status.LockedUntil)
	}
	writeJSON(writer, http.StatusOK, answer)
}

func (server *Server) setProtectionPin(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	var body struct {
		Pin *string `json:"pin"`
	}
	if !server.readBody(writer, request, "setProtectionPin", bodyLimit, &body) {
		return
	}
	if body.Pin == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if err := server.deps.People.SetProtectionPin(request.Context(), viewerOf(request), *body.Pin); err != nil {
		server.refuseError(writer, "setProtectionPin", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (server *Server) removeProtectionPin(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	var body struct {
		Proof string `json:"proof"`
	}
	if request.Body != nil && request.ContentLength != 0 {
		raw, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, bodyLimit))
		if isReadTimeout(err) {
			LogFailure("removeProtectionPin", "a request timed out")
			writer.Header().Set("Connection", "close")
			server.refuse(writer, "request-timed-out", "")
			return
		}
		if err != nil {
			server.refuse(writer, "invalid-request", "")
			return
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				server.refuse(writer, "invalid-request", "")
				return
			}
		}
	}
	viewer := viewerOf(request)
	var proof people.WebProof
	if body.Proof != "" && viewer.Web {
		proof = people.WebProof{Proof: body.Proof, PageKey: request.Header.Get(pageKeyHeader)}
		if pending, ok := server.webPendingOf(request); ok {
			proof.PendingState = pending.State
		}
	} else if body.Proof != "" {
		proof = people.WebProof{Proof: body.Proof}
	}
	if err := server.deps.People.RemoveProtectionPin(request.Context(), viewer, proof); err != nil {
		server.refuseError(writer, "removeProtectionPin", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (server *Server) verifyProtectionPin(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	var body struct {
		Pin *string `json:"pin"`
	}
	if !server.readBody(writer, request, "verifyProtectionPin", bodyLimit, &body) {
		return
	}
	if body.Pin == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if err := server.deps.People.VerifyProtectionPin(request.Context(), viewerOf(request), *body.Pin); err != nil {
		server.refuseError(writer, "verifyProtectionPin", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (server *Server) openManagementSession(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	var body struct {
		Proof string `json:"proof"`
	}
	if !server.readBody(writer, request, "openManagementSession", bodyLimit, &body) {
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
	session, err := server.deps.People.OpenManagementSession(request.Context(), viewer, proof)
	if err != nil {
		server.refuseError(writer, "openManagementSession", err)
		return
	}
	answer := map[string]any{"pinLockoutReset": session.PinLockoutReset}
	if session.ManagementUntil != nil {
		answer["managementUntil"] = answerTime(*session.ManagementUntil)
	}
	writeJSON(writer, http.StatusOK, answer)
}

func (server *Server) setProfileLimits(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body struct {
		Limited *bool `json:"limited"`
	}
	if !server.readBody(writer, request, "setProfileLimits", bodyLimit, &body) {
		return
	}
	if body.Limited == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	profile, err := server.deps.People.SetProfileLimits(request.Context(), viewerOf(request), params["profileId"], *body.Limited)
	if err != nil {
		server.refuseError(writer, "setProfileLimits", err)
		return
	}
	writeJSON(writer, http.StatusOK, profileAnswer(profile))
}

func (server *Server) setDeviceShared(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body struct {
		Shared *bool `json:"shared"`
	}
	if !server.readBody(writer, request, "setDeviceShared", bodyLimit, &body) {
		return
	}
	if body.Shared == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	device, err := server.deps.People.SetDeviceShared(request.Context(), viewerOf(request), params["id"], *body.Shared)
	if err != nil {
		server.refuseError(writer, "setDeviceShared", err)
		return
	}
	writeJSON(writer, http.StatusOK, deviceAnswer(device))
}
