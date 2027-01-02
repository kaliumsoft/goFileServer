package ocs

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/kv"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

func envelope(t *testing.T, w *httptest.ResponseRecorder) (int, map[string]any) {
	t.Helper()
	var body struct {
		OCS struct {
			Meta map[string]any `json:"meta"`
		} `json:"ocs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not an OCS envelope: %v: %s", err, w.Body)
	}
	return w.Code, body.OCS.Meta
}

// v1 always answers HTTP 200 and success is statuscode 100; v2 mirrors the HTTP status.
func TestReplyEnvelopeVersions(t *testing.T) {
	for _, tc := range []struct {
		path      string
		code      int
		wantHTTP  int
		wantCode  float64
		wantState string
	}{
		{"/ocs/v1.php/cloud/user", 200, 200, 100, "ok"},
		{"/ocs/v1.php/cloud/user", 404, 200, 404, "failure"},
		{"/ocs/v2.php/cloud/user", 200, 200, 200, "ok"},
		{"/ocs/v2.php/cloud/user", 403, 403, 403, "failure"},
	} {
		w := httptest.NewRecorder()
		reply(w, httptest.NewRequest("GET", tc.path, nil), tc.code, nil)
		code, meta := envelope(t, w)
		if code != tc.wantHTTP || meta["statuscode"] != tc.wantCode || meta["status"] != tc.wantState {
			t.Fatalf("%s %d: HTTP %d meta %v", tc.path, tc.code, code, meta)
		}
	}
}

func TestUnknownRouteIsNotFound(t *testing.T) {
	h := &Handler{}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/ocs/v2.php/nope", nil))
	if _, meta := envelope(t, w); meta["statuscode"] != float64(404) {
		t.Fatalf("unknown route: %v", meta)
	}
}

func TestStatusAndCapabilitiesNeedNoLogin(t *testing.T) {
	w := httptest.NewRecorder()
	(&Handler{}).Status(w, httptest.NewRequest("GET", "/status.php", nil))
	if w.Code != 200 {
		t.Fatalf("status.php: %d", w.Code)
	}
	h := &Handler{}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/ocs/v2.php/cloud/capabilities", nil))
	if code, meta := envelope(t, w); code != 200 || meta["statuscode"] != float64(200) {
		t.Fatalf("capabilities: %d %v", code, meta)
	}
}

func TestShareesRequiresExactUsernameAndSharesSearchLimit(t *testing.T) {
	ctx := t.Context()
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
	if _, err := us.Create(ctx, "bobby", "Robert", "", "test-password-123", false); err != nil {
		t.Fatal(err)
	}
	h := &Handler{Auth: &auth.Auth{Users: us, KV: kv.New(d)}}
	me := &users.User{ID: 42, Username: "alice"}
	ctx = auth.With(ctx, &auth.Identity{User: me})
	check := func(query string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, "GET", "/ocs/v2.php/apps/files_sharing/api/v1/sharees?search="+query, nil)
		h.sharees(w, r)
		var reply struct {
			OCS struct{ Data struct{ Users []any } }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || len(reply.OCS.Data.Users) != want {
			t.Fatalf("search %q: %s, %v", query, w.Body, err)
		}
	}
	check("bob", 0)
	check("Robert", 0)
	r := httptest.NewRequestWithContext(ctx, "GET", "/shares/recipients", nil)
	for range 27 {
		if !h.Auth.AllowRecipientSearch(r, me.ID) {
			t.Fatal("search refused before 30 attempts")
		}
	}
	check("BOBBY", 1)
	check("bobby", 0)
}

// The real version is for signed-in users only, and must not leak into what Nextcloud clients read.
func TestServerVersionNeedsLogin(t *testing.T) {
	const build = "v9.8.7-secret"
	ctx := t.Context()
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
	if _, err := us.Create(ctx, "alice", "", "", "test-password-123", false); err != nil {
		t.Fatal(err)
	}
	h := &Handler{Auth: &auth.Auth{Users: us, KV: kv.New(d)}, Files: fs, Build: build}
	get := func(method, path string, signedIn bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if signedIn {
			r.SetBasicAuth("alice", "test-password-123")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const route = "/apps/kaliumstorage/version"

	// The old route stays for older sync clients. legacy name, removed in 1.1
	if w := get("GET", "/ocs/v2.php"+legacyVersionRoute, true); w.Code != 200 || !strings.Contains(w.Body.String(), `"version":"`+build+`"`) {
		t.Fatalf("legacy route: %d %s", w.Code, w.Body)
	}

	for _, v := range []string{"/ocs/v1.php", "/ocs/v2.php"} {
		if w := get("GET", v+route, false); w.Code != 401 || strings.Contains(w.Body.String(), build) {
			t.Fatalf("%s without sign-in: %d %s", v, w.Code, w.Body)
		}
		w := get("GET", v+route, true)
		want := 200.0
		if v == "/ocs/v1.php" {
			want = 100
		}
		if code, meta := envelope(t, w); code != 200 || meta["statuscode"] != want ||
			!strings.Contains(w.Body.String(), `"data":{"product":"KaliumStorage","version":"`+build+`"}`) {
			t.Fatalf("%s signed in: %d %s", v, code, w.Body)
		}
	}
	w := get("POST", "/ocs/v2.php"+route, true)
	if code, _ := envelope(t, w); code != 405 || strings.Contains(w.Body.String(), build) {
		t.Fatalf("POST: %d %s", code, w.Body)
	}
	status := httptest.NewRecorder()
	(&Handler{}).Status(status, httptest.NewRequest("GET", "/status.php", nil))
	for _, w := range []*httptest.ResponseRecorder{status, get("GET", "/ocs/v2.php/cloud/capabilities", false), get("GET", "/ocs/v2.php/cloud/capabilities", true)} {
		if w.Code != 200 || strings.Contains(w.Body.String(), build) {
			t.Fatalf("public answer: %d %s", w.Code, w.Body)
		}
	}
}

func TestAdvertisedVersion(t *testing.T) {
	for _, tc := range []struct{ set, long, short, numbers string }{
		{"", "35.0.4.0", "35.0.4", `"major":35,"micro":4,"minor":0`},
		{"31.2.5", "31.2.5.0", "31.2.5", `"major":31,"micro":5,"minor":2`},
		{"32.1.0.7", "32.1.0.7", "32.1.0", `"major":32,"micro":0,"minor":1`},
	} {
		h := &Handler{Version: tc.set}
		w := httptest.NewRecorder()
		h.Status(w, httptest.NewRequest("GET", "/status.php", nil))
		for _, want := range []string{`"version":"` + tc.long + `"`, `"versionstring":"` + tc.short + `"`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("%q status.php lacks %s: %s", tc.set, want, w.Body)
			}
		}
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/ocs/v2.php/cloud/capabilities", nil))
		for _, want := range []string{tc.numbers, `"string":"` + tc.short + `"`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("%q capabilities lack %s: %s", tc.set, want, w.Body)
			}
		}
	}
}

func TestExpireDate(t *testing.T) {
	got, ok := expireDate("2027-03-01")
	want := time.Date(2027, 3, 1, 23, 59, 59, 0, time.UTC).Unix()
	if !ok || got != want {
		t.Fatalf("expire 2027-03-01: %d %v, want %d", got, ok, want)
	}
	if got, ok := expireDate("2027-03-01T10:00:00Z"); !ok || got != want {
		t.Fatalf("timestamp suffix not ignored: %d %v", got, ok)
	}
	if got, ok := expireDate(""); !ok || got != 0 {
		t.Fatalf("empty clears: %d %v", got, ok)
	}
	if _, ok := expireDate("tomorrow"); ok {
		t.Fatal("bad date accepted")
	}
}

func TestShareStatusMapping(t *testing.T) {
	for err, want := range map[error]int{
		vfs.ErrForbidden:    403,
		vfs.ErrInvalidShare: 400,
		files.ErrNotExist:   404,
		errors.New("other"): 500,
	} {
		if got := shareStatus(err); got != want {
			t.Fatalf("%v -> %d, want %d", err, got, want)
		}
	}
}
