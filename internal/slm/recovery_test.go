package slm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/dbtest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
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

func TestManifestRestoreAfterOriginalDatabaseLoss(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "source.db")
	source, err := db.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Migrate(ctx); err != nil {
		source.Close()
		t.Fatal(err)
	}
	if _, err := source.ExecContext(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, manifest_revision) VALUES (4, 'hash', 1, 'ready', 2)`); err != nil {
		source.Close()
		t.Fatal(err)
	}
	manifest := filepath.Join(t.TempDir(), "lost-db", "manifest.json")
	if err := WriteSnapshot(ctx, source, manifest); err != nil {
		source.Close()
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(dbPath + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}

	recovered, err := db.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if err := recovered.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadSnapshot(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := RestoreSnapshot(ctx, recovered, snapshot); err != nil {
		t.Fatal(err)
	}
	var got int
	if err := recovered.QueryRowContext(ctx, `SELECT COUNT(*) FROM slm_generations WHERE sha256 = 'hash'`).Scan(&got); err != nil || got != 1 {
		t.Fatalf("restored generations = %d, err=%v", got, err)
	}
}

func TestManifestRestoreAfterOriginalPostgresDatabaseLoss(t *testing.T) {
	raw := os.Getenv("KALIUMSTORAGE_TEST_PG")
	if raw == "" {
		t.Skip("KALIUMSTORAGE_TEST_PG not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("ks_loss_%d", time.Now().UnixNano())
	adminCfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	adminCfg.Database = "postgres"
	adminDSN := stdlib.RegisterConnConfig(adminCfg)
	defer stdlib.UnregisterConnConfig(adminDSN)
	admin, err := db.Open("postgres", adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	dbCfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	dbCfg.Database = name
	dsn := stdlib.RegisterConnConfig(dbCfg)
	defer stdlib.UnregisterConnConfig(dsn)
	drop := func() {
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE "+name)
	}
	t.Cleanup(drop)

	source, err := db.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Migrate(ctx); err != nil {
		source.Close()
		t.Fatal(err)
	}
	if _, err := source.ExecContext(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, manifest_revision) VALUES (4, 'hash', 1, 'ready', 2)`); err != nil {
		source.Close()
		t.Fatal(err)
	}
	manifest := filepath.Join(t.TempDir(), "postgres-loss", "manifest.json")
	if err := WriteSnapshot(ctx, source, manifest); err != nil {
		source.Close()
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	recovered, err := db.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if err := recovered.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadSnapshot(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := RestoreSnapshot(ctx, recovered, snapshot); err != nil {
		t.Fatal(err)
	}
	var got int
	if err := recovered.QueryRowContext(ctx, `SELECT COUNT(*) FROM slm_generations WHERE sha256 = 'hash'`).Scan(&got); err != nil || got != 1 {
		t.Fatalf("restored PostgreSQL generations = %d, err=%v", got, err)
	}
}

func TestRestoreSnapshotIsIdempotentAndAtomic(t *testing.T) {
	ctx := context.Background()
	snapshot := Snapshot{
		Version:     1,
		Generations: []GenerationRecord{{ID: 11, Size: 4, SHA256: "hash", CreatedAt: 1, State: "ready", ManifestRevision: 1, SourceStorageID: 21, SourcePath: "a"}},
		Copies:      []CopyRecord{{ID: 31, GenerationID: 11, StorageID: 22, ObjectKey: "copy", Role: "replica", State: "verified", VerifiedAt: 2, Method: "sha256-readback"}},
		Events:      []EventRecord{{ID: 41, GenerationID: 11, Revision: 1, Payload: `{}`, PublishedAt: 2}},
	}
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := RestoreSnapshot(ctx, d, snapshot); err != nil {
		t.Fatal(err)
	}
	if err := RestoreSnapshot(ctx, d, snapshot); err != nil {
		t.Fatalf("repeated restore: %v", err)
	}
	for table, want := range map[string]int{"storages": 2, "slm_generations": 1, "slm_copies": 1, "slm_manifest_events": 1} {
		var got int
		if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM "+table).Scan(&got); err != nil || got != want {
			t.Fatalf("%s count = %d, want %d, err=%v", table, got, want, err)
		}
	}

	broken := snapshot
	broken.Generations = append([]GenerationRecord(nil), snapshot.Generations...)
	broken.Copies = []CopyRecord{{ID: 32, GenerationID: 999, StorageID: 23, ObjectKey: "broken", Role: "replica", State: "verified"}}
	if err := RestoreSnapshot(ctx, d, broken); err == nil {
		t.Fatal("invalid snapshot restored")
	}
	var storageCount, generationCount int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM storages WHERE id = 23`).Scan(&storageCount); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_generations WHERE id = 11`).Scan(&generationCount); err != nil {
		t.Fatal(err)
	}
	if storageCount != 0 || generationCount != 1 {
		t.Fatalf("failed restore leaked metadata: storage=%d generation=%d", storageCount, generationCount)
	}
}
