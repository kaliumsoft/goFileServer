package web

import (
	"errors"
	"kaliumstorage/internal/config"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/users"
)

func (h *Handler) registerAccount(mux *http.ServeMux) {
	mux.HandleFunc("GET /account", h.accountPage)
	mux.HandleFunc("GET /activity", h.activityPage)
	mux.HandleFunc("GET /notifications", h.notificationsPage)
	mux.HandleFunc("GET /notifications/count", h.notificationCount)
	mux.HandleFunc("POST /account/password", h.accountPassword)
	mux.HandleFunc("POST /account/oidc/{id}", h.oidcLink)
	mux.HandleFunc("POST /account/oidc/{id}/unlink", h.oidcUnlink)
	mux.HandleFunc("POST /account/profile", h.accountProfile)
	mux.HandleFunc("POST /account/sessions/{id}/revoke", h.sessionRevoke)
	mux.HandleFunc("POST /account/sessions/revoke-others", h.sessionRevokeOthers)
	mux.HandleFunc("POST /account/apppasswords", h.accountAppPassword)
	mux.HandleFunc("POST /account/apppasswords/{id}/revoke", h.accountRevoke)
}

func (h *Handler) accountPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login?next="+url.QueryEscape(h.basePath()+"/account"), http.StatusSeeOther)
		return
	}
	h.renderAccount(w, r, id, "", false, http.StatusOK)
}

func (h *Handler) renderAccount(w http.ResponseWriter, r *http.Request, id *auth.Identity, msg string, ok bool, code int, newToken ...string) {
	tab := r.URL.Query().Get("tab")
	if r.Method == http.MethodPost {
		tab = "profile"
		switch r.Pattern {
		case "POST /account/password":
			tab = "password"
		case "POST /account/apppasswords":
			tab = "apps"
		}
	}
	if tab != "apps" && tab != "sessions" && tab != "password" {
		tab = "profile"
	}
	data := map[string]any{"Tab": tab, "Active": "account", "User": id.User, "Message": msg, "Success": ok}
	if used, quota, err := h.FS.Usage(r.Context(), id.User); err == nil {
		data["UsedText"] = sizeText(used)
		if quota >= 0 {
			data["QuotaText"], data["QuotaUsed"], data["QuotaMax"] = sizeText(quota), used, quota
		}
	}
	if tab == "profile" {
		linked, err := h.Auth.Users.LinkedProviders(r.Context(), id.User.ID)
		if err != nil {
			http.Error(w, "could not load linked logins", http.StatusServiceUnavailable)
			return
		}
		data["Linked"] = linked[id.User.ID]
		if id.User.HasPassword() {
			var available []config.OIDCProvider
			for _, p := range h.oidcConfigs() {
				if !slices.Contains(linked[id.User.ID], p.ID) {
					available = append(available, config.OIDCProvider{ID: p.ID, Name: p.Name})
				}
			}
			data["Providers"] = available
		}
	}
	if tab == "apps" {
		type row struct {
			ID                  int64
			Name, Created, Used string
		}
		var apps []row
		if all, err := h.Auth.Users.AppPasswords(r.Context()); err == nil {
			for _, a := range all {
				if a.UserID == id.User.ID {
					used := "never"
					if a.LastUsed != 0 {
						used = when(a.LastUsed)
					}
					apps = append(apps, row{a.ID, a.Name, when(a.CreatedAt), used})
				}
			}
		}
		data["AppPasswords"] = apps
		if len(newToken) > 0 {
			data["NewToken"] = newToken[0]
		}
	} else if tab == "sessions" {
		type sessionRow struct {
			ID                 int64
			Created, IP, Agent string
			Current            bool
		}
		var sessions []sessionRow
		if list, err := h.Auth.Sessions(r, id.User); err == nil {
			for _, x := range list {
				sessions = append(sessions, sessionRow{x.ID, when(x.Created), x.IP, x.Agent, x.Current})
			}
		}
		data["Sessions"] = sessions
	}
	data["Email"] = id.User.Email
	data["DisplayName"] = id.User.DisplayName
	h.render(w, code, "account.html", data)
}

