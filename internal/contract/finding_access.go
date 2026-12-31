package contract

import (
	"net/http"
	"time"

	"jellyscale/internal/finding"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
)

const approvalBatchBodyLimit = 64 << 10

func init() {
	registerIn("finding.json", "listProfileApprovals", (*Server).listProfileApprovals)
	registerIn("finding.json", "listUnreviewedTitles", (*Server).listUnreviewedTitles)
	registerIn("finding.json", "setProfileApprovals", (*Server).setProfileApprovals)
	registerIn("finding.json", "revokeProfileApprovals", (*Server).revokeProfileApprovals)
	registerIn("finding.json", "removeProfileApproval", (*Server).removeProfileApproval)
}

type approvalEntryAnswer struct {
	TitleID      string  `json:"titleId"`
	Kind         string  `json:"kind"`
	Name         string  `json:"name"`
	Label        *string `json:"label"`
	Year         *int    `json:"year"`
	Poster       *string `json:"poster"`
	Wide         *wide   `json:"widePicture"`
	Decision     string  `json:"decision"`
	DecidedAt    string  `json:"decidedAt"`
	ShowID       string  `json:"showId,omitempty"`
	ShowName     string  `json:"showName,omitempty"`
	SeasonNumber *int    `json:"seasonNumber,omitempty"`
	Specials     *bool   `json:"specials,omitempty"`
}

type unreviewedEntryAnswer struct {
	TitleID                string  `json:"titleId"`
	Kind                   string  `json:"kind"`
	Name                   string  `json:"name"`
	Label                  *string `json:"label"`
	Year                   *int    `json:"year"`
	Poster                 *string `json:"poster"`
	Wide                   *wide   `json:"widePicture"`
	Reason                 string  `json:"reason"`
	UnreviewedVersionCount int     `json:"unreviewedVersionCount,omitempty"`
	ShowID                 string  `json:"showId,omitempty"`
	ShowName               string  `json:"showName,omitempty"`
	SeasonNumber           *int    `json:"seasonNumber,omitempty"`
	Specials               *bool   `json:"specials,omitempty"`
}

func approvalEntryOf(e finding.ApprovalEntry) approvalEntryAnswer {
	picID := e.TitleID
	if e.ShowID != "" {
		picID = e.ShowID
	}
	base := finding.Entry{ID: picID, Name: e.Name, Label: e.Label, Year: e.Year, Poster: e.Poster, Wide: e.Wide}
	return approvalEntryAnswer{
		TitleID:      e.TitleID,
		Kind:         e.Kind,
		Name:         e.Name,
		Label:        e.Label,
		Year:         e.Year,
		Poster:       posterLink(base),
		Wide:         wideOf(base),
		Decision:     e.Decision,
		DecidedAt:    e.DecidedAt.UTC().Format(time.RFC3339Nano),
		ShowID:       e.ShowID,
		ShowName:     e.ShowName,
		SeasonNumber: e.SeasonNumber,
		Specials:     e.Specials,
	}
}

func unreviewedEntryOf(e finding.UnreviewedEntry) unreviewedEntryAnswer {
	picID := e.TitleID
	if e.ShowID != "" {
		picID = e.ShowID
	}
	base := finding.Entry{ID: picID, Name: e.Name, Label: e.Label, Year: e.Year, Poster: e.Poster, Wide: e.Wide}
	return unreviewedEntryAnswer{
		TitleID:                e.TitleID,
		Kind:                   e.Kind,
		Name:                   e.Name,
		Label:                  e.Label,
		Year:                   e.Year,
		Poster:                 posterLink(base),
		Wide:                   wideOf(base),
		Reason:                 e.Reason,
		UnreviewedVersionCount: e.UnreviewedVersionCount,
		ShowID:                 e.ShowID,
		ShowName:               e.ShowName,
		SeasonNumber:           e.SeasonNumber,
		Specials:               e.Specials,
	}
}

func (server *Server) listProfileApprovals(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	values, err := parseDeclaredQuery(request.URL.RawQuery, "decision", "from", "limit")
	if err != nil || len(values["decision"]) > 1 || len(values["from"]) > 1 || len(values["limit"]) > 1 {
		server.refuse(writer, "invalid-request", "")
		return
	}
	decision := ""
	if given, sent := values["decision"]; sent {
		decision = given[0]
	}
	from, limit, ok := pageOf(values)
	if !ok {
		server.refuse(writer, "invalid-request", "")
		return
	}
	page, err := finding.ListApprovals(request.Context(), server.deps.DB, server.deps.People, viewerOf(request), params["profileId"], decision, from, limit)
	if err != nil {
		server.refuseFinding(writer, "listProfileApprovals", err)
		return
	}
	entries := make([]approvalEntryAnswer, len(page.Entries))
	for i, e := range page.Entries {
		entries[i] = approvalEntryOf(e)
	}
	var next *string
	if page.Next != "" {
		next = &page.Next
	}
	writeJSON(writer, http.StatusOK, map[string]any{"approvals": entries, "next": next})
}

