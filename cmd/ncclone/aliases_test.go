package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ncclone/internal/config"
	"ncclone/internal/dbtest"
)

func TestPathAliases(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NCCLONE_ADMIN_USER", "admin")
	t.Setenv("NCCLONE_ADMIN_PASSWORD", "correct-horse-battery")
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	ap, err := newServer(context.Background(), &config.Config{BaseURL: srv.URL, DataDir: dir, FilesPath: "drive"}, dbtest.Open(t))
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	h = ap.handler
	e := &env{t: t, url: srv.URL, user: "admin", pass: "correct-horse-battery", dataDir: dir}

	const root = "/drive/dav/files/admin/"
	big := strings.Repeat("x", 2<<20) // over the 1 MiB cap of everything that is not DAV
	e.expect(e.do("PUT", root+"a.txt", strings.NewReader(big)), 201)
	list := e.expect(e.do("PROPFIND", root, nil, "Depth", "1"), 207)
	if !strings.Contains(list, "<d:href>"+root+"a.txt</d:href>") || strings.Contains(list, "remote.php") {
		t.Fatalf("hrefs: %s", list)
	}
	e.expect(e.do("MOVE", root+"a.txt", nil, "Destination", srv.URL+root+"b.txt"), 201)
	e.expect(e.do("GET", "/remote.php/dav/files/admin/b.txt", nil), 200)
	if s := e.expect(e.do("PROPFIND", "/remote.php/dav/files/admin/", nil, "Depth", "1"), 207); strings.Contains(s, "/drive/") {
		t.Fatalf("legacy hrefs: %s", s)
	}
	if s := e.expect(e.do("GET", "/status", nil), 200); !strings.Contains(s, `"installed":true`) {
		t.Fatalf("status: %s", s)
	}
	e.expect(e.do("POST", "/auth/login/v2", nil), 200)
	if got := logPath("/auth/login/v2/flow/secret", ""); strings.Contains(got, "secret") {
		t.Fatalf("token logged: %s", got)
	}
}

func TestFilesAliasRefusesTakenNames(t *testing.T) {
	for in, want := range map[string]string{"": "files", "/drive/": "drive", "admin": "files", "remote.php": "files", "a/b": "files"} {
		if got := filesAlias(in); got != want {
			t.Errorf("filesAlias(%q) = %q, want %q", in, got, want)
		}
	}
}
