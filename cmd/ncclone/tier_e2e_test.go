package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"ncclone/internal/config"
	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
	"ncclone/internal/slm"
	"ncclone/internal/users"
)

// A file goes to the tier and back through the running server: only the disk shows a difference.
func TestTierThroughWebDAV(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	t.Setenv("NCCLONE_ADMIN_USER", "admin")
	t.Setenv("NCCLONE_ADMIN_PASSWORD", "correct-horse-battery")
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	d := dbtest.Open(t)
	ap, err := newServer(ctx, &config.Config{BaseURL: srv.URL, DataDir: dir}, d)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	h = ap.handler
	e := &env{t: t, url: srv.URL, user: "admin", pass: "correct-horse-battery", dataDir: dir}
	slm.SetTimeScale(24 * 60 * 60) // one policy day is one second
	defer slm.SetTimeScale(1)

	var tier int64
	if err := d.InTx(ctx, func(tx *db.Tx) (err error) {
		if tier, err = ap.files.CreateLocal(ctx, tx, "tier"); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE storages SET slm_only = TRUE WHERE id = ?`, tier)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("PUT", davRoot+"/cold.txt", strings.NewReader("hello tier")), 201)
	before := e.propfind("/cold.txt", "0")
	entry := files.Entry{Path: "cold.txt", Name: "cold.txt"}
	if err := d.QueryRow(ctx, `SELECT id, storage_id, size FROM filecache WHERE path = 'cold.txt'`).Scan(&entry.ID, &entry.StorageID, &entry.Size); err != nil {
		t.Fatal(err)
	}
	p, err := slm.SavePolicy(ctx, d, slm.Policy{Action: "tier", DestinationID: tier, GraceDays: 1, MinimumCopies: 1, TrashDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := slm.CreatePlan(ctx, d, p, slm.PolicyEntries(ctx, d, p))
	if err != nil {
		t.Fatal(err)
	}
	if err := slm.ApprovePlan(ctx, d, plan.ID, p, slm.PolicyEntries(ctx, d, p), 0); err != nil {
		t.Fatal(err)
	}
	if err := slm.EnqueueApprovedPlan(ctx, d, plan.ID); err != nil {
		t.Fatal(err)
	}
	// Each start of the worker runs one tier pass; later passes come a minute apart.
	until := func(what string, done func() bool) {
		t.Helper()
		for range 15 {
			run, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
			slm.Worker{Queue: slm.Queue{DB: d}, Files: ap.files}.Run(run, "tier-e2e")
			cancel()
			if done() {
				return
			}
		}
		t.Fatal(what)
	}
	source := filepath.Join(dir, "home/admin/cold.txt")
	gone := func() bool { _, err := os.Lstat(source); return os.IsNotExist(err) }
	until("the file never moved", gone)

	if after := e.propfind("/cold.txt", "0"); after != before {
		t.Fatalf("PROPFIND changed:\n%s\n%s", before, after)
	}
	us := &users.Service{DB: d, Files: ap.files}
	if _, err := us.Create(ctx, "bob", "", "", "bob-password-123", false); err != nil {
		t.Fatal(err)
	}
	const shares = "/ocs/v2.php/apps/files_sharing/api/v1/shares"
	e.expect(e.do("POST", shares+"?format=json", strings.NewReader("path=/cold.txt&shareType=0&shareWith=bob&permissions=1"), "OCS-APIRequest", "true", "Content-Type", "application/x-www-form-urlencoded"), http.StatusOK)
	shared := &env{t: t, url: srv.URL, user: "bob", pass: "bob-password-123", dataDir: dir}
	sharedListing := shared.expect(shared.do("PROPFIND", "/remote.php/dav/files/bob/cold.txt", nil, "Depth", "0"), http.StatusMultiStatus)
	if first(reETag, sharedListing) != first(reETag, before) {
		t.Fatalf("shared ETag changed after tiering: %s", sharedListing)
	}
	if got := shared.expect(shared.do("GET", "/remote.php/dav/files/bob/cold.txt", nil), 200); got != "hello tier" {
		t.Fatalf("shared GET %q", got)
	}
	if got := e.expect(e.do("GET", davRoot+"/cold.txt", nil, "Range", "bytes=6-9"), 206); got != "tier" {
		t.Fatalf("range %q", got)
	}
	off := filepath.Join(dir, "tier.off")
	ap.files.Close()
	if err := os.Rename(filepath.Join(dir, "tier"), off); err != nil {
		t.Fatal(err)
	}
	if res := e.do("GET", davRoot+"/cold.txt", nil); res.StatusCode != http.StatusLocked {
		t.Fatalf("GET without the tier storage: %d", res.StatusCode)
	}
	os.RemoveAll(filepath.Join(dir, "tier"))
	if err := os.Rename(off, filepath.Join(dir, "tier")); err != nil {
		t.Fatal(err)
	}
	ap.files.Close()

	e.expect(e.do("PUT", davRoot+"/cold.txt", strings.NewReader("new")), 204)
	id := regexp.MustCompile(`<oc:fileid>(\d+)<`).FindStringSubmatch(before)
	if id == nil {
		t.Fatalf("no file id: %s", before)
	}
	const vers = "/remote.php/dav/versions/admin/"
	list := e.expect(e.do("PROPFIND", vers+"versions/"+id[1], nil, "Depth", "1"), 207)
	v := regexp.MustCompile(`/versions/` + id[1] + `/(\d+)`).FindStringSubmatch(list)
	if v == nil {
		t.Fatalf("no version: %s", list)
	}
	e.expect(e.do("MOVE", vers+"versions/"+id[1]+"/"+v[1], nil, "Destination", srv.URL+vers+"restore/"+v[1]), 201)
	if got := e.expect(e.do("GET", davRoot+"/cold.txt", nil), 200); got != "hello tier" {
		t.Fatalf("restored %q", got)
	}
	until("the restored file never moved", gone)

	e.expect(e.do("DELETE", davRoot+"/cold.txt", nil), 204)
	e.expect(e.do("DELETE", "/remote.php/dav/trashbin/admin/trash", nil), 204)
	until("tier objects left after the purge", func() bool {
		var remaining int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies WHERE role='tier'`).Scan(&remaining); err != nil {
			t.Fatal(err)
		}
		return remaining == 0
	})
}
