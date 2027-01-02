package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/config"
	"kaliumstorage/internal/users"
)

const oidcCookie = "ks_oidc"

// A request context has no deadline, so only a client timeout frees sign-ins from a silent identity provider.
var oidcClient = &http.Client{Timeout: 10 * time.Second}

// oidcProvider discovers its issuer lazily so an unreachable IdP never stops the server from starting.
type oidcProvider struct {
	cfg  config.OIDCProvider
	once sync.Mutex
	prov *oidc.Provider
}

func (p *oidcProvider) provider(ctx context.Context) (*oidc.Provider, error) {
	p.once.Lock()
	defer p.once.Unlock()
	if p.prov != nil {
		return p.prov, nil
	}
	// The provider keeps this context's client for its later key fetches.
	prov, err := oidc.NewProvider(oidc.ClientContext(ctx, oidcClient), p.cfg.IssuerURL)
	if err != nil {
		return nil, err
	}
	p.prov = prov
	return prov, nil
}

func (h *Handler) oidcByID(id string) *oidcProvider {
	h.oidcMu.RLock()
	defer h.oidcMu.RUnlock()
	for _, p := range h.oidc {
		if p.cfg.ID == id {
			return p
		}
	}
	return nil
}

// initOIDC is called by Register.
func (h *Handler) initOIDC(mux *http.ServeMux) {
	h.reloadOIDC(context.Background())
	mux.HandleFunc("GET /login/oidc/{id}", h.oidcStart)
	mux.HandleFunc("GET /login/oidc/{id}/callback", h.oidcCallback)
}

// reloadOIDC rebuilds the active providers: config file first, then the ones saved on the admin page.
// A provider whose settings did not change keeps its discovery cache; a file id wins over a saved one.
func (h *Handler) reloadOIDC(ctx context.Context) {
	all := append([]config.OIDCProvider(nil), h.OIDC...)
	saved, err := h.Auth.Users.OIDCProviders(ctx)
	if err != nil {
		slog.Error("oidc providers", "err", err)
	}
	for _, c := range saved {
		if !slices.ContainsFunc(h.OIDC, func(f config.OIDCProvider) bool { return f.ID == c.ID }) {
			all = append(all, c)
		}
	}
	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()
	old := h.oidc
	h.oidc = nil
	for _, c := range all {
		i := slices.IndexFunc(old, func(p *oidcProvider) bool { return reflect.DeepEqual(p.cfg, c) })
		if i >= 0 {
			h.oidc = append(h.oidc, old[i])
		} else {
			h.oidc = append(h.oidc, &oidcProvider{cfg: c})
		}
	}
}

// oidcConfigs lists the active providers for the login page.
func (h *Handler) oidcConfigs() []config.OIDCProvider {
	h.oidcMu.RLock()
	defer h.oidcMu.RUnlock()
	out := make([]config.OIDCProvider, len(h.oidc))
	for i, p := range h.oidc {
		out[i] = p.cfg
	}
	return out
}

func (h *Handler) oauthConfig(p *oidcProvider, prov *oidc.Provider) *oauth2.Config {
	scopes := p.cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	}
	return &oauth2.Config{
		ClientID: p.cfg.ClientID, ClientSecret: p.cfg.ClientSecret, Endpoint: prov.Endpoint(), Scopes: scopes,
		RedirectURL: strings.TrimSuffix(h.BaseURL, "/") + "/login/oidc/" + url.PathEscape(p.cfg.ID) + "/callback",
	}
}

type oidcState struct {
	Provider, Nonce, Verifier, Next string
	LinkUser                        int64
	SessionHash, Issuer, ClientID   string
}

func (h *Handler) oidcFail(w http.ResponseWriter, msg string, code int) {
	h.render(w, code, "message.html", map[string]any{"Title": "Sign-in failed", "Text": msg})
}

func (h *Handler) oidcLink(w http.ResponseWriter, r *http.Request) {
	if id := h.confirmAccountPassword(w, r); id != nil {
		h.beginOIDC(w, r, id.User.ID)
	}
}

func (h *Handler) oidcUnlink(w http.ResponseWriter, r *http.Request) {
	id := h.confirmAccountPassword(w, r)
	if id == nil {
		return
	}
	if err := h.Auth.Users.UnlinkOIDC(r.Context(), id.User.ID, r.PathValue("id")); err != nil {
		h.renderAccount(w, r, id, "Could not remove this sign-in. Reload the page and try again.", false, http.StatusBadRequest)
		return
	}
	h.renderAccount(w, r, id, "Sign-in removed. To sign out anyone who used it, change your password.", true, http.StatusOK)
}

func (h *Handler) oidcStart(w http.ResponseWriter, r *http.Request) {
	h.beginOIDC(w, r, 0)
}

