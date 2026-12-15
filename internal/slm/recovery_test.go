package slm

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
)

func TestRecoverySnapshotIsAtomicAndChecksummed(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state) VALUES (3, 'abc', 1, 'ready') RETURNING id`).Scan(&generation)
	}); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "recovery", "manifest.json")
	if err := WriteSnapshot(ctx, d, filename); err != nil {
		t.Fatal(err)
	}
	s, err := ReadSnapshot(filename)
	if err != nil || len(s.Generations) != 1 || s.Generations[0].ID != generation {
		t.Fatalf("snapshot: %+v, %v", s, err)
	}
	dst := dbtest.Open(t)
	if err := dst.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := RestoreSnapshot(ctx, dst, s); err != nil {
		t.Fatal(err)
	}
	var restored int
	if err := dst.QueryRow(ctx, `SELECT COUNT(*) FROM slm_generations`).Scan(&restored); err != nil || restored != 1 {
		t.Fatalf("restored generations = %d, err = %v", restored, err)
	}
	if err := os.WriteFile(filename, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSnapshot(filename); err == nil {
		t.Fatal("tampered manifest accepted")
	}
}
