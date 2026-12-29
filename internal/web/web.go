// Package web serves the browser file manager, login/logout and Nextcloud Login Flow v2.
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sync/singleflight"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"ncclone/internal/auth"
	"ncclone/internal/config"
	"ncclone/internal/files"
	"ncclone/internal/kv"
	"ncclone/internal/logs"
	"ncclone/internal/telemetry"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

//go:embed templates/*.html static/*
var tmplFS embed.FS

var tmpl = template.Must(template.New("").Funcs(template.FuncMap{
	// css inlines the one stylesheet: no extra request and no base-path handling on nested routes.
	"bytes":    sizeText,
	"initial":  initial,
	"unixDate": func(t int64) string { return time.Unix(t, 0).UTC().Format("2006-01-02 15:04") },
	"css":      func() template.CSS { b, _ := tmplFS.ReadFile("static/app.css"); return template.CSS(b) },
}).ParseFS(tmplFS, "templates/*.html"))

const flowTTL = 20 * time.Minute

// initial is the letter shown for a user without a picture.
func initial(u *users.User) string {
	for _, c := range u.DisplayName + u.Username {
		return strings.ToUpper(string(c))
	}
	return ""
}

type Handler struct {
	Auth      *auth.Auth
	Version   string
	Commit    string
	BuildDate string
	KV        *kv.Store
	Files     *files.Service
	FS        *vfs.Service
	OIDC      []config.OIDCProvider
	oidc      []*oidcProvider
	oidcMu    sync.RWMutex
	BaseURL   string
	// Thumbnail retry timing; 0 = 4 hours and 24 hours.
	ThumbRetryAfter, ThumbGiveUpAfter time.Duration
	thumbFlight                       singleflight.Group
	jobs                              jobSet
	rescan                            rescanState
	SLMWorker                         bool // this server processes mirror and tier jobs
}

func (h *Handler) Register(mux *http.ServeMux) {
	h.initOIDC(mux)
	h.registerShares(mux)
	h.registerAdmin(mux)
	h.registerSLMAdmin(mux)
	h.registerLifecycle(mux)
	h.registerAccount(mux)
	h.registerSearch(mux)
	h.registerFavorites(mux)
	h.registerThumbs(mux)
	h.registerAvatars(mux)
	h.registerJobs(mux)
	mux.HandleFunc("GET /login", h.loginPage)
	mux.HandleFunc("POST /login", h.login)
	mux.HandleFunc("POST /logout", h.logout)
	mux.HandleFunc("GET /{$}", h.home)
	mux.HandleFunc("POST /index.php/login/v2", h.flowStart)
	mux.HandleFunc("POST /index.php/login/v2/poll", h.flowPoll)
	mux.HandleFunc("GET /index.php/login/v2/flow/{token}", h.flowPage)
	mux.HandleFunc("POST /index.php/login/v2/grant", h.flowGrant)
	for _, name := range []string{"files.js", "admin.js", "shares.js", "notify.js", "confirm.js", "favicon.png", "apple-touch-icon.png"} {
		body, _ := tmplFS.ReadFile("static/" + name)
		contentType := "text/javascript; charset=utf-8"
		if path.Ext(name) == ".png" {
			contentType = "image/png"
		}
		mux.HandleFunc("GET /static/"+name, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Write(body)
		})
	}
}

func render(w http.ResponseWriter, code int, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY") // the grant page must not be clickjackable
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Pages use only their own scripts and styles (inline style attributes, no inline scripts). Extra protection
	// on top of template escaping.
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
	w.WriteHeader(code)
	if err := tmpl.ExecuteTemplate(w, name, data); err != nil {
		slog.Error("template", "name", name, "err", err)
	}
}

func (h *Handler) basePath() string {
	u, _ := url.Parse(h.BaseURL)
	return strings.TrimRight(u.Path, "/")
}

func (h *Handler) render(w http.ResponseWriter, code int, name string, data map[string]any) {
	data["BasePath"] = h.basePath()
	if user, _ := data["User"].(*users.User); user != nil && user.IsAdmin {
		data["Version"], data["Commit"], data["BuildDate"] = h.Version, h.Commit, h.BuildDate
	}
	render(w, code, name, data)
}

