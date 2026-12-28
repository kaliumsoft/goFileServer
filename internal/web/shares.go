package web

import (
	"errors"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"time"

	"ncclone/internal/auth"
	"ncclone/internal/dav"
	"ncclone/internal/files"
	"ncclone/internal/vfs"
)

const linkCookie = "ncc_link"

func (h *Handler) registerShares(mux *http.ServeMux) {
	mux.HandleFunc("GET /shares", h.sharesPage)
	mux.HandleFunc("POST /shares", h.shareCreate)
	mux.HandleFunc("POST /shares/{id}/delete", h.shareDelete)
	mux.HandleFunc("POST /shares/{id}/permissions", h.sharePermissions)
	mux.HandleFunc("GET /shares/recipients", h.recipients)
	mux.HandleFunc("GET /zip", h.zipPage)
	mux.HandleFunc("GET /s/{token}", h.linkPage)
	mux.HandleFunc("GET /s/{token}/{rest...}", h.linkPage)
	mux.HandleFunc("POST /s/{token}", h.linkUnlock)
}

type shareRow struct {
	*vfs.Share
	Expires string
	Perms   string
}

func (r shareRow) CanEdit() bool    { return r.Permissions&vfs.Update != 0 }
func (r shareRow) CanCreate() bool  { return r.Permissions&vfs.Create != 0 }
func (r shareRow) CanDelete() bool  { return r.Permissions&vfs.Delete != 0 }
func (r shareRow) CanReshare() bool { return r.Permissions&vfs.SharePermission != 0 }

func (h *Handler) sharesPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login?next="+url.QueryEscape(h.basePath()+"/shares"), http.StatusSeeOther)
		return
	}
	h.renderShares(w, r, id, "", http.StatusOK)
}

func (h *Handler) renderShares(w http.ResponseWriter, r *http.Request, id *auth.Identity, msg string, code int) {
	data := map[string]any{"Active": "shares", "User": id.User, "Message": msg, "Failed": code >= 400, "Path": r.URL.Query().Get("path")}
	if r.Method == http.MethodGet && r.URL.Query().Get("tab") == "incoming" {
		data["Tab"] = "incoming"
		type incomingRow struct{ Name, Owner, Perms, Expires string }
		var incoming []incomingRow
		if in, err := h.FS.IncomingShares(r.Context(), id.User); err == nil {
			for _, i := range in {
				exp := "never"
				if i.Expires != 0 {
					exp = when(i.Expires)
				}
				incoming = append(incoming, incomingRow{i.Name, i.Owner, permText(i.Permissions), exp})
			}
		}
		data["Incoming"] = incoming
	} else {
		data["Tab"] = "outgoing"
		list, err := h.FS.MyShares(r.Context(), id.User)
		if err != nil {
			http.Error(w, "could not list shares", http.StatusInternalServerError)
			return
		}
		rows := make([]shareRow, 0, len(list))
		for _, s := range list {
			row := shareRow{Share: s, Perms: permText(s.Permissions)}
			if s.ExpiresAt != 0 {
				row.Expires = time.Unix(s.ExpiresAt, 0).UTC().Format("2006-01-02")
			}
			rows = append(rows, row)
		}
		data["Shares"] = rows
	}
	h.render(w, code, "shares.html", data)
}

// sharePerms reads the permission checkboxes of the create and edit forms (read is always on).
func sharePerms(r *http.Request) int {
	perms := vfs.Read
	for field, bit := range map[string]int{"edit": vfs.Update, "create": vfs.Create, "delete": vfs.Delete, "reshare": vfs.SharePermission} {
		if r.FormValue(field) != "" {
			perms |= bit
		}
	}
	return perms
}

func (h *Handler) sharePermissions(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	sid, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		err = h.FS.UpdateSharePermissions(r.Context(), id.User, sid, sharePerms(r))
	}
	switch {
	case errors.Is(err, files.ErrNotExist):
		http.NotFound(w, r)
	case err != nil:
		h.renderShares(w, r, id, "Those permissions are not allowed for this share.", http.StatusBadRequest)
	default:
		http.Redirect(w, r, h.basePath()+"/shares", http.StatusSeeOther)
	}
}

