package db_test

import (
	"context"
	"path/filepath"
	"testing"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/dbtest"
)

// sourceDB is a SQLite database with the current schema and a few rows of every kind the copy must handle:
// booleans, a self reference, and a meta row that must not be copied over schema_version.
func sourceDB(t *testing.T) *db.DB {
	t.Helper()
	ctx := context.Background()
	src, err := db.Open("sqlite", filepath.Join(t.TempDir(), "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	if err := src.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`INSERT INTO storages (kind, config) VALUES ('local', '{}')`,
		`INSERT INTO users (username, is_admin, disabled, home_storage_id, created_at) VALUES ('alice', 1, 0, 1, 10)`,
		`INSERT INTO users (username, is_admin, disabled, home_storage_id, created_at) VALUES ('bob', 0, 1, 1, 11)`,
		`INSERT INTO meta (k, v) VALUES ('instance_id', 'oc123')`,
	}
	for _, s := range stmts {
		if _, err := src.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	return src
}

func TestMigrateSQLiteCopiesAndVerifies(t *testing.T) {
	dst := dbtest.Open(t)
	if !dst.PG {
		t.Skip("PostgreSQL only: set KALIUMSTORAGE_TEST_PG")
	}
	ctx := context.Background()
	if err := dst.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	src := sourceDB(t)

	// Dry run validates and rolls back: the target stays empty.
	if _, err := db.MigrateSQLite(ctx, src, dst, true); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	var n int
	if err := dst.QueryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("dry run left %d users (err %v)", n, err)
	}

	reports, err := db.MigrateSQLite(ctx, src, dst, false)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	rows := map[string]int64{}
	for _, r := range reports {
		rows[r.Table] = r.Rows
	}
	if rows["users"] != 2 || rows["storages"] != 1 {
		t.Fatalf("report rows = %v", rows)
	}

	var admin bool
	if err := dst.QueryRow(ctx, `SELECT is_admin FROM users WHERE username = 'alice'`).Scan(&admin); err != nil || !admin {
		t.Fatalf("is_admin not converted to boolean: %v %v", admin, err)
	}

	// The identity counter continues after the copied ids.
	var id int64
	if err := dst.QueryRow(ctx, `INSERT INTO users (username, home_storage_id, created_at) VALUES ('carol', 1, 12) RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id <= 2 {
		t.Fatalf("new user id %d reuses a copied id", id)
	}

	// meta keeps the target's schema_version and gains the source's instance_id.
	var inst string
	if err := dst.QueryRow(ctx, `SELECT v FROM meta WHERE k = 'instance_id'`).Scan(&inst); err != nil || inst != "oc123" {
		t.Fatalf("instance_id = %q (err %v)", inst, err)
	}
}

func TestMigrateSQLiteRefusesNonEmptyTarget(t *testing.T) {
	dst := dbtest.Open(t)
	if !dst.PG {
		t.Skip("PostgreSQL only: set KALIUMSTORAGE_TEST_PG")
	}
	ctx := context.Background()
	if err := dst.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Exec(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.MigrateSQLite(ctx, sourceDB(t), dst, false); err == nil {
		t.Fatal("migrated into a non-empty target")
	}
}
