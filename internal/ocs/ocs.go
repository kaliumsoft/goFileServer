// Package ocs serves the Nextcloud OCS and status endpoints the desktop client needs.
package ocs

import (
	"encoding/json"
	"net/http"
	"strings"

	"ncclone/internal/auth"
	"ncclone/internal/files"
	"ncclone/internal/vfs"
)

// Advertised Nextcloud version. The client refuses or warns about old servers, so claim a current one.
const (
	Version       = "30.0.0.0"
	VersionString = "30.0.0"
)

type Handler struct {
	Auth  *auth.Auth
	Files *files.Service
	FS    *vfs.Service
	// BaseURL builds public link URLs.
	BaseURL string
	// Build is the real version of this server, for our own client. Nextcloud clients see only Version above.
	Build string
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func Status(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{
		"installed": true, "maintenance": false, "needsDbUpgrade": false,
		"version": Version, "versionstring": VersionString, "edition": "",
		"productname": "Nextcloud", "extendedSupport": false,
	})
}

// reply writes the OCS envelope. v1 always answers HTTP 200 with statuscode 100 for success;
// v2 mirrors the HTTP status. shortcut: JSON only (the desktop client always asks for JSON); add XML if another client needs it.
func reply(w http.ResponseWriter, r *http.Request, code int, data any) {
	v1 := strings.HasPrefix(r.URL.Path, "/ocs/v1.php/")
	status, sc, msg := "ok", code, "OK"
	if code >= 300 {
		status, msg = "failure", http.StatusText(code)
	}
	httpCode := code
	if v1 {
		httpCode = 200
		if code == 200 {
			sc = 100
		}
	}
	if data == nil {
		data = []any{}
	}
	writeJSON(w, httpCode, map[string]any{"ocs": map[string]any{
		"meta": map[string]any{"status": status, "statuscode": sc, "message": msg},
		"data": data,
	}})
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := r.URL.Path[len("/ocs/v1.php"):] // same length for v2
	switch route {
	case "/cloud/capabilities":
		h.capabilities(w, r)
	case "/cloud/user":
		h.Auth.Require(http.HandlerFunc(h.user)).ServeHTTP(w, r)
	case "/apps/gofileserver/version":
		h.Auth.Require(http.HandlerFunc(h.version)).ServeHTTP(w, r)
	case "/core/apppassword":
		h.Auth.Require(http.HandlerFunc(h.revoke)).ServeHTTP(w, r)
	case "/apps/files_sharing/api/v1/sharees":
		h.Auth.Require(http.HandlerFunc(h.sharees)).ServeHTTP(w, r)
	case "/search/providers":
		h.Auth.Require(http.HandlerFunc(h.searchProviders)).ServeHTTP(w, r)
	case "/search/providers/files/search":
		h.Auth.Require(http.HandlerFunc(h.searchFiles)).ServeHTTP(w, r)
	default:
		if rest, ok := strings.CutPrefix(route, "/apps/files_sharing/api/v1/shares"); ok && (rest == "" || rest[0] == '/') {
			h.Auth.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.shares(w, r, strings.TrimPrefix(rest, "/"))
			})).ServeHTTP(w, r)
			return
		}
		reply(w, r, http.StatusNotFound, nil)
	}
}

func (h *Handler) capabilities(w http.ResponseWriter, r *http.Request) {
	reply(w, r, 200, map[string]any{
		"version": map[string]any{"major": 30, "minor": 0, "micro": 0, "string": VersionString, "edition": "", "extendedSupport": false},
		"capabilities": map[string]any{
			"core": map[string]any{"pollinterval": 60, "webdav-root": "remote.php/webdav"},
			"dav":  map[string]any{"chunking": "1.0"},
			"files_sharing": map[string]any{
				"api_enabled": true, "resharing": true,
				"user":   map[string]any{"send_mail": false, "expire_date": map[string]any{"enabled": true}},
				"group":  map[string]any{"enabled": true},
				"public": map[string]any{"enabled": true, "password": map[string]any{"enforced": false}, "expire_date": map[string]any{"enabled": true}, "send_mail": false, "upload": false},
			},
			"files": map[string]any{
				"bigfilechunking":   false,
				"blacklisted_files": []string{".htaccess"},
				"undelete":          true,
				"versioning":        true,
			},
			"checksums": map[string]any{"supportedTypes": []string{"SHA1"}, "preferredUploadType": "SHA1"},
		},
	})
}

func (h *Handler) user(w http.ResponseWriter, r *http.Request) {
	u := auth.From(r.Context()).User
	var used int64
	if root, err := h.Files.Get(r.Context(), u.HomeStorageID, ""); err == nil {
		used = root.Size
	}
	reply(w, r, 200, map[string]any{
		"id": u.Username, "display-name": u.DisplayName, "displayname": u.DisplayName,
		"email": u.Email, "enabled": true, "groups": []string{},
		"quota": map[string]any{"free": -3, "used": used, "total": -3, "relative": 0, "quota": -3},
	})
}

// version tells a signed-in user what really runs here; strangers must not learn it.
func (h *Handler) version(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		reply(w, r, http.StatusMethodNotAllowed, nil)
		return
	}
	reply(w, r, 200, map[string]any{"product": "goFileServer", "version": h.Build})
}

// revoke is called by the client when the account is removed.
func (h *Handler) revoke(w http.ResponseWriter, r *http.Request) {
	id := auth.From(r.Context())
	if r.Method != http.MethodDelete || id.AppPassword == "" {
		reply(w, r, http.StatusForbidden, nil)
		return
	}
	if err := h.Auth.Users.DeleteAppPassword(r.Context(), id.AppPassword); err != nil {
		reply(w, r, http.StatusInternalServerError, nil)
		return
	}
	reply(w, r, 200, nil)
}
