package main

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"ncclone/internal/config"
	"ncclone/internal/dbtest"
	"ncclone/internal/users"
)

// The real version is for signed-in users only, and must not leak into what Nextcloud clients read.
func TestServerVersionNeedsLogin(t *testing.T) {
	const build = "v9.8.7-secret"
	old := version
	version = build
	defer func() { version = old }()
	d := dbtest.Open(t)
	// A path prefix in base_url, as behind a reverse proxy.
	ap, err := newServer(t.Context(), &config.Config{BaseURL: "http://files.example.test/cloud", DataDir: t.TempDir()}, d)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	if _, err := (&users.Service{DB: d, Files: ap.files}).Create(t.Context(), "alice", "", "", "test-password-123", false); err != nil {
		t.Fatal(err)
	}
	get := func(method, path string, signedIn bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/cloud"+path, nil)
		if signedIn {
			r.SetBasicAuth("alice", "test-password-123")
		}
		w := httptest.NewRecorder()
		ap.handler.ServeHTTP(w, r)
		return w
	}
	const route = "/api/sync/v1/version"

	if w := get("GET", route, false); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), build) {
		t.Fatalf("without sign-in: %d %s", w.Code, w.Body)
	}
	w := get("GET", route, true)
	if w.Code != http.StatusOK || w.Body.String() != `{"product":"goFileServer","version":"`+build+`"}`+"\n" ||
		w.Header().Get("Content-Type") != "application/json; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("signed in: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if w := get("POST", route, true); w.Code != http.StatusMethodNotAllowed || strings.Contains(w.Body.String(), build) {
		t.Fatalf("POST: %d %s", w.Code, w.Body)
	}
	// The old address is gone: the usual OCS 404, which v1 sends with HTTP 200.
	for path, want := range map[string]struct {
		code int
		meta string
	}{
		"/ocs/v1.php/apps/gofileserver/version": {200, `"statuscode":404`},
		"/ocs/v2.php/apps/gofileserver/version": {404, `"statuscode":404`},
	} {
		if w := get("GET", path, true); w.Code != want.code || !strings.Contains(w.Body.String(), want.meta) || strings.Contains(w.Body.String(), build) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	for _, signedIn := range []bool{false, true} {
		for _, path := range []string{"/status.php", "/ocs/v2.php/cloud/capabilities"} {
			if w := get("GET", path, signedIn); w.Code != http.StatusOK || strings.Contains(w.Body.String(), build) {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body)
			}
		}
	}
}

func TestVersionText(t *testing.T) {
	oldV, oldC, oldD := version, commit, buildDate
	defer func() { version, commit, buildDate = oldV, oldC, oldD }()
	version, commit, buildDate = "1.2.3", "abcde42", "2026-12-26T12:00:00Z"
	want := "ncclone\nVersion: 1.2.3\nCommit: abcde42\nBuilt (UTC): 2026-12-26T12:00:00Z\nGo and platform: " +
		runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n"
	if got := versionText(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
