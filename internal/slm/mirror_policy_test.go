package slm

import (
	"context"
	"strings"
	"testing"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

// mirrorFixture holds a source and two local storages for mirror policy tests.
type mirrorFixture struct {
	ctx          context.Context
	d            *db.DB
	fs           *files.Service
	source       int64
	destA, destB int64
}

func newMirrorFixture(t *testing.T) mirrorFixture {
	t.Helper()
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	f := mirrorFixture{ctx: ctx, d: d, fs: fs}
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		if f.source, err = fs.CreateLocal(ctx, tx, "source"); err != nil {
			return err
		}
		if f.destA, err = fs.CreateLocal(ctx, tx, "mirror-a"); err != nil {
			return err
		}
		f.destB, err = fs.CreateLocal(ctx, tx, "mirror-b")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `UPDATE storages SET slm_only = TRUE WHERE id IN (?, ?)`, f.destA, f.destB); err != nil {
		t.Fatal(err)
	}
	return f
}

// runMirror previews, approves and enqueues a mirror policy, then drains its queue.
func (f mirrorFixture) runMirror(t *testing.T, p Policy) error {
	t.Helper()
	entries, err := mirrorTestEntries(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := CreatePlan(f.ctx, f.d, p, entries)
	if err != nil {
		return err
	}
	if err := ApprovePlan(f.ctx, f.d, plan.ID, p, entries, 1); err != nil {
		t.Fatal(err)
	}
	if err := EnqueueApprovedPlan(f.ctx, f.d, plan.ID); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	for {
		ok, err := w.RunOnce(f.ctx, "mirror-test")
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return nil
		}
	}
}

func (f mirrorFixture) verifiedCopies(t *testing.T, destination int64) int {
	t.Helper()
	var n int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, destination).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f mirrorFixture) put(t *testing.T, name, body string, mtime int64) {
	t.Helper()
	if _, _, err := f.fs.Put(f.ctx, f.source, name, strings.NewReader(body), int64(len(body)), mtime, ""); err != nil {
		t.Fatal(err)
	}
}

func TestMirrorPolicyCopiesMatchingFiles(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	f.put(t, "other.bin", "skip me", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("verified copies = %d, want 1", n)
	}
}

func TestMirrorDestinationHasOneOwnerPerFile(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	first, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, first); err != nil {
		t.Fatal(err)
	}
	// Overlapping selector, same destination: refused while the first policy holds a replica.
	second, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, Glob: "*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, second); err == nil || !strings.Contains(err.Error(), "already mirrored") {
		t.Fatalf("second policy to same destination: err = %v, want refusal", err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("verified copies = %d, want 1 after refusal", n)
	}
	// Same file to a different destination is a separate backup and stays allowed.
	third, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destB, Glob: "*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, third); err != nil {
		t.Fatalf("second destination: %v", err)
	}
	if n := f.verifiedCopies(t, f.destB); n != 1 {
		t.Fatalf("destination B copies = %d, want 1", n)
	}
}

func TestMirrorUnchangedFileIsNotCopiedAgainAndChangedFileKeepsOldReplica(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("unchanged file: verified copies = %d, want 1", n)
	}

	f.put(t, "docs/a.txt", "world!!", 20)
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 2 {
		t.Fatalf("changed file: verified copies = %d, want 2 (old replica kept)", n)
	}
	rows, err := f.d.Query(f.ctx, `SELECT object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified' ORDER BY object_key`, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Stat(f.ctx, key); err != nil {
			t.Fatalf("replica %s missing: %v", key, err)
		}
	}
}

func mirrorTestEntries(ctx context.Context, d *db.DB) ([]files.Entry, error) {
	rows, err := d.Query(ctx, `SELECT id, storage_id, path, is_dir, size, mtime FROM filecache WHERE is_dir = FALSE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []files.Entry
	for rows.Next() {
		var e files.Entry
		if err := rows.Scan(&e.ID, &e.StorageID, &e.Path, &e.IsDir, &e.Size, &e.MTime); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
