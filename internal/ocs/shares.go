package ocs

import (
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/auth"
	"ncclone/internal/files"
	"ncclone/internal/vfs"
)

// Nextcloud share types.
const (
	shareUser  = 0
	shareGroup = 1
	shareLink  = 3
)

var typeName = map[int]string{shareUser: "user", shareGroup: "group", shareLink: "link"}

func (h *Handler) shareJSON(r *http.Request, sh *vfs.Share, viewPath string) map[string]any {
	u := auth.From(r.Context()).User
	t, item, mime := shareUser, "file", "application/octet-stream"
	switch sh.Type {
	case "group":
		t = shareGroup
	case "link":
		t = shareLink
	}
	if sh.IsDir {
		item, mime = "folder", "httpd/unix-directory"
	}
	exp := any(nil)
	if sh.ExpiresAt != 0 {
		exp = time.Unix(sh.ExpiresAt, 0).UTC().Format("2006-01-02 15:04:05")
	}
	m := map[string]any{
		"id": strconv.FormatInt(sh.ID, 10), "share_type": t, "uid_owner": u.Username, "displayname_owner": u.DisplayName,
		"permissions": sh.Permissions, "can_edit": sh.Permissions&vfs.Update != 0, "can_delete": true,
		"expiration": exp, "token": sh.Token, "path": "/" + viewPath, "item_type": item, "mimetype": mime,
		"file_target": "/" + sh.Name, "share_with": sh.Recipient, "share_with_displayname": sh.Recipient,
		"password": nil, "send_password_by_talk": false, "hide_download": 0, "note": "", "label": "", "stime": 0,
	}
	if sh.Type == "link" {
		if sh.Token != "" { // only the create reply has the clear token
			m["url"] = strings.TrimSuffix(h.BaseURL, "/") + "/s/" + sh.Token
		}
		m["share_with"] = nil
		m["share_with_displayname"] = nil
	}
	return m
}

func shareStatus(err error) int {
	switch {
	case errors.Is(err, vfs.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, vfs.ErrInvalidShare):
		return http.StatusBadRequest
	case errors.Is(err, files.ErrNotExist):
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func viewPathOf(r *http.Request, key string) string {
	return strings.Trim(path.Clean("/"+r.FormValue(key)), "/")
}

// expireDate parses Nextcloud's YYYY-MM-DD (end of that day, UTC); empty clears.
func expireDate(s string) (int64, bool) {
	if s == "" {
		return 0, true
	}
	d, err := time.Parse("2006-01-02", s[:min(len(s), 10)])
	if err != nil {
		return 0, false
	}
	return d.Add(24*time.Hour - time.Second).Unix(), true
}

// shares serves /apps/files_sharing/api/v1/shares[/{id}].
func (h *Handler) shares(w http.ResponseWriter, r *http.Request, id string) {
	ctx, u := r.Context(), auth.From(r.Context()).User
	switch {
	case r.Method == http.MethodGet && id == "":
		mine, err := h.FS.MyShares(ctx, u)
		if err != nil {
			reply(w, r, http.StatusInternalServerError, nil)
			return
		}
		p := viewPathOf(r, "path")
		var node *vfs.Node
		if r.FormValue("path") != "" {
			if node, err = h.FS.Stat(ctx, u, p); err != nil {
				reply(w, r, shareStatus(err), nil)
				return
			}
		}
		out := []any{}
		for _, sh := range mine {
			if node == nil || sh.FileID == node.Entry.ID {
				out = append(out, h.shareJSON(r, sh, firstNonEmpty(p, sh.Name)))
			}
		}
		reply(w, r, 200, out)
	case r.Method == http.MethodPost && id == "":
		st, err := strconv.Atoi(r.FormValue("shareType"))
		kind, ok := typeName[st]
		if err != nil || !ok {
			reply(w, r, http.StatusBadRequest, nil)
			return
		}
		perms := vfs.Read
		if kind != "link" { // links are read-only (see vfs.CreateShare)
			if v, err := strconv.Atoi(r.FormValue("permissions")); err == nil && v > 0 {
				perms = v & vfs.All
			}
		}
		exp, ok := expireDate(r.FormValue("expireDate"))
		if !ok {
			reply(w, r, http.StatusBadRequest, nil)
			return
		}
		p := viewPathOf(r, "path")
		sh, err := h.FS.CreateShare(ctx, u, p, kind, r.FormValue("shareWith"), perms, exp, r.FormValue("password"))
		if err != nil {
			reply(w, r, shareStatus(err), nil)
			return
		}
		reply(w, r, 200, h.shareJSON(r, sh, p))
	case r.Method == http.MethodDelete && id != "":
		n, err := strconv.ParseInt(id, 10, 64)
		if err == nil {
			err = h.FS.DeleteShare(ctx, u, n)
		}
		if err != nil {
			reply(w, r, shareStatus(err), nil)
			return
		}
		reply(w, r, 200, nil)
	case r.Method == http.MethodPut && id != "":
		n, err := strconv.ParseInt(id, 10, 64)
		exp, ok := expireDate(r.FormValue("expireDate"))
		if err != nil || !ok {
			reply(w, r, http.StatusBadRequest, nil)
			return
		}
		// shortcut: only the expiry is editable; to change permissions, password or recipient delete and re-create the share.
		// A request without expireDate must not be read as "never expires", nor report other edits as done.
		if !r.Form.Has("expireDate") || r.Form.Has("permissions") || r.Form.Has("password") || r.Form.Has("publicUpload") {
			reply(w, r, http.StatusBadRequest, nil)
			return
		}
		if err = h.FS.UpdateShareExpiry(ctx, u, n, exp); err != nil {
			reply(w, r, shareStatus(err), nil)
			return
		}
		reply(w, r, 200, nil)
	default:
		reply(w, r, http.StatusMethodNotAllowed, nil)
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sharees answers the share dialog's recipient search with users and groups matching `search`.
func (h *Handler) sharees(w http.ResponseWriter, r *http.Request) {
	ctx, me := r.Context(), auth.From(r.Context()).User
	q := strings.ToLower(strings.TrimSpace(r.FormValue("search")))
	usersOut, groupsOut := []any{}, []any{}
	if len(q) >= 3 { // no browsing/enumerating the directory with 1-2 letter searches
		if us, err := h.Auth.Users.List(ctx); err == nil {
			for _, u := range us {
				if len(usersOut) < 25 && u.ID != me.ID && !u.Disabled && (strings.Contains(strings.ToLower(u.Username), q) || strings.Contains(strings.ToLower(u.DisplayName), q)) {
					usersOut = append(usersOut, map[string]any{"label": u.DisplayName, "value": map[string]any{"shareType": shareUser, "shareWith": u.Username}})
				}
			}
		}
		if gs, err := h.Auth.Users.Groups(ctx); err == nil {
			for _, g := range gs {
				if strings.Contains(strings.ToLower(g.Name), q) {
					groupsOut = append(groupsOut, map[string]any{"label": g.Name, "value": map[string]any{"shareType": shareGroup, "shareWith": g.Name}})
				}
			}
		}
	}
	reply(w, r, 200, map[string]any{"exact": map[string]any{"users": []any{}, "groups": []any{}}, "users": usersOut, "groups": groupsOut})
}
