package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/vfs"
)

func (h *Handler) registerLifecycle(mux *http.ServeMux) {
	mux.HandleFunc("GET /trash", h.trashPage)
	mux.HandleFunc("POST /trash/{id}/restore", h.trashRestore)
	mux.HandleFunc("POST /trash/{id}/purge", h.trashPurge)
	mux.HandleFunc("POST /trash/empty", h.trashEmpty)
	mux.HandleFunc("GET /versions", h.versionsPage)
	mux.HandleFunc("GET /info", h.itemInfo)
	mux.HandleFunc("POST /versions/restore", h.versionRestore)
	mux.HandleFunc("GET /versions/list", h.versionList)
	mux.HandleFunc("GET /versions/download", h.versionDownload)
	mux.HandleFunc("POST /versions/delete", h.versionDelete)
}

func when(unix int64) string { return time.Unix(unix, 0).UTC().Format("02 Jan 2006, 15:04") }

func (h *Handler) trashPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login", http.StatusSeeOther)
		return
	}
	items, err := h.FS.TrashItems(r.Context(), id.User)
	if err != nil {
		http.Error(w, "could not list trash", http.StatusInternalServerError)
		return
	}
	total := len(items)
	pages := max(1, (total+pageSize-1)/pageSize)
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), pages)
	items = items[(page-1)*pageSize : min(page*pageSize, total)]
	type row struct {
		ID                         int64
		Name, Where, Size, Deleted string
		IsDir, NoPurge             bool
	}
	rows := make([]row, 0, len(items))
	for _, t := range items {
		rows = append(rows, row{ID: t.ID, Name: path.Base(t.ViewPath), Where: t.ViewPath, Size: sizeText(t.Size), Deleted: when(t.DeletedAt), IsDir: t.IsDir, NoPurge: t.NoPurge})
	}
	data := map[string]any{"Active": "trash", "User": id.User, "Items": rows, "Message": r.URL.Query().Get("m"), "Total": total, "Page": page}
	addPager(data, page, pages, func(n int) string { return h.trashURL(n, "") })
	h.render(w, http.StatusOK, "trash.html", data)
}

// trashURL is the trash page at the given page, with an optional message.
func (h *Handler) trashURL(page int, msg string) string {
	q := url.Values{}
	if msg != "" {
		q.Set("m", msg)
	}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	if len(q) == 0 {
		return h.basePath() + "/trash"
	}
	return h.basePath() + "/trash?" + q.Encode()
}

// failed logs err and returns what the user may read about it (see reason).
func failed(ctx context.Context, what string, err error) string {
	slog.WarnContext(ctx, "trash or version request failed", "what", what, "err", err)
	return what + ": " + reason(err)
}

func (h *Handler) trashRestore(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		_, err = h.FS.RestoreTrash(r.Context(), id.User, n)
	}
	msg := "Restored."
	if err != nil {
		msg = failed(r.Context(), "Could not restore", err)
	}
	page, _ := strconv.Atoi(r.FormValue("page")) // anything but a positive number gives page 1
	http.Redirect(w, r, h.trashURL(page, msg), http.StatusSeeOther)
}

func (h *Handler) trashPurge(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		err = h.FS.PurgeTrash(r.Context(), id.User, n)
	}
	msg := "Deleted permanently."
	if err != nil {
		msg = failed(r.Context(), "Could not delete", err)
	}
	page, _ := strconv.Atoi(r.FormValue("page")) // anything but a positive number gives page 1
	http.Redirect(w, r, h.trashURL(page, msg), http.StatusSeeOther)
}

func (h *Handler) trashEmpty(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	msg := "Trash emptied."
	if err := h.FS.EmptyTrash(r.Context(), id.User); err != nil {
		msg = failed(r.Context(), "Could not empty the trash", err)
	} else if left, err := h.FS.TrashItems(r.Context(), id.User); err == nil && len(left) > 0 {
		msg = "Trash emptied, except for items from someone else's folder: only its owner can delete those permanently."
	}
	http.Redirect(w, r, h.basePath()+"/trash?"+url.Values{"m": {msg}}.Encode(), http.StatusSeeOther)
}

