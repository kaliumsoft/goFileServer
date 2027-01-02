package db_test

import (
	"context"
	"testing"

	"kaliumstorage/internal/dbtest"
)

// Mirror scans join slm_generations.source_path to filecache.path; different collations make PostgreSQL skip the index.
func TestPostgresPathCollationsMatch(t *testing.T) {
	d := dbtest.Open(t)
	if !d.PG {
		t.Skip("PostgreSQL only")
	}
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRow(ctx, `SELECT COUNT(DISTINCT COALESCE(collation_name,'')) FROM information_schema.columns
		WHERE table_schema=current_schema() AND ((table_name='filecache' AND column_name='path') OR (table_name='slm_generations' AND column_name='source_path'))`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("filecache.path and slm_generations.source_path use different collations")
	}
}
