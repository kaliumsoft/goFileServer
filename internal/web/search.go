package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"kaliumstorage/internal/users"
)

const (
	searchMinLen   = 2
	searchMaxHits  = 200
	searchMaxNodes = 20000
)

// searchSlots lets two searches walk at once, server-wide; each walk makes one database call per folder.
var searchSlots = make(chan struct{}, 2)

type searchHit struct {
	Name, Where, SizeText, URL string
	IsDir                      bool
}

// searchPage lists items whose name contains q anywhere in the user's tree (GET /search?q=).
// shortcut: a bounded walk through vfs on every request, no index; fine for a home server, add an index if trees outgrow searchMaxNodes.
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
		select {
		case searchSlots <- struct{}{}:
			defer func() { <-searchSlots }()
		case <-r.Context().Done():
			return
		}
		hits, truncated := h.search(r.Context(), id.User, strings.ToLower(q))
		data["Hits"], data["Truncated"] = hits, truncated
	}
	h.render(w, http.StatusOK, "search.html", data)
}

func (h *Handler) search(ctx context.Context, u *users.User, q string) (hits []searchHit, truncated bool) {
	queue, visited := []string{""}, 0
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		_, kids, err := h.FS.Children(ctx, u, dir)
		if err != nil {
			continue
		}
		for _, k := range kids {
			if visited++; visited > searchMaxNodes || len(hits) >= searchMaxHits {
				return hits, true
			}
			if k.Entry.IsDir {
				queue = append(queue, k.ViewPath)
			}
			if strings.Contains(strings.ToLower(k.Entry.Name), q) {
				hits = append(hits, h.hitFor(k))
			}
		}
	}
	return hits, false
}