// recipients fills the share form's list: every active user or every group. Any signed-in user may see these names.
func (h *Handler) recipients(w http.ResponseWriter, r *http.Request) {
	type option struct {
		Value string `json:"value"`
		Label string `json:"label"`
	}
	id, out := h.session(r), []option{}
	if id == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.FormValue("type") == "group" {
		gs, err := h.Auth.Users.Groups(r.Context())
		if err != nil {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
		for _, g := range gs {
			out = append(out, option{g.Name, g.Name})
		}
	} else {
		us, err := h.Auth.Users.List(r.Context())
		if err != nil {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
		for _, u := range us {
			if u.ID == id.User.ID || u.Disabled {
				continue
			}
			label := u.Username
			if u.DisplayName != "" && u.DisplayName != u.Username {
				label = u.DisplayName + " (" + u.Username + ")"
			}
			out = append(out, option{u.Username, label})
		}
	}
	writeJSON(w, out)
}

// linkPasswordBlocked reports whether a link has had 30 wrong passwords in the last 15 minutes.
func (h *Handler) linkPasswordBlocked(r *http.Request, id int64) bool {
	v, err := h.KV.Get(r.Context(), "lpw:"+strconv.FormatInt(id, 10))
	n, _ := strconv.Atoi(v)
	return err == nil && n >= 30
}

func permText(p int) string {
	s := "read"
	if p&vfs.Update != 0 {
		s += ", edit"
	}
	if p&vfs.Create != 0 {
		s += ", create"
	}
	if p&vfs.Delete != 0 {
		s += ", delete"
	}
	if p&vfs.SharePermission != 0 {
		s += ", reshare"
	}
	return s
}

func (h *Handler) shareCreate(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	perms := sharePerms(r)
	var expires int64
	if d := r.FormValue("expires"); d != "" {
		t, err := time.Parse("2006-01-02", d)
		if err != nil {
			h.renderShares(w, r, id, "Expiry must be a date.", http.StatusBadRequest)
			return
		}
		expires = t.Add(24*time.Hour - time.Second).Unix() // valid through the end of that day (UTC)
	}
	p := path.Clean("/" + r.FormValue("path"))[1:]
	sh, err := h.FS.CreateShare(r.Context(), id.User, p, r.FormValue("type"), r.FormValue("recipient"), perms, expires, r.FormValue("password"))
	switch {
	case err == nil && sh.Type == "link":
		// The link token is stored only as a hash, so the URL is shown here, once.
		h.renderShares(w, r, id, "Link created. Copy it now, it is not shown again: "+h.BaseURL+"/s/"+sh.Token, http.StatusOK)
	case err == nil:
		http.Redirect(w, r, h.basePath()+"/shares", http.StatusSeeOther)
	case errors.Is(err, files.ErrNotExist):
		h.renderShares(w, r, id, "That path does not exist.", http.StatusNotFound)
	case errors.Is(err, vfs.ErrForbidden):
		msg := "You are not allowed to share that."
		if m := files.UserMessage(err); m != "" {
			msg = m
		}
		h.renderShares(w, r, id, msg, http.StatusForbidden)
	case errors.Is(err, vfs.ErrInvalidShare):
		h.renderShares(w, r, id, "Check the path, recipient, permissions and expiry.", http.StatusBadRequest)
	default:
		http.Error(w, "could not create share", http.StatusInternalServerError)
	}
}

func (h *Handler) shareDelete(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	sid, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		err = h.FS.DeleteShare(r.Context(), id.User, sid)
	}
	if err != nil && !errors.Is(err, files.ErrNotExist) {
		http.Error(w, "could not delete share", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, h.basePath()+"/shares", http.StatusSeeOther)
}

// --- public links: unauthenticated; the token (192 bits) is the credential ---------------------------------------

func (h *Handler) linkUnlocked(r *http.Request, sh *vfs.Share) bool {
	if !sh.HasPassword {
		return true
	}
	c, err := r.Cookie(linkCookie)
	if err != nil {
		return false
	}
	id, err := h.KV.Get(r.Context(), "la:"+c.Value)
	return err == nil && id == strconv.FormatInt(sh.ID, 10)
}

func (h *Handler) linkPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	token := r.PathValue("token")
	sh, err := h.FS.LinkPublic(r.Context(), token)
	if err != nil {
		h.Auth.FailLink(r) // unknown tokens count against the caller, so tokens cannot be enumerated
		if h.Auth.LinkThrottled(r) {
			http.Error(w, "too many attempts", http.StatusTooManyRequests)
			return
		}
		h.render(w, http.StatusOK, "message.html", map[string]any{"Title": "Link not found", "Text": "This link does not exist or has expired."})
		return
	}
	if !h.linkUnlocked(r, sh) {
		h.render(w, http.StatusOK, "link_password.html", map[string]any{"Token": token})
		return
	}
	rel := r.PathValue("rest")
	e, err := h.FS.LinkEntry(r.Context(), sh, rel)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !e.IsDir {
		f, err := h.Files.Open(r.Context(), e.StorageID, e.Path)
		if err != nil {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
		defer f.Close()
		dav.SafeDownload(w, e.Name)
		http.ServeContent(w, r, e.Name, time.Unix(e.MTime, 0), f)
		return
	}
	kids, err := h.FS.LinkChildren(r.Context(), e)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	// A link to a big folder must not render every item: the page is public and can be retried freely.
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	nodes := make([]*vfs.Node, 0, len(kids))
	for i := range kids {
		nodes = append(nodes, &vfs.Node{Entry: kids[i]})
	}
	pageNodes, total, pages := listing(nodes, "", "name", false, page)
	page = min(max(page, 1), pages)
	type item struct {
		Name, URL, Size string
		IsDir           bool
	}
	items := make([]item, 0, len(pageNodes))
	base := h.basePath() + "/s/" + token
	for _, k := range pageNodes {
		items = append(items, item{Name: k.Entry.Name, URL: base + "/" + escapePath(path.Join(rel, k.Entry.Name)), Size: sizeText(k.Entry.Size), IsDir: k.Entry.IsDir})
	}
	data := map[string]any{"Title": sh.Name, "Items": items, "Total": total}
	addPager(data, page, pages, func(n int) string {
		u := base
		if rel != "" {
			u += "/" + escapePath(rel)
		}
		if n > 1 {
			u += "?page=" + strconv.Itoa(n)
		}
		return u
	})
	h.render(w, http.StatusOK, "link.html", data)
}

func (h *Handler) linkUnlock(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if h.Auth.LinkThrottled(r) {
		http.Error(w, "too many attempts", http.StatusTooManyRequests)
		return
	}
	sh, err := h.FS.LinkPublic(r.Context(), token)
	if err == nil {
		// Held from the count check to its increment, so parallel guesses cannot all pass the same count.
		mu := auth.KeyLock(strconv.FormatInt(sh.ID, 10))
		mu.Lock()
		defer mu.Unlock()
	}
	if err == nil && h.linkPasswordBlocked(r, sh.ID) {
		http.Error(w, "too many attempts", http.StatusTooManyRequests)
		return
	}
	if err != nil || !h.FS.CheckLinkPassword(r.Context(), sh, r.FormValue("password")) {
		if err == nil {
			h.KV.Incr(r.Context(), "lpw:"+strconv.FormatInt(sh.ID, 10), 15*time.Minute) // guesses per link, from any address
		}
		h.Auth.FailLink(r)
		h.render(w, http.StatusForbidden, "link_password.html", map[string]any{"Token": token, "Error": "Wrong password."})
		return
	}
	sid := auth.RandomToken()
	if err := h.KV.Set(r.Context(), "la:"+sid, strconv.FormatInt(sh.ID, 10), time.Hour); err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	// The path is this link's own, so unlocking another link does not replace this cookie.
	http.SetCookie(w, &http.Cookie{Name: linkCookie, Value: sid, Path: h.basePath() + "/s/" + url.PathEscape(token), MaxAge: 3600, HttpOnly: true, Secure: h.Auth.Secure, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, h.basePath()+"/s/"+url.PathEscape(token), http.StatusSeeOther)
}