// accountPassword changes the signed-in user's own password; the current one must be given again.
// Other browser sessions and all app passwords are revoked; the current browser session stays signed in.
func (h *Handler) accountPassword(w http.ResponseWriter, r *http.Request) {
	id := h.confirmAccountPassword(w, r)
	if id == nil {
		return
	}
	if r.FormValue("new") != r.FormValue("confirm") {
		h.renderAccount(w, r, id, "The new passwords do not match.", false, http.StatusBadRequest)
		return
	}
	switch err := h.Auth.Users.ChangePassword(r.Context(), id.User.ID, r.FormValue("new")); {
	case errors.Is(err, users.ErrWeakPassword):
		h.renderAccount(w, r, id, "The new password must be 10 to 72 characters.", false, http.StatusBadRequest)
	case err != nil:
		http.Error(w, "could not change password", http.StatusInternalServerError)
	default:
		if err := h.Auth.RevokeOtherSessions(r, id.User); err != nil {
			h.renderAccount(w, r, id, "Password changed, but other browsers could not be signed out. Try signing them out from your account page.", false, http.StatusInternalServerError)
			return
		}
		h.renderAccount(w, r, id, "Password changed. Other browsers and desktop clients were signed out.", true, http.StatusOK)
	}
}

func (h *Handler) confirmAccountPassword(w http.ResponseWriter, r *http.Request) *auth.Identity {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil
	}
	defer h.Auth.AttemptLock(r)() // one guess at a time per address, as at sign-in
	if h.Auth.Throttled(r, id.User.Username) {
		h.renderAccount(w, r, id, "Too many failed attempts. Try again later.", false, http.StatusTooManyRequests)
		return nil
	}
	_, ok, err := h.Auth.Users.CheckPassword(r.Context(), id.User.Username, r.FormValue("current"))
	if err != nil {
		slog.WarnContext(r.Context(), "account password check failed", "err", err)
		h.renderAccount(w, r, id, "The password could not be checked. Try again.", false, http.StatusServiceUnavailable)
		return nil
	}
	if !ok {
		h.Auth.Fail(r, id.User.Username)
		h.renderAccount(w, r, id, "Current password is wrong, or this account signs in with SSO and has no password.", false, http.StatusBadRequest)
		return nil
	}
	return id
}

