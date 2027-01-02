package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/auth"
)

func TestLocalNextRejectsExternalURLs(t *testing.T) {
	for _, prefix := range []string{"", "/cloud"} {
		h := &Handler{BaseURL: "http://example.test" + prefix}
		for _, next := range []string{
			"https://evil.example" + prefix + "/",
			"http://evil.example" + prefix + "/",
			"//evil.example" + prefix + "/",
			"relative", "javascript:alert(1)",
		} {
			if got := h.localNext(next); got != prefix+"/" {
				t.Errorf("prefix %q next %q: got %q", prefix, next, got)
			}
		}
		next := prefix + "/account?tab=sessions"
		if got := h.localNext(next); got != next {
			t.Errorf("local next %q: got %q", next, got)
		}
	}
}

func TestPageSecurityHeadersReachClient(t *testing.T) {
	e := browserServer(t, "")
	if err := e.users.Update(context.Background(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body string
		code               int
	}{
		{"GET", "/login", "", http.StatusOK},
		{"GET", "/account", "", http.StatusOK},
		{"GET", "/admin", "", http.StatusOK},
		{"GET", "/shares", "", http.StatusOK},
		{"GET", "/?dir=missing", "", http.StatusNotFound},
		{"GET", "/versions?path=missing", "", http.StatusNotFound},
		{"GET", "/index.php/login/v2/flow/missing", "", http.StatusNotFound},
		{"POST", "/login", "username=alice&password=wrong", http.StatusUnauthorized},
		{"POST", "/account/password", "current=wrong", http.StatusBadRequest},
		{"POST", "/admin/users", "", http.StatusBadRequest},
		{"POST", "/shares", "", http.StatusBadRequest},
		{"POST", "/s/missing", "password=wrong", http.StatusForbidden},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := e.request(tc.method, tc.path, strings.NewReader(tc.body), true)
			if w.Code != tc.code {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.code, w.Body)
			}
			assertPageHeaders(t, w)
		})
	}
	w := httptest.NewRecorder()
	e.web.oidcFail(w, "Sign-in failed", http.StatusBadRequest)
	assertPageHeaders(t, w)
}

func assertPageHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	h := w.Result().Header
	if !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
		h.Get("X-Frame-Options") != "DENY" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("missing page headers on wire: %v", h)
	}
}

func TestAccountPasswordSharesLoginThrottle(t *testing.T) {
	for _, source := range []string{"account", "login"} {
		t.Run(source, func(t *testing.T) {
			e := browserServer(t, "")
			ctx := context.Background()
			// One attempt remains in the same bucket used by both endpoints.
			if err := e.web.KV.Set(ctx, auth.UserKey("192.0.2.1", "alice"), "29", 15*time.Minute); err != nil {
				t.Fatal(err)
			}
			if source == "account" {
				w := e.request("POST", "/account/password", form("current", "wrong"), true)
				if w.Code != http.StatusBadRequest {
					t.Fatalf("last password attempt: %d", w.Code)
				}
			} else {
				e.request("POST", "/login", form("username", "alice", "password", "wrong"), false)
			}
			w := e.request("POST", "/account/password", form("current", "browser-password", "new", "new-account-password", "confirm", "new-account-password"), true)
			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("throttled password change: %d, want 429", w.Code)
			}
			if _, ok, _ := e.users.CheckPassword(ctx, "alice", "browser-password"); !ok {
				t.Fatal("throttled request changed the password")
			}
			w = e.request("POST", "/login", form("username", "alice", "password", "browser-password"), false)
			if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "Too many failed attempts") {
				t.Fatalf("shared login throttle: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestPasswordChangeReportsSessionRevocationFailure(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if err := e.web.Auth.StartSession(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.test/", nil), e.user); err != nil {
		t.Fatal(err)
	}
	d := e.users.DB
	if d.PG {
		if _, err := d.Exec(ctx, `CREATE FUNCTION refuse_session_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test revocation failure'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(ctx, `CREATE TRIGGER refuse_session_delete BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_session_delete()`); err != nil {
			t.Fatal(err)
		}
	} else if _, err := d.Exec(ctx, `CREATE TRIGGER refuse_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(FAIL, 'test revocation failure'); END`); err != nil {
		t.Fatal(err)
	}
	w := e.request("POST", "/account/password", form("current", "browser-password", "new", "new-account-password", "confirm", "new-account-password"), true)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "Password changed") ||
		!strings.Contains(w.Body.String(), "could not be signed out") || strings.Contains(w.Body.String(), "Other browsers were signed out") {
		t.Fatalf("false revocation result: %d %s", w.Code, w.Body)
	}
	if _, ok, _ := e.users.CheckPassword(ctx, "alice", "new-account-password"); !ok {
		t.Fatal("new password should be active despite revocation failure")
	}
	if w := e.request("GET", "/account", nil, true); w.Code != http.StatusOK {
		t.Fatal("revocation failure signed out the current browser")
	}
}

// Storage errors name server paths, S3 endpoints and buckets. They belong in the log, not on an ordinary user's page.
func TestStorageDetailsStayInTheLog(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(t.TempDir(), "private-root")
	must(os.Mkdir(root, 0o750))
	must(e.web.FS.AddMount(ctx, "photos", root, "all", "", false, false))
	_, _, err := e.web.FS.Put(ctx, e.user, "photos/a.txt", strings.NewReader("x"), 1, 0, "", vfsNoCond)
	must(err)
	must(e.web.FS.Delete(ctx, e.user, "photos/a.txt", vfsNoCond))
	items, err := e.web.FS.TrashItems(ctx, e.user)
	must(err)
	if len(items) != 1 {
		t.Fatalf("trash: %+v", items)
	}
	post := func(path string) string {
		t.Helper()
		u, err := url.Parse(e.request("POST", path, form(), true).Header().Get("Location"))
		must(err)
		return u.Query().Get("m")
	}
	restore := "/trash/" + strconv.FormatInt(items[0].ID, 10) + "/restore"

	// A restart while the disk is not mounted.
	e.files.Close()
	must(os.Rename(root, root+".disk"))
	must(os.Mkdir(root, 0o750))
	for _, path := range []string{restore, "/trash/empty"} {
		if msg := post(path); !strings.HasSuffix(msg, ": failed (see the server log)") {
			t.Errorf("%s: %q", path, msg)
		}
	}
	must(os.Remove(root))
	must(os.Rename(root+".disk", root))

	// Ordinary refusals still say why.
	if msg := post(restore); msg != "Restored." {
		t.Fatalf("restore: %q", msg)
	}
	if msg := post(restore); msg != "Could not restore: file does not exist" {
		t.Fatalf("second restore: %q", msg)
	}
}