// localNext only allows paths inside this server's public prefix (no open redirect).
func (h *Handler) localNext(s string) string {
	u, err := url.Parse(s)
	base := h.basePath()
	// The path is stored in the kv for unauthenticated requests.
	if err == nil && len(s) <= 2048 && !u.IsAbs() && u.Host == "" && strings.HasPrefix(u.Path, "/") &&
		!strings.HasPrefix(u.Path, "//") && !strings.ContainsAny(u.Path, "\\\r\n") &&
		(base == "" || path.Clean(u.Path) == base || strings.HasPrefix(path.Clean(u.Path), base+"/")) {
		return s
	}
	return base + "/"
}

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	h.render(w, http.StatusOK, "login.html", map[string]any{"Next": h.localNext(r.URL.Query().Get("next")), "Providers": h.oidcConfigs()})
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	next := h.localNext(r.FormValue("next"))
	if !h.Auth.SameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	// Reuse the Basic-auth path so throttling and disabled-user checks are identical.
	r.SetBasicAuth(r.FormValue("username"), r.FormValue("password"))
	id, err := h.Auth.Authenticate(r)
	if err != nil || id.AppPassword != "" { // app passwords are for clients, not browser logins
		if err == nil {
			logs.AuthEvent(r.Context(), slog.LevelWarn, "sign-in refused: app password used in the browser", id.User.Username)
		}
		msg := "Wrong username or password."
		if err == auth.ErrThrottled {
			msg = "Too many failed attempts. Try again later."
		}
		if err == auth.ErrUnavailable {
			msg = "Sign-in is temporarily unavailable. Try again shortly."
		}
		h.render(w, http.StatusUnauthorized, "login.html", map[string]any{"Next": next, "Error": msg, "Username": r.FormValue("username"), "Providers": h.oidcConfigs()})
		return
	}
	if err := h.Auth.StartSession(w, r, id.User); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if h.Auth.SameOrigin(r) {
		h.Auth.EndSession(w, r)
	}
	http.Redirect(w, r, h.basePath()+"/login", http.StatusSeeOther)
}

// session returns the logged-in browser user, or nil.
func (h *Handler) session(r *http.Request) *auth.Identity {
	if _, err := r.Cookie("ncc_session"); err != nil {
		return nil
	}
	id, err := h.Auth.Authenticate(r)
	if err != nil || !id.Cookie {
		return nil
	}
	return id
}

