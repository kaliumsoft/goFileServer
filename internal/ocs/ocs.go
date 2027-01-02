// Package ocs serves the Nextcloud OCS and status endpoints the desktop client needs.
package ocs

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/vfs"
)

// DefaultVersion is the advertised Nextcloud version. Clients refuse or warn about old servers, so claim a current one.
const DefaultVersion = "35.0.4"

type Handler struct {
	Auth  *auth.Auth
	Files *files.Service
	FS    *vfs.Service
	// BaseURL builds public link URLs.
	BaseURL string
	// Build is the real version of this server, for our own client. Nextcloud clients see only Version below.
	Build string
	// Version is the advertised Nextcloud version, 3 or 4 numbers as checked by config.Load; empty = DefaultVersion.
	Version string
}

// nextcloud returns the advertised version as status.php sends it (4 numbers, then 3) and its first three numbers.
func (h *Handler) nextcloud() (long, short string, n [3]int) {
	v := h.Version
	if v == "" {
		v = DefaultVersion
	}
	p := strings.Split(v, ".")
	if len(p) == 3 {
		p = append(p, "0")
	}
	for i := range n {
		n[i], _ = strconv.Atoi(p[i])
	}
	return strings.Join(p, "."), strings.Join(p[:3], "."), n
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// Status serves status.php.
func (h *Handler) Status(w http.ResponseWriter, _ *http.Request) {
	long, short, _ := h.nextcloud()
	writeJSON(w, 200, map[string]any{
		"installed": true, "maintenance": false, "needsDbUpgrade": false,
		"version": long, "versionstring": short, "edition": "",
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
	case "/apps/kaliumstorage/version", legacyVersionRoute:
		h.Auth.Require(http.HandlerFunc(h.version)).ServeHTTP(w, r)
	case "/core/apppassword":
		h.Auth.Require(http.HandlerFunc(h.revoke)).ServeHTTP(w, r)
	case "/apps/dav/api/v1/direct":
		h.Auth.Require(http.HandlerFunc(h.direct)).ServeHTTP(w, r)
	case "/apps/files_sharing/api/v1/sharees":
		h.Auth.Require(http.HandlerFunc(h.sharees)).ServeHTTP(w, r)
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
	_, short, n := h.nextcloud()
	reply(w, r, 200, map[string]any{
		"version": map[string]any{"major": n[0], "minor": n[1], "micro": n[2], "string": short, "edition": "", "extendedSupport": false},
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
	reply(w, r, 200, map[string]any{"product": "KaliumStorage", "version": h.Build})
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
