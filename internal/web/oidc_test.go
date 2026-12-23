package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"ncclone/internal/config"
)

func TestMapClaims(t *testing.T) {
	c := config.OIDCProvider{GroupsClaim: "groups", AdminGroups: []string{"ncc-admins"}, AdminClaim: "is_admin"}
	p, g, admin := mapClaims(c, map[string]any{"preferred_username": "ann", "name": "Ann", "email": "a@x.test", "groups": []any{"staff", "ncc-admins", 7}})
	if p.Username != "ann" || p.DisplayName != "Ann" || p.Email != "a@x.test" || !admin || !reflect.DeepEqual(g, []string{"staff", "ncc-admins"}) {
		t.Fatalf("got %+v %v %v", p, g, admin)
	}
	if _, _, admin = mapClaims(c, map[string]any{"groups": []any{"staff"}}); admin {
		t.Fatal("admin without admin group")
	}
	if _, _, admin = mapClaims(c, map[string]any{"is_admin": true}); !admin {
		t.Fatal("admin claim ignored")
	}
	if _, _, admin = mapClaims(c, map[string]any{"is_admin": "true"}); admin {
		t.Fatal("string admin claim accepted")
	}
	c.UsernameClaim = "upn"
	if p, _, _ = mapClaims(c, map[string]any{"upn": "ann@corp", "preferred_username": "x"}); p.Username != "ann@corp" {
		t.Fatalf("custom username claim ignored: %q", p.Username)
	}
}

func TestOIDCCallbackRequiresBrowserBoundState(t *testing.T) {
	env := browserServer(t, "")
	env.web.OIDC = []config.OIDCProvider{{ID: "idp", IssuerURL: "http://127.0.0.1:1", ClientID: "c"}}
	mux := http.NewServeMux()
	env.web.initOIDC(mux)
	for _, tc := range []struct{ name, url, cookie string }{
		{"no state", "/login/oidc/idp/callback", ""},
		{"state without cookie", "/login/oidc/idp/callback?state=abc&code=x", ""},
		{"cookie mismatch", "/login/oidc/idp/callback?state=abc&code=x", "other"},
		{"unknown provider", "/login/oidc/nope/callback?state=abc", "abc"},
	} {
		req := httptest.NewRequest("GET", tc.url, nil)
		if tc.cookie != "" {
			req.AddCookie(&http.Cookie{Name: oidcCookie, Value: tc.cookie})
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Fatalf("%s: got %d", tc.name, rec.Code)
		}
		if c := rec.Result().Cookies(); tc.name != "unknown provider" && (len(c) == 0 || c[0].MaxAge >= 0) {
			t.Fatalf("%s: state cookie not cleared", tc.name)
		}
	}
}

// A sign-on start stores a row before anyone has signed in, so one address must not make unlimited starts.
func TestOIDCStartIsLimitedPerAddress(t *testing.T) {
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token",
			"jwks_uri": idp.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	}))
	defer idp.Close()
	env := browserServer(t, "")
	env.web.OIDC = []config.OIDCProvider{{ID: "idp", IssuerURL: idp.URL, ClientID: "c"}}
	mux := http.NewServeMux()
	env.web.initOIDC(mux)
	start := func(addr string) int {
		req := httptest.NewRequest("GET", "/login/oidc/idp?next=/", nil)
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 1; i <= 200; i++ {
		if code := start("203.0.113.9:1000"); code != http.StatusFound {
			t.Fatalf("start %d: %d", i, code)
		}
	}
	if code := start("203.0.113.9:2000"); code != http.StatusTooManyRequests {
		t.Fatalf("start 201: %d", code)
	}
	if code := start("203.0.113.10:1000"); code != http.StatusFound {
		t.Fatalf("another address: %d", code)
	}
}
