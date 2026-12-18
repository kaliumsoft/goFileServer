package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"ncclone/internal/dbtest"
	"ncclone/internal/files"
	"ncclone/internal/kv"
	"ncclone/internal/users"
)

func TestSessionStoreErrorIsNotASignOut(t *testing.T) {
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
	working := &Auth{Users: us, KV: kv.New(d)}
	w := httptest.NewRecorder()
	if err := working.StartSession(w, httptest.NewRequest("POST", "/login", nil), u); err != nil {
		t.Fatal(err)
	}
	cookie := w.Result().Cookies()[0]
	request := func() *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(cookie)
		return r
	}
	broken := &Auth{Users: us, KV: kv.Broken(errors.New("store down"))}
	if _, err := broken.Authenticate(request()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("store down: %v, want ErrUnavailable", err)
	}
	for _, c := range []struct {
		a    *Auth
		want int
	}{{broken, http.StatusServiceUnavailable}, {working, http.StatusOK}} {
		rec := httptest.NewRecorder()
		c.a.SessionGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if id, err := c.a.Authenticate(r); err != nil || !id.Cookie {
				t.Errorf("behind the gate: %v", err)
			}
		})).ServeHTTP(rec, request())
		if rec.Code != c.want {
			t.Fatalf("gate: %d, want %d", rec.Code, c.want)
		}
	}
	working.EndSession(httptest.NewRecorder(), request())
	if _, err := working.Authenticate(request()); !errors.Is(err, ErrNoAuth) {
		t.Fatalf("ended session: %v, want ErrNoAuth", err)
	}
}
