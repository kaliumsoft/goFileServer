package slm

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"
	"testing"

	"ncclone/internal/files"
)

const day = 24 * 60 * 60

// newS3Source is newLiveTier with the source on S3 too: S3 source, local first tier, S3 second tier. It returns the
// prefix for the second tier. The cleanup of newLiveTier removes both.
func newS3Source(t *testing.T) (tierFixture, string) {
	t.Helper()
	f, prefix := newLiveTier(t)
	var raw string
	if err := f.d.QueryRow(f.ctx, `SELECT config FROM storages WHERE id=?`, f.destB).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	config, err := storageConfigUnder("s3", raw, path.Join(prefix, "source"))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE storages SET kind='s3', config=? WHERE id=?`, config, f.source)
	if err := f.fs.InvalidateBackend(f.source); err != nil {
		t.Fatal(err)
	}
	return f, path.Join(prefix, "cold")
}

// approve saves a whole-storage tier policy and approves it.
func (f *tierFixture) approve(t *testing.T, targets ...Destination) {
	t.Helper()
	p, err := SavePolicy(f.ctx, f.d, Policy{ID: f.p.ID, Action: "tier", SourceScope: "storage", StorageID: f.source, MinimumCopies: 1, TrashDays: 5, Destinations: targets})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.p = p
	f.pass(t)
}

// idle lets n days pass without any access, then moves what is due.
func (f tierFixture) idle(t *testing.T, n int64) {
	t.Helper()
	f.age(t, n*day)
	f.exec(t, `UPDATE slm_tiered SET entered_at = entered_at - ?`, n*day)
	f.pass(t)
}

// placed fails unless the bytes of name are only on the storage want (the source counts as one).
func (f tierFixture) placed(t *testing.T, name string, want int64) {
	t.Helper()
	b, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	_, err = files.Raw(b).Stat(f.ctx, name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	got := f.source
	if err != nil {
		if err := f.d.QueryRow(f.ctx, `SELECT c.storage_id FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE t.storage_id=? AND t.path=? AND t.released`, f.source, name).Scan(&got); err != nil {
			t.Fatalf("%s is neither on the source nor on a tier: %v", name, err)
		}
	}
	if got != want {
		t.Fatalf("%s is on storage %d, want %d", name, got, want)
	}
}

// clientView is what a client compares to decide whether it must download a file again, and the recorded hash.
type clientView struct {
	id, size, mtime int64
	etag, sha256    string
}

func (f tierFixture) view(t *testing.T, name string) (v clientView) {
	t.Helper()
	if err := f.d.QueryRow(f.ctx, `SELECT id,size,mtime,etag,sha256 FROM filecache WHERE storage_id=? AND path=?`, f.source, name).Scan(&v.id, &v.size, &v.mtime, &v.etag, &v.sha256); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return v
}

// open lists every folder of the source, as clients do: that compares the index with the storage.
func (f tierFixture) openFolders(t *testing.T) {
	t.Helper()
	if _, err := f.fs.Rescan(f.ctx, f.source); err != nil {
		t.Fatal(err)
	}
}

func (f tierFixture) entry(t *testing.T, name string) *files.Entry {
	t.Helper()
	e, err := f.fs.Get(f.ctx, f.source, name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return e
}

// runDrain starts a drain and runs passes until it is done.
func (f tierFixture) runDrain(t *testing.T, from, to int64) {
	t.Helper()
	if _, err := StartTierDrain(f.ctx, f.d, f.p.ID, from, to); err != nil {
		t.Fatal(err)
	}
	f.finishDrain(t)
}

func (f tierFixture) finishDrain(t *testing.T) {
	t.Helper()
	var v TierDrain
	for range 50 {
		if err := f.w.tier(f.ctx); err != nil {
			t.Fatal(err)
		}
		drains, err := ListTierDrains(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		if v = drains[f.p.ID]; v.State == "done" {
			return
		}
	}
	t.Fatalf("drain did not finish: %+v", v)
}

func s3SourceFiles() map[string]string {
	return map[string]string{
		"a.txt":           "one",
		"docs/deep/b.txt": "nested",                                          // a folder that ends up with moved files only
		"photo.raw":       strings.Repeat("raw photo bytes.", 1<<20) + "end", // over 16 MiB: sent to S3 in parts
	}
}

func (f tierFixture) putAll(t *testing.T, want map[string]string) map[string]clientView {
	t.Helper()
	for _, dir := range []string{"docs", "docs/deep"} {
		if _, err := f.fs.Mkdir(f.ctx, f.source, dir); err != nil {
			t.Fatal(err)
		}
	}
	views := map[string]clientView{}
	for name, body := range want {
		f.put(t, name, body, 10)
		views[name] = f.view(t, name)
	}
	return views
}

// same fails when a file reads differently, or looks changed to a client, after its folders were opened.
func (f tierFixture) same(t *testing.T, when string, want map[string]string, views map[string]clientView) {
	t.Helper()
	f.openFolders(t)
	for name, body := range want {
		if f.read(t, name) != body {
			t.Fatalf("%s: %s has other content", when, name)
		}
		if got := f.view(t, name); got != views[name] {
			t.Errorf("%s: %s looks changed to clients:\n got %+v\nwant %+v", when, name, got, views[name])
		}
	}
}

func TestS3SourceTierLive(t *testing.T) {
	f, cold := newS3Source(t)
	want := s3SourceFiles()
	views := f.putAll(t, want)
	f.approve(t, Destination{StorageID: f.destA, Priority: 1, IdleDays: 10}, Destination{StorageID: f.destB, Prefix: cold, Priority: 2, IdleDays: 30})
	for name := range want {
		f.placed(t, name, f.source)
	}
	f.idle(t, 10)
	for name := range want {
		f.placed(t, name, f.destA)
	}
	f.same(t, "first tier", want, views)
	f.idle(t, 30)
	for name := range want {
		f.placed(t, name, f.destB)
	}
	f.same(t, "second tier", want, views)

	// A restart must open the S3 source although it holds no file of its own any more.
	restarted, err := files.New(f.ctx, f.d, f.fs.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restarted.Close() })
	f.fs = restarted
	f.w = Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	f.same(t, "restart", want, views)

	var owner int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO users(username,display_name,password_hash,created_at) VALUES('u','u','',0) RETURNING id`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.fs.Move(f.ctx, f.entry(t, "docs"), "papers", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.fs.CopyTo(f.ctx, f.entry(t, "a.txt"), f.source, "copy.txt", false); err != nil {
		t.Fatal(err)
	}
	trashed, err := f.fs.Trash(f.ctx, f.entry(t, "papers"), owner, "papers")
	if err != nil {
		t.Fatal(err)
	}
	f.put(t, "a.txt", "two", 20)
	f.placed(t, "a.txt", f.source)
	f.openFolders(t)
	if f.read(t, "a.txt") != "two" || f.read(t, "copy.txt") != "one" {
		t.Fatal("an overwrite changed the copy, or was lost")
	}
	if _, err := f.fs.RestoreTrash(f.ctx, owner, trashed.ID); err != nil {
		t.Fatal(err)
	}
	versions, err := f.fs.Versions(f.ctx, views["a.txt"].id)
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions %v, %v", versions, err)
	}
	if _, err := f.fs.RestoreVersion(f.ctx, views["a.txt"].id, versions[0].ID); err != nil {
		t.Fatal(err)
	}
	f.openFolders(t)
	for name, body := range map[string]string{"a.txt": "one", "copy.txt": "one", "papers/deep/b.txt": "nested", "photo.raw": want["photo.raw"]} {
		if f.read(t, name) != body {
			t.Fatalf("%s has other content after rename, copy, trash and restore", name)
		}
	}
}

