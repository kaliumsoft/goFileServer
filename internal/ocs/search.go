package ocs

import (
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"ncclone/internal/auth"
	"ncclone/internal/telemetry"
	"ncclone/internal/vfs"
)

// searchProviders lists what the search of the Nextcloud apps covers: file names.
func (h *Handler) searchProviders(w http.ResponseWriter, r *http.Request) {
	reply(w, r, 200, []any{map[string]any{
		"id": "files", "appId": "files", "name": "Files", "icon": "", "order": 5, "isExternalProvider": false,
		"triggers": []string{"files"}, "filters": map[string]string{"term": "string"}, "inAppSearch": false,
	}})
}

// searchFiles answers one page of a search. The page sizes are Nextcloud's: 5 unless asked otherwise, 25 at most.
func (h *Handler) searchFiles(w http.ResponseWriter, r *http.Request) {
	term := strings.TrimSpace(r.FormValue("term"))
	if term == "" {
		reply(w, r, http.StatusBadRequest, nil)
		return
	}
	limit, err := strconv.Atoi(r.FormValue("limit"))
	if err != nil {
		limit = 5
	}
	limit = min(max(limit, 1), 25)
	skip, _ := strconv.Atoi(r.FormValue("cursor"))
	skip = min(max(skip, 0), 1<<30)
	nodes, more, err := h.FS.Search(r.Context(), auth.From(r.Context()).User, term, skip, limit)
	if err != nil {
		slog.Log(r.Context(), telemetry.RequestErrorLevel(r.Context(), err), "file search", "err", err)
		reply(w, r, http.StatusInternalServerError, nil)
		return
	}
	entries := make([]any, 0, len(nodes))
	for _, n := range nodes {
		entries = append(entries, h.searchEntry(n))
	}
	data := map[string]any{"name": "Files", "isPaginated": more, "entries": entries, "cursor": nil}
	if more {
		data["cursor"] = skip + limit
	}
	reply(w, r, 200, data)
}

// searchEntry describes n for the apps. The mobile apps open attributes.path. The desktop client joins dir and
// scrollto from the link to find the local folder, and opens the link in the browser when nothing is synced there.
func (h *Handler) searchEntry(n *vfs.Node) map[string]any {
	dir, name := path.Dir(n.ViewPath), path.Base(n.ViewPath)          // dir is "." at the top
	link := url.Values{"dir": {dir}, "scrollto": {name}, "q": {name}} // q filters the web page's list
	icon, subline := "", ""
	if n.Entry.IsDir {
		link, icon = url.Values{"dir": {n.ViewPath}, "scrollto": {"."}}, "icon-folder"
	}
	if dir != "." {
		subline = "in " + dir
	}
	return map[string]any{
		"title": name, "subline": subline, "icon": icon, "thumbnailUrl": "", "rounded": false,
		"resourceUrl": h.BaseURL + "/?" + strings.ReplaceAll(link.Encode(), "+", "%20"), // Qt keeps a + as it is
		"attributes":  map[string]string{"fileId": strconv.FormatInt(n.Entry.ID, 10), "path": "/" + n.ViewPath},
	}
}