// accountAppPassword makes an app password for the signed-in user and shows it once, in the response itself.
func (h *Handler) accountAppPassword(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	name = strings.ToValidUTF8(name[:min(len(name), 200)], "") // drops a character the cut split
	if name == "" {
		name = "kaliumstorage-sync"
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
	w.Header().Set("Cache-Control", "no-store")
	h.renderAccount(w, r, id, "App password created.", true, http.StatusOK, pw)
}

// accountRevoke removes one of the signed-in user's own app passwords (other users' ids are treated as missing).
func (h *Handler) accountRevoke(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	all, err := h.Auth.Users.AppPasswords(r.Context())
	if err != nil {
		http.Error(w, "could not list app passwords", http.StatusInternalServerError)
		return
	}
	for _, a := range all {
		if a.ID == n && a.UserID == id.User.ID {
			if err := h.Auth.Users.RevokeAppPassword(r.Context(), n); err != nil {
				http.Error(w, "could not revoke", http.StatusInternalServerError)
				return
			}
			http.Redirect(w, r, h.basePath()+"/account?tab=apps", http.StatusSeeOther)
			return
		}
	}
	http.NotFound(w, r)
}

type activityRow struct{ When, Who, What, Path string }

// activityPage lists the newest events on the user's files (own actions and other people's changes in their storage).
func (h *Handler) activityPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login?next="+url.QueryEscape(h.basePath()+"/activity"), http.StatusSeeOther)
		return
	}
	const page = 100
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) > 200 {
		q = q[:200]
	}
	list, stop, err := h.FS.Activity(r.Context(), id.User, page+1, before, after, q)
	if err != nil {
		http.Error(w, "could not load activity", http.StatusInternalServerError)
		return
	}
	// Older and Newer are the ids just past the rows shown (0 = no such page). The extra row fetched to detect
	// another page is the oldest one when paging back from the newest, the newest one when paging forward.
	// A search that stopped at its read limit (stop) continues from where it stopped, even with few or no rows.
	var next, prev int64
	if after > 0 {
		if len(list) > page {
			list, prev = list[len(list)-page:], list[len(list)-page].ID
		} else {
			prev = stop
		}
		next = after + 1 // the row we came from is older than these
		if len(list) > 0 {
			next = list[len(list)-1].ID
		}
	} else {
		if len(list) > page {
			list, next = list[:page], list[page-1].ID
		} else {
			next = stop
		}
		if before > 0 {
			prev = before - 1
			if len(list) > 0 {
				prev = list[0].ID
			}
		}
	}
	rows := make([]activityRow, 0, len(list))
	for _, e := range list {
		who := e.Actor
		if e.Actor == id.User.Username {
			who = "You"
		}
		rows = append(rows, activityRow{When: time.Unix(e.At, 0).UTC().Format("02 Jan 2006, 15:04:05"), Who: who, What: e.Kind, Path: "Home/" + e.Path})
	}
	h.render(w, http.StatusOK, "activity.html", map[string]any{"Active": "activity", "User": id.User, "Rows": rows, "Next": next, "Prev": prev, "Q": q})
}

type notificationRow struct {
	When, Message, Link string
	Unread              bool
}

// notificationsPage lists the user's messages and marks them seen once shown.
func (h *Handler) notificationsPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login?next="+url.QueryEscape(h.basePath()+"/notifications"), http.StatusSeeOther)
		return
	}
	list, err := h.FS.Notifications(r.Context(), id.User, 100)
	if err != nil {
		http.Error(w, "could not load notifications", http.StatusInternalServerError)
		return
	}
	rows := make([]notificationRow, 0, len(list))
	for _, n := range list {
		rows = append(rows, notificationRow{When: when(n.At), Message: n.Message, Link: h.basePath() + n.Link, Unread: n.Unread})
	}
	h.render(w, http.StatusOK, "notifications.html", map[string]any{"Active": "notifications", "User": id.User, "Rows": rows})
	_ = h.FS.MarkNotificationsSeen(r.Context(), id.User)
}

// notificationCount feeds the header badge: {"n": unread}.
func (h *Handler) notificationCount(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	n, _ := h.FS.UnreadNotifications(r.Context(), id.User)
	writeJSON(w, map[string]int{"n": n})
}

func (h *Handler) accountProfile(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := h.Auth.Users.SetProfile(r.Context(), id.User.ID, r.FormValue("display_name"), r.FormValue("email")); err != nil {
		h.renderAccount(w, r, id, "That name or email is not valid.", false, http.StatusBadRequest)
		return
	}
	fresh, err := h.Auth.Users.ByID(r.Context(), id.User.ID)
	if err == nil {
		id.User = fresh
	}
	h.renderAccount(w, r, id, "Profile saved.", true, http.StatusOK)
}

func (h *Handler) sessionRevoke(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || h.Auth.RevokeSession(r.Context(), id.User, n) != nil {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, h.basePath()+"/account?tab=sessions", http.StatusSeeOther)
}

func (h *Handler) sessionRevokeOthers(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := h.Auth.RevokeOtherSessions(r, id.User); err != nil {
		http.Error(w, "could not sign the other browsers out", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, h.basePath()+"/account?tab=sessions", http.StatusSeeOther)
}