func TestS3SourceDrainLive(t *testing.T) {
	f, cold := newS3Source(t)
	want := s3SourceFiles()
	views := f.putAll(t, want)
	f.approve(t, Destination{StorageID: f.destA, Priority: 1, IdleDays: 10}, Destination{StorageID: f.destB, Prefix: cold, Priority: 2, IdleDays: 30})
	f.idle(t, 10)
	f.idle(t, 30)
	f.runDrain(t, f.destB, f.destA)
	for name := range want {
		f.placed(t, name, f.destA)
	}
	f.same(t, "drained to the first tier", want, views)
	f.runDrain(t, f.destA, 0)
	for name := range want {
		f.placed(t, name, f.source)
	}
	f.same(t, "drained to the S3 source", want, views)
}

func TestS3SourceMigrationLive(t *testing.T) {
	f, _ := newS3Source(t)
	want := s3SourceFiles()
	views := f.putAll(t, want)
	f.approve(t, Destination{StorageID: f.destA, Priority: 1, IdleDays: 10})
	f.migrateSource(t)
	f.same(t, "migrated from S3 to a local disk", want, views)
	f.put(t, "later.txt", "future", 12)
	if f.read(t, "later.txt") != "future" {
		t.Fatal("a write after the migration was lost")
	}
}

func TestLocalSourceMigrationToS3Live(t *testing.T) {
	f, prefix := newLiveTier(t)
	want := s3SourceFiles()
	views := f.putAll(t, want)
	f.approve(t, Destination{StorageID: f.destB, Prefix: prefix, Priority: 1, IdleDays: 10})
	f.migrateSource(t)
	f.same(t, "migrated from a local disk to S3", want, views)
}

// migrateSource moves the whole source to the first tier: one pass copies, the next one switches.
func (f tierFixture) migrateSource(t *testing.T) {
	t.Helper()
	f.fs.Lock = func(context.Context, int64) (func(), error) { return func() {}, nil }
	m, err := StartTierSourceMigration(f.ctx, f.d, f.p.ID, f.p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.w.progressTierSourceMigration(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	var state string
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_source_migrations WHERE id=?`, m.ID).Scan(&state); err != nil || state != "done" {
		t.Fatalf("migration is %q: %v", state, err)
	}
}