func (h *Handler) beginOIDC(w http.ResponseWriter, r *http.Request, linkUser int64) {
	p := h.oidcByID(r.PathValue("id"))
	if p == nil {
		http.NotFound(w, r)
		return
	}
	if !h.Auth.OIDCStartAllowed(r) {
		h.oidcFail(w, "Too many sign-in attempts from this address. Try again later.", http.StatusTooManyRequests)
		return
	}
	prov, err := p.provider(r.Context())
	if err != nil {
		slog.Error("oidc discovery", "provider", p.cfg.ID, "err", err)
		h.oidcFail(w, "The sign-in service is not reachable. Try again later.", http.StatusBadGateway)
		return
	}
	state, nonce, verifier := auth.RandomToken(), auth.RandomToken(), oauth2.GenerateVerifier()
	st := oidcState{Provider: p.cfg.ID, Nonce: nonce, Verifier: verifier, Next: h.localNext(r.URL.Query().Get("next"))}
	opts := []oauth2.AuthCodeOption{oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)}
	if linkUser != 0 {
		st.LinkUser, st.SessionHash = linkUser, auth.SessionHash(r)
		st.Issuer, st.ClientID = p.cfg.IssuerURL, p.cfg.ClientID
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"))
	}
	b, _ := json.Marshal(st)
	if err := h.KV.Set(r.Context(), "oidc:"+state, string(b), 10*time.Minute); err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	// The cookie ties the callback to THIS browser; without it an attacker could log a victim into the attacker's account.
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: state, Path: "/", MaxAge: 600, HttpOnly: true, Secure: h.Auth.Secure, SameSite: http.SameSiteLaxMode})
	status := http.StatusFound
	if linkUser != 0 {
		status = http.StatusSeeOther
	}
	http.Redirect(w, r, h.oauthConfig(p, prov).AuthCodeURL(state, opts...), status)
}

func (h *Handler) oidcCallback(w http.ResponseWriter, r *http.Request) {
	p := h.oidcByID(r.PathValue("id"))
	if p == nil {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	state := r.URL.Query().Get("state")
	c, cerr := r.Cookie(oidcCookie)
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: h.Auth.Secure})
	raw, kerr := h.KV.Take(ctx, "oidc:"+state) // single use
	var st oidcState
	if state == "" || cerr != nil || c.Value != state || kerr != nil || json.Unmarshal([]byte(raw), &st) != nil || st.Provider != p.cfg.ID {
		h.oidcFail(w, "The sign-in request expired or did not start in this browser. Start again.", http.StatusBadRequest)
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		h.oidcFail(w, "The identity provider refused the sign-in.", http.StatusUnauthorized)
		return
	}
	prov, err := p.provider(ctx)
	if err != nil {
		h.oidcFail(w, "The sign-in service is not reachable. Try again later.", http.StatusBadGateway)
		return
	}
	tok, err := h.oauthConfig(p, prov).Exchange(oidc.ClientContext(ctx, oidcClient), r.URL.Query().Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		slog.Warn("oidc exchange", "provider", p.cfg.ID, "err", err)
		h.oidcFail(w, "Sign-in could not be completed.", http.StatusUnauthorized)
		return
	}
	rawID, _ := tok.Extra("id_token").(string)
	idt, err := prov.Verifier(&oidc.Config{ClientID: p.cfg.ClientID}).Verify(oidc.ClientContext(ctx, oidcClient), rawID)
	if err != nil || idt.Nonce != st.Nonce {
		slog.Warn("oidc verify", "provider", p.cfg.ID, "err", err)
		h.oidcFail(w, "Sign-in could not be verified.", http.StatusUnauthorized)
		return
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		h.oidcFail(w, "Sign-in could not be verified.", http.StatusUnauthorized)
		return
	}
	if st.LinkUser != 0 {
		id := h.session(r)
		if id == nil || id.User.ID != st.LinkUser || auth.SessionHash(r) != st.SessionHash || p.cfg.IssuerURL != st.Issuer || p.cfg.ClientID != st.ClientID {
			h.oidcFail(w, "The session or provider changed. Start linking again from your profile.", http.StatusForbidden)
			return
		}
		err := h.Auth.Users.LinkOIDC(ctx, id.User.ID, st.SessionHash, p.cfg.ID, idt.Subject)
		if errors.Is(err, users.ErrExists) {
			h.renderAccount(w, r, id, "This sign-in is already linked. Ask an administrator to merge duplicate accounts.", false, http.StatusConflict)
			return
		}
		if err != nil {
			h.oidcFail(w, "Could not link this sign-in. Start again from your profile.", http.StatusBadRequest)
			return
		}
		h.renderAccount(w, r, id, "Sign-in linked. You can now use this provider to sign in to your account.", true, http.StatusOK)
		return
	}
	profile, groups, admin := mapClaims(p.cfg, claims)
	u, err := h.Auth.Users.ProvisionOIDC(ctx, p.cfg.ID, idt.Subject, profile, groups, admin)
	if err != nil || u.Disabled {
		if err != nil {
			slog.Error("oidc provision", "provider", p.cfg.ID, "err", err)
		}
		h.oidcFail(w, "This account cannot sign in.", http.StatusForbidden)
		return
	}
	if err := h.Auth.StartSession(w, r, u); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, h.localNext(st.Next), http.StatusSeeOther)
}

func claimString(m map[string]any, key, fallback string) string {
	if key == "" {
		key = fallback
	}
	s, _ := m[key].(string)
	return s
}

// mapClaims turns provider claims into a profile, group names and the admin flag.
// Admin = member of one of AdminGroups, or a true boolean AdminClaim.
func mapClaims(c config.OIDCProvider, m map[string]any) (users.OIDCProfile, []string, bool) {
	profile := users.OIDCProfile{
		Username:    claimString(m, c.UsernameClaim, "preferred_username"),
		DisplayName: claimString(m, c.DisplayNameClaim, "name"),
		Email:       claimString(m, c.EmailClaim, "email"),
	}
	var groups []string
	if c.GroupsClaim != "" {
		if list, ok := m[c.GroupsClaim].([]any); ok {
			for _, g := range list {
				if s, ok := g.(string); ok && s != "" {
					groups = append(groups, s)
				}
			}
		}
	}
	admin := false
	for _, g := range groups {
		for _, a := range c.AdminGroups {
			admin = admin || g == a
		}
	}
	if c.AdminClaim != "" {
		if b, ok := m[c.AdminClaim].(bool); ok && b {
			admin = true
		}
	}
	return profile, groups, admin
}