func (h *Handler) home(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		next := h.basePath() + r.URL.RequestURI()
		http.Redirect(w, r, h.basePath()+"/login?"+url.Values{"next": {next}}.Encode(), http.StatusSeeOther)
		return
	}
	p := r.URL.Query().Get("dir")
	if p == "." {
		p = ""
	}
	if p != "" && (!fs.ValidPath(p) || strings.ContainsAny(p, "\\\x00")) {
		http.Error(w, "invalid folder path", http.StatusBadRequest)
		return
	}
	var mountWarnings []map[string]any
	browseCtx := r.Context()
	if p == "" {
		warned := make(map[int64]bool)
		browseCtx = vfs.WithMountWarnings(browseCtx, func(m vfs.MountWarning) {
			// Root resolution runs again after the path locks are acquired.
			if warned[m.StorageID] {
				return
			}
			warned[m.StorageID] = true
			recordPerfRequestError(m.Err)
			message := "This mounted folder is unavailable. An administrator can review it."
			if id.User.IsAdmin {
				message = m.Err.Error()
			}
			mountWarnings = append(mountWarnings, map[string]any{"Point": m.Point, "Storage": m.StorageID, "Message": message, "Admin": id.User.IsAdmin, "AcceptEmpty": errors.Is(m.Err, files.ErrEmptyStorage)})
		})
	}
	_, kids, err := h.FS.Browse(browseCtx, id.User, p)
	if errors.Is(err, files.ErrNotExist) || errors.Is(err, files.ErrNotDir) || errors.Is(err, files.ErrInvalid) || errors.Is(err, vfs.ErrForbidden) {
		h.render(w, http.StatusNotFound, "message.html", map[string]any{"Title": "Folder not found", "Text": "This folder may have been moved or deleted."})
		return
	}
	if err != nil {
		recordPerfRequestError(err)
		slog.Log(r.Context(), telemetry.RequestErrorLevel(r.Context(), err), "file browser", "err", err)
		http.Error(w, "could not open folder", http.StatusInternalServerError)
		return
	}
	crumbs := []breadcrumb{{Name: "Home", URL: h.folderURL("")}}
	if p != "" {
		parts := strings.Split(p, "/")
		for i, name := range parts {
			crumbs = append(crumbs, breadcrumb{Name: name, URL: h.folderURL(strings.Join(parts[:i+1], "/"))})
		}
	}
	crumbs[len(crumbs)-1].Current = true
	davRoot := h.basePath() + "/remote.php/dav/files/" + url.PathEscape(id.User.Username) + "/"
	currentDAV := davRoot + escapePath(p)
	if p != "" {
		currentDAV += "/"
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	key := r.URL.Query().Get("sort")
	if key != "size" && key != "mtime" {
		key = "name"
	}
	desc := r.URL.Query().Get("desc") == "1"
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	kids, total, pages := listing(kids, q, key, desc, page)
	page = min(max(page, 1), pages)
	st := listState{Dir: p, Query: q, Sort: key, Desc: desc, Page: page}
	sortLink := func(k string) string {
		s := st
		s.Sort, s.Desc, s.Page = k, k == key && !desc, 1
		return h.listURL(s)
	}
	favs, _ := h.FS.FavoriteIDs(r.Context(), id.User)
	items := make([]fileItem, 0, len(kids))
	for _, k := range kids {
		e := k.Entry
		item := fileItem{Entry: e, ViewPath: k.ViewPath, DAVURL: davRoot + escapePath(k.ViewPath), SizeText: sizeText(e.Size),
			Modified:  time.Unix(e.MTime, 0).UTC().Format("02 Jan 2006, 15:04"),
			Timestamp: time.Unix(e.MTime, 0).UTC().Format(time.RFC3339), Favorite: favs[e.ID],
			CanEdit: k.Permissions&vfs.Update != 0,
			NoMove:  k.MountRoot || k.Permissions&vfs.Delete == 0} // mount, group folder and share roots, and read-only items
		item.URL = item.DAVURL
		if e.IsDir {
			item.URL = h.folderURL(k.ViewPath)
		}
		items = append(items, item)
	}
	data := map[string]any{"Active": "files", "User": id.User, "BasePath": h.basePath(), "Items": items, "Crumbs": crumbs, "CurrentDAV": currentDAV, "DAVRoot": davRoot, "ViewPath": strings.Trim(p, "/"),
		"Total": total, "Page": page, "Pages": pages, "Query": q, "SortKey": key, "SortDesc": desc,
		"SortName": sortLink("name"), "SortSize": sortLink("size"), "SortMTime": sortLink("mtime"), "MountWarnings": mountWarnings}
	pageURL := func(n int) string {
		s := st
		s.Page = n
		return h.listURL(s)
	}
	addPager(data, page, pages, pageURL)
	if used, quota, err := h.FS.Usage(r.Context(), id.User); err == nil {
		data["UsedText"] = sizeText(used)
		if held := h.FS.Held(id.User); held > 0 {
			data["HeldText"], data["QuotaHeld"] = sizeText(held), held
		}
		if quota >= 0 {
			data["QuotaText"], data["QuotaUsed"], data["QuotaMax"] = sizeText(quota), used, quota
		}
	}
	h.render(w, http.StatusOK, "home.html", data)
}

// addPager sets what the "pager" template needs, except Total.
func addPager(data map[string]any, page, pages int, pageURL func(int) string) {
	data["Pages"] = pages
	if page > 1 {
		data["FirstURL"], data["PrevURL"] = pageURL(1), pageURL(page-1)
	}
	if page < pages {
		data["NextURL"], data["LastURL"] = pageURL(page+1), pageURL(pages)
	}
	var links []pageLink
	for _, n := range pageNumbers(page, pages) {
		links = append(links, pageLink{N: n, URL: pageURL(n), Current: n == page})
	}
	data["PageLinks"] = links
}

// pageLink is one number in the pager; N 0 is a gap.
type pageLink struct {
	N       int
	URL     string
	Current bool
}

type breadcrumb struct {
	Name, URL string
	Current   bool
}

type fileItem struct {
	*files.Entry
	ViewPath                                   string // path in the user's tree (Entry.Path is the physical one)
	URL, DAVURL, SizeText, Modified, Timestamp string
	Favorite, NoMove, CanEdit                  bool
}