func (h *Handler) versionsPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login", http.StatusSeeOther)
		return
	}
	p := r.URL.Query().Get("path")
	n, vs, err := h.FS.Versions(r.Context(), id.User, p)
	if errors.Is(err, files.ErrNotExist) || errors.Is(err, files.ErrIsDir) || errors.Is(err, vfs.ErrForbidden) {
		h.render(w, http.StatusNotFound, "message.html", map[string]any{"Title": "No versions", "Text": "That file does not exist, has no version history, or you cannot edit it."})
		return
	}
	if err != nil {
		http.Error(w, "could not list versions", http.StatusInternalServerError)
		return
	}
	type row struct {
		ID            int64
		Size, Created string
	}
	rows := make([]row, 0, len(vs))
	for _, v := range vs {
		rows = append(rows, row{ID: v.ID, Size: sizeText(v.Size), Created: when(v.CreatedAt)})
	}
	h.render(w, http.StatusOK, "versions.html", map[string]any{"Active": "files", "User": id.User, "Path": p, "Name": n.Entry.Name, "Items": rows, "Message": r.URL.Query().Get("m")})
}

func (h *Handler) versionRestore(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	p := r.FormValue("path")
	vid, err := strconv.ParseInt(r.FormValue("version"), 10, 64)
	if err == nil {
		err = h.FS.RestoreVersion(r.Context(), id.User, p, vid)
	}
	if r.Header.Get("Accept") == "application/json" { // the file list's dialog
		versionReply(w, r, err)
		return
	}
	msg := "Version restored."
	if err != nil {
		msg = failed(r.Context(), "Could not restore", err)
	}
	http.Redirect(w, r, h.basePath()+"/versions?"+url.Values{"path": {p}, "m": {msg}}.Encode(), http.StatusSeeOther)
}

func versionReply(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, vfs.ErrQuota):
		http.Error(w, "quota exceeded", http.StatusInsufficientStorage)
	case errors.Is(err, vfs.ErrForbidden):
		http.Error(w, "you are not allowed to do that", http.StatusForbidden)
	case errors.Is(err, files.ErrNotExist) || errors.Is(err, files.ErrIsDir):
		http.Error(w, "the file or version no longer exists", http.StatusNotFound)
	default:
		slog.WarnContext(r.Context(), "file version", "err", err)
		http.Error(w, "the request failed", http.StatusInternalServerError)
	}
}

func (h *Handler) versionList(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	n, vs, err := h.FS.Versions(r.Context(), id.User, r.URL.Query().Get("path"))
	if err != nil {
		versionReply(w, r, err)
		return
	}
	type row struct {
		ID    int64  `json:"id"`
		Saved string `json:"saved"`
		Size  string `json:"size"`
		Keep  string `json:"keep,omitempty"` // why the user cannot delete it; empty when they can
	}
	keep := ""
	if n.ShareID != 0 {
		keep = "Only the owner of this shared file can delete its older versions."
	} else if n.Permissions&vfs.Delete == 0 {
		keep = "You do not have delete rights on this file."
	}
	rows := make([]row, 0, len(vs))
	for _, v := range vs {
		rows = append(rows, row{ID: v.ID, Saved: when(v.CreatedAt), Size: sizeText(v.Size), Keep: keep})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(rows)
}

func (h *Handler) versionDownload(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	n, err := h.FS.Stat(r.Context(), id.User, r.URL.Query().Get("path"))
	if err != nil {
		versionReply(w, r, err)
		return
	}
	vid, _ := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64)
	f, v, err := h.FS.OpenVersion(r.Context(), id.User, n.Entry.ID, vid)
	if err != nil {
		versionReply(w, r, err)
		return
	}
	defer f.Close()
	ext := path.Ext(n.Entry.Name)
	name := strings.TrimSuffix(n.Entry.Name, ext) + " (" + time.Unix(v.CreatedAt, 0).UTC().Format("2006-01-02 150405") + ")" + ext
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", time.Unix(v.MTime, 0), f)
}

func (h *Handler) versionDelete(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	vid, err := strconv.ParseInt(r.FormValue("version"), 10, 64)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	versionReply(w, r, h.FS.DeleteVersion(r.Context(), id.User, r.FormValue("path"), vid))
}
