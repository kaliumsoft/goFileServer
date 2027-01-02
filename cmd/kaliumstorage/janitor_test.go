package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/dbtest"
)

// The hourly janitor round must really remove expired trash (retention.trash_days).
func TestJanitorPrunesExpiredTrash(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KALIUMSTORAGE_ADMIN_USER", "admin")
	t.Setenv("KALIUMSTORAGE_ADMIN_PASSWORD", "correct-horse-battery")
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	cfg := &config.Config{BaseURL: srv.URL, DataDir: dir}
	cfg.Retention.TrashDays = 1
	d := dbtest.Open(t)
	ap, err := newServer(context.Background(), cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	h = ap.handler
	e := &env{t: t, url: srv.URL, user: "admin", pass: "correct-horse-battery", dataDir: dir}

	e.expect(e.do("PUT", davRoot+"/old.txt", strings.NewReader("x")), 201)
	e.expect(e.do("DELETE", davRoot+"/old.txt", nil), 204)
	const bin = "/remote.php/dav/trashbin/admin/trash"
	count := func() int {
		return strings.Count(e.expect(e.do("PROPFIND", bin, nil, "Depth", "1"), http.StatusMultiStatus), "old.txt")
	}
	if count() == 0 {
		t.Fatal("deleted file not in the trash")
	}
	if _, err := d.Exec(context.Background(), `UPDATE trash SET deleted_at = 1`); err != nil {
		t.Fatal(err)
	}
	janitorTick(context.Background(), ap.kv, cfg.UploadTempDir(), dir, ap.prune, func(context.Context) {}, 1) // not hourly: nothing happens
	if count() == 0 {
		t.Fatal("pruned on a non-hourly round")
	}
	janitorTick(context.Background(), ap.kv, cfg.UploadTempDir(), dir, ap.prune, func(context.Context) {}, 0)
	if count() != 0 {
		t.Fatal("expired trash survived the hourly janitor round")
	}
}

func TestWebBodiesAreLimitedButDAVIsNot(t *testing.T) {
	h := limitBodies(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := http.MaxBytesReader(w, r.Body, 1<<30).Read(make([]byte, 2<<20)); err != nil && strings.Contains(err.Error(), "too large") {
			http.Error(w, "limited", http.StatusRequestEntityTooLarge)
		}
	}))
	big := strings.Repeat("x", 2<<20)
	for path, want := range map[string]int{"/login": 413, "/remote.php/dav/files/a/b": 200} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(big)))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
}

func TestMain(m *testing.M) { dbtest.Main(m) }
