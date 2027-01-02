package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/kv"
	"kaliumstorage/internal/users"
)

func TestForwardedRequestsRequireTrustedProxy(t *testing.T) {
	a := &Auth{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}}
	gate := a.SessionGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		peer, forwarded string
		want            int
	}{
		{"192.0.2.2:80", "", 204},
		{"192.0.2.2:80", "192.0.2.3", 400},
		{"192.0.2.1:80", "invalid", 400},
		{"192.0.2.1:80", "192.0.2.3", 204},
	} {
		r := httptest.NewRequest("GET", "http://example.test/", nil)
		r.RemoteAddr = tc.peer
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%+v: got %d", tc, w.Code)
		}
	}
}

// A browser session lives in the sessions table alone: it works until it is ended, deleted, or older than sessionTTL.
func TestBrowserSessionEndsWhenRowGoesOrAges(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fs.Close)
	us := &users.Service{DB: d, Files: fs}
	u, err := us.Create(ctx, "alice", "", "", "test-password-123", false)
	if err != nil {
		t.Fatal(err)
	}
	a := &Auth{Users: us, KV: kv.New(d)}
	w := httptest.NewRecorder()
	if err := a.StartSession(w, httptest.NewRequest("POST", "/login", nil), u); err != nil {
		t.Fatal(err)
	}
	cookie := w.Result().Cookies()[0]
	request := func() *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(cookie)
		return r
	}
	if id, err := a.Authenticate(request()); err != nil || !id.Cookie {
		t.Fatalf("fresh session: %v", err)
	}
	if _, err := d.Exec(ctx, `UPDATE sessions SET created_at = ?`, time.Now().Add(-sessionTTL-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(request()); !errors.Is(err, ErrNoAuth) {
		t.Fatalf("aged session: %v, want ErrNoAuth", err)
	}
	if _, err := d.Exec(ctx, `UPDATE sessions SET created_at = ?`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	a.EndSession(httptest.NewRecorder(), request())
	if _, err := a.Authenticate(request()); !errors.Is(err, ErrNoAuth) {
		t.Fatalf("ended session: %v, want ErrNoAuth", err)
	}
}
