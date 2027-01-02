package web

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"kaliumstorage/internal/config"
)

func TestMapClaims(t *testing.T) {
	c := config.OIDCProvider{GroupsClaim: "groups", AdminGroups: []string{"ks-admins"}, AdminClaim: "is_admin"}
	p, g, admin := mapClaims(c, map[string]any{"preferred_username": "ann", "name": "Ann", "email": "a@x.test", "groups": []any{"staff", "ks-admins", 7}})
	if p.Username != "ann" || p.DisplayName != "Ann" || p.Email != "a@x.test" || !admin || !reflect.DeepEqual(g, []string{"staff", "ks-admins"}) {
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

// An identity provider that accepts a request but never answers must not hang sign-ins.
func TestOIDCSilentProviderTimesOut(t *testing.T) {
	defer func(d time.Duration) { oidcClient.Timeout = d }(oidcClient.Timeout)
	oidcClient.Timeout = 200 * time.Millisecond
	b64 := base64.RawURLEncoding.EncodeToString
	for _, silent := range []string{"/.well-known/openid-configuration", "/token", "/keys"} {
		t.Run(silent, func(t *testing.T) {
			release := make(chan struct{})
			var idp *httptest.Server
			idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case silent:
					<-release
				case "/token":
					claims, _ := json.Marshal(map[string]any{"iss": idp.URL, "aud": "c", "exp": time.Now().Add(time.Hour).Unix()})
					jwt := b64([]byte(`{"alg":"RS256"}`)) + "." + b64(claims) + "." + b64([]byte("sig"))
					json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": jwt})
				default:
					json.NewEncoder(w).Encode(map[string]any{"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token",
						"jwks_uri": idp.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
				}
			}))
			defer idp.Close()
			defer close(release) // runs before Close, which waits for the blocked handlers
			env := browserServer(t, "")
			env.web.OIDC = []config.OIDCProvider{{ID: "idp", IssuerURL: idp.URL, ClientID: "c"}}
			mux := http.NewServeMux()
			env.web.initOIDC(mux)
			serve := func(req *http.Request) <-chan *httptest.ResponseRecorder {
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, req)
					done <- rec
				}()
				return done
			}
			wait := func(done <-chan *httptest.ResponseRecorder, want int) *httptest.ResponseRecorder {
				t.Helper()
				select {
				case rec := <-done:
					if rec.Code != want {
						t.Fatalf("got %d, want %d", rec.Code, want)
					}
					return rec
				case <-time.After(5 * time.Second):
					t.Fatal("sign-in hangs")
					return nil
				}
			}
			start := func() <-chan *httptest.ResponseRecorder {
				return serve(httptest.NewRequest("GET", "/login/oidc/idp", nil))
			}
			if silent == "/.well-known/openid-configuration" {
				first, second := start(), start()
				wait(first, http.StatusBadGateway)
				wait(second, http.StatusBadGateway)
				return
			}
			state := wait(start(), http.StatusFound).Result().Cookies()[0]
			req := httptest.NewRequest("GET", "/login/oidc/idp/callback?code=x&state="+state.Value, nil)
			req.AddCookie(state)
			wait(serve(req), http.StatusUnauthorized)
		})
	}
}
