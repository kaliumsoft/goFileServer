package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/dbtest"
)

func TestGuardPostgresStart(t *testing.T) {
	d := dbtest.Open(t)
	if !d.PG {
		t.Skip("PostgreSQL only: set KALIUMSTORAGE_TEST_PG")
	}
	ctx := context.Background()
	dir := t.TempDir()
	cfg := &config.Config{DataDir: dir}
	cfg.Database.Driver = "postgres"

	// No SQLite file: nothing to protect, start normally.
	if err := guardPostgresStart(ctx, cfg, d); err != nil {
		t.Fatalf("no sqlite file: %v", err)
	}

	// SQLite file present and PostgreSQL empty: refuse, and write nothing.
	if err := os.WriteFile(filepath.Join(dir, "kaliumstorage.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := guardPostgresStart(ctx, cfg, d); err == nil {
		t.Fatal("started on empty PostgreSQL with a SQLite file in the data folder")
	}
	if ok, _ := d.Initialized(ctx); ok {
		t.Fatal("guard let the schema be written")
	}

	// Already initialized (later start, or after a migration): allowed.
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := guardPostgresStart(ctx, cfg, d); err != nil {
		t.Fatalf("initialized PostgreSQL: %v", err)
	}
}
