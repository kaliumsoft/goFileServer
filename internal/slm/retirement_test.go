package slm

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

func TestRetireRequiresApprovedPlan(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	if err := RetireVerifiedGeneration(ctx, d, fs, 1, 1); err == nil {
		t.Fatal("retired generation without approved plan")
	}
}

func TestRetirePreservesIdentityAndReadsThroughReplica(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	var source, destination int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		source, err = fs.CreateLocal(ctx, tx, "source")
		if err != nil {
			return err
		}
		destination, err = fs.CreateLocal(ctx, tx, "destination")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A generation records the file's modification time as created_at, as the scheduler writes it.
	mtime := time.Now().Add(-32 * 24 * time.Hour).Unix()
	if _, _, err := fs.Put(ctx, source, "note.txt", strings.NewReader("tiered"), 6, mtime, ""); err != nil {
		t.Fatal(err)
	}
	entry, err := fs.Get(ctx, source, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	dst, err := fs.Backend(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Write(ctx, "tier-object", strings.NewReader("tiered"), 6, time.Time{}); err != nil {
		t.Fatal(err)
	}
	policy, err := SavePolicy(ctx, d, Policy{Action: "tier", Glob: "*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	var generation, plan int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (6, '', ?, 'ready', ?, 'note.txt') RETURNING id`, mtime, source).Scan(&generation); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
			VALUES (?, ?, 'tier-object', '', 'replica', 'verified', 1, 'test')`, generation, destination); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO slm_plans (policy_id, policy_revision, scope_digest, summary, approved_by, approved_at)
			VALUES (?, ?, 'test', '[]', 1, 1) RETURNING id`, policy.ID, policy.Revision).Scan(&plan)
	}); err != nil {
		t.Fatal(err)
	}
	var fileID int64
	if err := d.QueryRow(ctx, `SELECT id FROM filecache WHERE storage_id = ? AND path = ?`, source, "note.txt").Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO slm_access_buckets (file_id, day, reads) VALUES (?, ?, 1)`, fileID, time.Now().UTC().Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	if err := RetireVerifiedGeneration(ctx, d, fs, plan, generation); err == nil {
		t.Fatal("retired generation inside the access grace period")
	}
	if _, err := d.Exec(ctx, `UPDATE slm_access_buckets SET day = ? WHERE file_id = ?`, time.Now().Add(-15*24*time.Hour).UTC().Format("2006-01-02"), fileID); err != nil {
		t.Fatal(err)
	}
	if err := RetireVerifiedGeneration(ctx, d, fs, plan, generation); err != nil {
		t.Fatal(err)
	}
	got, err := fs.Get(ctx, source, "note.txt")
	if err != nil || got.ID != entry.ID {
		t.Fatalf("identity after retirement = %+v, err = %v; before %d", got, err, entry.ID)
	}
	f, err := fs.Open(ctx, source, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(b) != "tiered" {
		t.Fatalf("replica read = %q, err = %v", b, err)
	}
	if err := fs.PromoteCached(ctx, source, "note.txt", generation); err != nil {
		t.Fatalf("promote cached generation: %v", err)
	}
}
