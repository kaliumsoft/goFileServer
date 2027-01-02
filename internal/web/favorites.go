package web

import (
	"net/http"
	"net/url"
	"path"

	"kaliumstorage/internal/vfs"
)

func (h *Handler) registerFavorites(mux *http.ServeMux) {
	mux.HandleFunc("POST /favorites", h.favoriteToggle)
	mux.HandleFunc("GET /favorites", h.favoritesPage)
}

func (h *Handler) favoriteToggle(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if _, err := h.FS.ToggleFavorite(r.Context(), id.User, r.FormValue("path")); err != nil {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) favoritesPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login?next="+url.QueryEscape(h.basePath()+"/favorites"), http.StatusSeeOther)
		return
	}
	nodes, err := h.FS.Favorites(r.Context(), id.User)
	if err != nil {
		http.Error(w, "could not load favorites", http.StatusInternalServerError)
		return
	}
	hits := make([]searchHit, 0, len(nodes))
	for _, n := range nodes {
		hits = append(hits, h.hitFor(n))
	}
	h.render(w, http.StatusOK, "favorites.html", map[string]any{"Active": "files", "User": id.User, "Hits": hits})
}

// hitFor describes a node as a result row linking to the folder that shows it.
func (h *Handler) hitFor(n *vfs.Node) searchHit {
	where := path.Dir(n.ViewPath)
	if where == "." {
		where = ""
	}
	link := h.folderURL(where)
	if n.Entry.IsDir {
		link = h.folderURL(n.ViewPath)
	}
	return searchHit{Name: n.Entry.Name, Where: "Home/" + where, SizeText: sizeText(n.Entry.Size), URL: link, IsDir: n.Entry.IsDir}
}
