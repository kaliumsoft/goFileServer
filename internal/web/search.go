package web

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"ncclone/internal/telemetry"
)

const (
	searchMinLen  = 2
	searchMaxHits = 200
)

type searchHit struct {
	Name, Where, SizeText, URL string
	IsDir                      bool
}

// searchPage lists items whose name contains q anywhere in the user's tree, newest first (GET /search?q=).
func (h *Handler) searchPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login?"+url.Values{"next": {h.basePath() + r.URL.RequestURI()}}.Encode(), http.StatusSeeOther)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	data := map[string]any{"Active": "files", "User": id.User, "BasePath": h.basePath(), "Query": q}
	if len([]rune(q)) < searchMinLen {
		data["Message"] = "Type at least 2 characters."
	} else {
		nodes, more, err := h.FS.Search(r.Context(), id.User, q, 0, searchMaxHits)
		if err != nil {
			slog.Log(r.Context(), telemetry.RequestErrorLevel(r.Context(), err), "file search", "err", err)
			http.Error(w, "could not search", http.StatusInternalServerError)
			return
		}
		hits := make([]searchHit, 0, len(nodes))
		for _, n := range nodes {
			hits = append(hits, h.hitFor(n))
		}
		data["Hits"], data["Truncated"] = hits, more
	}
	h.render(w, http.StatusOK, "search.html", data)
}