func (server *Server) listUnreviewedTitles(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	values, err := parseDeclaredQuery(request.URL.RawQuery, "kind", "from", "limit")
	if err != nil || len(values["kind"]) > 1 || len(values["from"]) > 1 || len(values["limit"]) > 1 {
		server.refuse(writer, "invalid-request", "")
		return
	}
	kind := ""
	if given, sent := values["kind"]; sent {
		kind = given[0]
	}
	from, limit, ok := pageOf(values)
	if !ok {
		server.refuse(writer, "invalid-request", "")
		return
	}
	page, err := finding.ListUnreviewed(request.Context(), server.deps.DB, server.deps.People, viewerOf(request), params["profileId"], kind, from, limit)
	if err != nil {
		server.refuseFinding(writer, "listUnreviewedTitles", err)
		return
	}
	entries := make([]unreviewedEntryAnswer, len(page.Entries))
	for i, e := range page.Entries {
		entries[i] = unreviewedEntryOf(e)
	}
	var next *string
	if page.Next != "" {
		next = &page.Next
	}
	writeJSON(writer, http.StatusOK, map[string]any{"entries": entries, "next": next})
}

func (server *Server) setProfileApprovals(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body *struct {
		TitleIDs []string `json:"titleIds"`
		Decision *string  `json:"decision"`
	}
	if !server.readBody(writer, request, "setProfileApprovals", approvalBatchBodyLimit, &body) {
		return
	}
	if body == nil || body.TitleIDs == nil || body.Decision == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	result, err := finding.SetApprovals(request.Context(), server.deps.DB, server.deps.People, viewerOf(request), params["profileId"], body.TitleIDs, *body.Decision)
	if err != nil {
		server.refuseFinding(writer, "setProfileApprovals", err)
		return
	}
	if result.Limited && result.Decision == people.DecisionBlock {
		if err := playback.EndDisallowedForProfile(request.Context(), server.deps.DB, result.ProfileID, finding.PlaybackTitleAllowedTx, playback.AccessChanged); err != nil {
			server.logFailure("setProfileApprovals", "ending disallowed profile playbacks failed")
		}
	}
	writeJSON(writer, http.StatusOK, map[string]any{"updated": result.Updated, "decision": result.Decision})
}

func (server *Server) revokeProfileApprovals(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body *struct {
		TitleIDs []string `json:"titleIds"`
	}
	if !server.readBody(writer, request, "revokeProfileApprovals", approvalBatchBodyLimit, &body) {
		return
	}
	if body == nil || body.TitleIDs == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	result, err := finding.RevokeApprovals(request.Context(), server.deps.DB, server.deps.People, viewerOf(request), params["profileId"], body.TitleIDs)
	if err != nil {
		server.refuseFinding(writer, "revokeProfileApprovals", err)
		return
	}
	if result.Limited {
		if err := playback.EndDisallowedForProfile(request.Context(), server.deps.DB, result.ProfileID, finding.PlaybackTitleAllowedTx, playback.AccessChanged); err != nil {
			server.logFailure("revokeProfileApprovals", "ending disallowed profile playbacks failed")
		}
	}
	writeJSON(writer, http.StatusOK, map[string]any{"removed": result.Removed})
}

func (server *Server) removeProfileApproval(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if !uuidShape.MatchString(params["titleId"]) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	result, err := finding.RevokeApprovals(request.Context(), server.deps.DB, server.deps.People, viewerOf(request), params["profileId"], []string{params["titleId"]})
	if err != nil {
		server.refuseFinding(writer, "removeProfileApproval", err)
		return
	}
	if result.Limited {
		if err := playback.EndDisallowedForProfile(request.Context(), server.deps.DB, result.ProfileID, finding.PlaybackTitleAllowedTx, playback.AccessChanged); err != nil {
			server.logFailure("removeProfileApproval", "ending disallowed profile playbacks failed")
		}
	}
	writer.WriteHeader(http.StatusNoContent)
}
