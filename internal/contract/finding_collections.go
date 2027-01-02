package contract

import (
	"net/http"
	"time"

	"jellyscale/internal/finding"
)

const collectionOrderBodyLimit = 64 << 10

func init() {
	registerIn("finding.json", "listCollections", (*Server).listCollections)
	registerIn("finding.json", "createCollection", (*Server).createCollection)
	registerIn("finding.json", "getCollection", (*Server).getCollection)
	registerIn("finding.json", "renameCollection", (*Server).renameCollection)
	registerIn("finding.json", "deleteCollection", (*Server).deleteCollection)
	registerIn("finding.json", "addCollectionItem", (*Server).addCollectionItem)
	registerIn("finding.json", "removeCollectionItem", (*Server).removeCollectionItem)
	registerIn("finding.json", "reorderCollectionItems", (*Server).reorderCollectionItems)
}

type personalCollectionSummaryAnswer struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ItemCount int    `json:"itemCount"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

type personalCollectionAnswer struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	CreatedAt string        `json:"createdAt"`
	UpdatedAt string        `json:"updatedAt"`
	Items     []foundAnswer `json:"items"`
}

func collectionSummaryOf(col finding.PersonalCollectionSummary) personalCollectionSummaryAnswer {
	return personalCollectionSummaryAnswer{
		ID:        col.ID,
		Name:      col.Name,
		ItemCount: col.ItemCount,
		CreatedAt: col.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt: col.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func collectionOf(col finding.PersonalCollection) personalCollectionAnswer {
	items := make([]foundAnswer, len(col.Items))
	for i, entry := range col.Items {
		items[i] = foundOf(entry)
	}
	return personalCollectionAnswer{
		ID:        col.ID,
		Name:      col.Name,
		CreatedAt: col.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt: col.UpdatedAt.UTC().Format(time.RFC3339Nano),
		Items:     items,
	}
}

func (server *Server) declaredCollectionName(writer http.ResponseWriter, request *http.Request, operation string) (string, bool) {
	var body *struct {
		Name *string `json:"name"`
	}
	if !server.readBody(writer, request, operation, bodyLimit, &body) {
		return "", false
	}
	if body == nil || body.Name == nil {
		server.refuse(writer, "invalid-request", "")
		return "", false
	}
	return *body.Name, true
}

func (server *Server) listCollections(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	collections, err := finding.ListCollections(request.Context(), server.deps.DB, server.findingViewer(request))
	if err != nil {
		server.refuseFinding(writer, "listCollections", err)
		return
	}
	answer := make([]personalCollectionSummaryAnswer, len(collections))
	for i, col := range collections {
		answer[i] = collectionSummaryOf(col)
	}
	writeJSON(writer, http.StatusOK, map[string]any{"collections": answer})
}

func (server *Server) createCollection(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	name, ok := server.declaredCollectionName(writer, request, "createCollection")
	if !ok {
		return
	}
	created, err := finding.CreateCollection(request.Context(), server.deps.DB, server.findingViewer(request), name)
	if err != nil {
		server.refuseFinding(writer, "createCollection", err)
		return
	}
	writeJSON(writer, http.StatusCreated, collectionSummaryOf(created))
}

func (server *Server) getCollection(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	col, err := finding.GetCollection(request.Context(), server.deps.DB, server.findingViewer(request), params["collectionId"])
	if err != nil {
		server.refuseFinding(writer, "getCollection", err)
		return
	}
	writeJSON(writer, http.StatusOK, collectionOf(col))
}

func (server *Server) renameCollection(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	name, ok := server.declaredCollectionName(writer, request, "renameCollection")
	if !ok {
		return
	}
	updated, err := finding.RenameCollection(request.Context(), server.deps.DB, server.findingViewer(request), params["collectionId"], name)
	if err != nil {
		server.refuseFinding(writer, "renameCollection", err)
		return
	}
	writeJSON(writer, http.StatusOK, collectionSummaryOf(updated))
}

func (server *Server) deleteCollection(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if err := finding.DeleteCollection(request.Context(), server.deps.DB, server.findingViewer(request), params["collectionId"]); err != nil {
		server.refuseFinding(writer, "deleteCollection", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (server *Server) addCollectionItem(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body *struct {
		TitleID *string `json:"titleId"`
	}
	if !server.readBody(writer, request, "addCollectionItem", bodyLimit, &body) {
		return
	}
	if body == nil || body.TitleID == nil || !uuidShape.MatchString(*body.TitleID) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	col, err := finding.AddCollectionItem(request.Context(), server.deps.DB, server.findingViewer(request), params["collectionId"], *body.TitleID)
	if err != nil {
		server.refuseFinding(writer, "addCollectionItem", err)
		return
	}
	writeJSON(writer, http.StatusOK, collectionOf(col))
}

func (server *Server) removeCollectionItem(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if !uuidShape.MatchString(params["titleId"]) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if err := finding.RemoveCollectionItem(request.Context(), server.deps.DB, server.findingViewer(request), params["collectionId"], params["titleId"]); err != nil {
		server.refuseFinding(writer, "removeCollectionItem", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (server *Server) reorderCollectionItems(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body *struct {
		TitleIDs []string `json:"titleIds"`
	}
	if !server.readBody(writer, request, "reorderCollectionItems", collectionOrderBodyLimit, &body) {
		return
	}
	if body == nil || body.TitleIDs == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	col, err := finding.ReorderCollectionItems(request.Context(), server.deps.DB, server.findingViewer(request), params["collectionId"], body.TitleIDs)
	if err != nil {
		server.refuseFinding(writer, "reorderCollectionItems", err)
		return
	}
	writeJSON(writer, http.StatusOK, collectionOf(col))
}