func (h *Handler) folderURL(p string) string {
	if p == "" {
		return h.basePath() + "/"
	}
	return h.basePath() + "/?" + url.Values{"dir": {p}}.Encode()
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func sizeText(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	for _, unit := range units {
		v /= 1024
		if v < 1024 || unit == "EiB" {
			return fmt.Sprintf("%.1f %s", v, unit)
		}
	}
	return ""
}

// --- Login Flow v2 ---------------------------------------------------------
// kv "lf:<loginToken>" -> flow JSON (poll token, client name); "lfp:<pollToken>" -> "" while pending, result JSON once granted.

type flow struct {
	Expires int64  `json:"expires"` // unix seconds; the poll result gets the time left, not a fresh flowTTL
	Poll    string `json:"poll"`
	Client  string `json:"client"` // the User-Agent of whoever started the flow: not verified
	IP      string `json:"ip"`     // the address that started it, shown on the grant page so the user can tell
}

func (h *Handler) flowStart(w http.ResponseWriter, r *http.Request) {
	if !h.Auth.FlowStartAllowed(r) {
		http.Error(w, "too many login flows, try again later", http.StatusTooManyRequests)
		return
	}
	login, poll := auth.RandomToken(), auth.RandomToken()
	client := r.UserAgent()
	if len(client) > 200 { // the header can be 1 MiB and nobody is logged in yet
		client = client[:200]
	}
	f, _ := json.Marshal(flow{Expires: time.Now().Add(flowTTL).Unix(), Poll: poll, Client: client, IP: h.Auth.ClientIP(r)})
	if h.KV.Set(r.Context(), "lf:"+login, string(f), flowTTL) != nil || h.KV.Set(r.Context(), "lfp:"+poll, "", flowTTL) != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"poll":  map[string]string{"token": poll, "endpoint": h.BaseURL + "/index.php/login/v2/poll"},
		"login": h.BaseURL + "/index.php/login/v2/flow/" + login,
	})
}

func (h *Handler) flowPoll(w http.ResponseWriter, r *http.Request) {
	key := "lfp:" + r.FormValue("token")
	v, err := h.KV.Get(r.Context(), key)
	if err != nil || v == "" {
		http.Error(w, "not found", http.StatusNotFound) // unknown or still pending
		return
	}
	if v, err = h.KV.Take(r.Context(), key); err != nil { // the credentials are handed out exactly once
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, json.RawMessage(v))
}

func (h *Handler) flowPage(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	raw, err := h.KV.Get(r.Context(), "lf:"+token)
	if err != nil {
		h.render(w, http.StatusNotFound, "message.html", map[string]any{"Title": "Link expired", "Text": "This login link is invalid or has expired. Start the login again from your client."})
		return
	}
	id := h.session(r)
	if id == nil {
		next := h.basePath() + r.URL.Path
		http.Redirect(w, r, h.basePath()+"/login?"+url.Values{"next": {next}}.Encode(), http.StatusSeeOther)
		return
	}
	var f flow
	json.Unmarshal([]byte(raw), &f)
	h.render(w, http.StatusOK, "grant.html", map[string]any{"User": id.User, "Token": token, "Client": f.Client, "IP": f.IP})
}

func (h *Handler) flowGrant(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	raw, err := h.KV.Take(r.Context(), "lf:"+r.FormValue("token"))
	if err != nil {
		h.render(w, http.StatusOK, "message.html", map[string]any{"Title": "Link expired", "Text": "Start the login again from your client."})
		return
	}
	var f flow
	json.Unmarshal([]byte(raw), &f)
	name := f.Client
	if len(name) > 200 {
		name = name[:200]
	}
	pw, err := h.Auth.Users.NewAppPassword(r.Context(), id.User.ID, name)
	if err != nil {
		http.Error(w, "could not create app password", http.StatusInternalServerError)
		return
	}
	// A revoke that ran meanwhile deleted this session; the new app password must not outlive it.
	if !h.Auth.SessionLive(r) {
		h.Auth.Users.DeleteAppPassword(r.Context(), pw)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	res, _ := json.Marshal(map[string]string{"server": h.BaseURL, "loginName": id.User.Username, "appPassword": pw})
	left := time.Until(time.Unix(f.Expires, 0))
	if left <= 0 {
		h.Auth.Users.DeleteAppPassword(r.Context(), pw)
		http.Error(w, "login flow expired", http.StatusGone)
		return
	}
	if err := h.KV.Set(r.Context(), "lfp:"+f.Poll, string(res), left); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	h.render(w, http.StatusOK, "message.html", map[string]any{"Title": "Account connected", "Text": "You can close this window and return to your client."})
}
