package db_test

import (
	"context"
	"testing"

	"ncclone/internal/dbtest"
)

func TestUpgradeEarlyTierDrains(t *testing.T) {
	d := dbtest.Open(t)
	if !d.PG {
		t.Skip("PostgreSQL migration 047")
	}
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"ALTER TABLE slm_tier_drains DROP COLUMN total_objects, DROP COLUMN total_bytes",
		"UPDATE meta SET v = '46' WHERE k = 'schema_version'",
	} {
		if _, err := d.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := d.QueryRow(ctx, "SELECT count(total_objects + total_bytes) FROM slm_tier_drains").Scan(&total); err != nil {
		t.Fatal(err)
	}
}
