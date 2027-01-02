package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/db"
	"kaliumstorage/internal/storage"
)

// TestS3MountFlow uses an S3 bucket mounted for everyone through the real DAV stack.
// Runs only when KALIUMSTORAGE_TEST_S3 holds the JSON config of an existing bucket (same as the storage test).
func TestS3MountFlow(t *testing.T) {
	raw := os.Getenv("KALIUMSTORAGE_TEST_S3")
	if raw == "" {
		t.Skip("KALIUMSTORAGE_TEST_S3 not set")
	}
	var c map[string]any
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	c["Prefix"] = "e2e/t" + time.Now().Format("150405.000000")
	cfg, _ := json.Marshal(c)
	if b, err := storage.Open("s3", string(cfg), ""); err == nil {
		defer b.Remove(context.Background(), "") // drops the test prefix, including the trash and version blobs
	}

	dir := t.TempDir()
	t.Setenv("KALIUMSTORAGE_ADMIN_USER", "admin")
	t.Setenv("KALIUMSTORAGE_ADMIN_PASSWORD", "correct-horse-battery")
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	conf := &config.Config{BaseURL: srv.URL, DataDir: dir}
	conf.Database.Driver, conf.Database.DSN = "sqlite", filepath.Join(dir, "t.db")
	d, err := db.Open("sqlite", conf.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ap, err := newServer(context.Background(), conf, d)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	h = ap.handler
	ctx := context.Background()
	var sid int64
	if err := d.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('s3', ?) RETURNING id`, string(cfg)).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO mounts (storage_id, mount_point) VALUES (?, 's3')`, sid); err != nil {
		t.Fatal(err)
	}

	e := &env{t: t, url: srv.URL, user: "admin", pass: "correct-horse-battery", dataDir: dir}
	p := davRoot + "/s3"
	e.expect(e.do("PUT", p+"/a.txt", strings.NewReader("hello"), "OC-Checksum", "SHA1:aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d"), 201)
	if b := e.expect(e.do("GET", p+"/a.txt", nil), 200); b != "hello" {
		t.Fatalf("GET = %q", b)
	}
	e.expect(e.do("MKCOL", p+"/d", nil), 201)
	e.expect(e.do("MOVE", p+"/a.txt", nil, "Destination", srv.URL+p+"/d/a.txt"), 201)
	e.expect(e.do("COPY", p+"/d/a.txt", nil, "Destination", srv.URL+p+"/b.txt"), 201)
	if l := e.propfind("/s3", "1"); !strings.Contains(l, "b.txt") || strings.Contains(l, "/a.txt") {
		t.Fatalf("listing: %s", l)
	}
	e.expect(e.do("PUT", p+"/b.txt", strings.NewReader("hello2")), 204) // overwrite makes a version
	e.expect(e.do("DELETE", p+"/b.txt", nil), 204)
	e.expect(e.do("GET", p+"/b.txt", nil), 404)
	// Restore from the trash: on S3 this is copy plus delete, so a broken restore would lose data.
	const bin = "/remote.php/dav/trashbin/admin/"
	seg := regexp.MustCompile(`/trash/(b\.txt\.d\d+)`).FindStringSubmatch(e.expect(e.do("PROPFIND", bin+"trash", nil, "Depth", "1"), http.StatusMultiStatus))
	if seg == nil {
		t.Fatal("deleted S3 file not in trashbin")
	}
	e.expect(e.do("MOVE", bin+"trash/"+seg[1], nil, "Destination", srv.URL+bin+"restore/"+seg[1]), 201)
	if b := e.expect(e.do("GET", p+"/b.txt", nil), 200); b != "hello2" {
		t.Fatalf("restored = %q", b)
	}
	if l := e.propfind("/s3/d", "1"); !strings.Contains(l, "a.txt") {
		t.Fatalf("moved file missing: %s", l)
	}
}
