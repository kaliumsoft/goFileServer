package db_test

import (
	"context"
	"strings"
	"testing"

	"kaliumstorage/internal/dbtest"
)

// An older program must not run on a database that a newer one has migrated.
func TestMigrateChecksStoredVersion(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	for range 2 {
		if err := d.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for stored, want := range map[string]string{"999": "schema version 999", "abc": `invalid schema version "abc"`} {
		if _, err := d.Exec(ctx, `UPDATE meta SET v = ? WHERE k = 'schema_version'`, stored); err != nil {
			t.Fatal(err)
		}
		if err := d.Migrate(ctx); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("version %s: got %v, want %q", stored, err, want)
		}
		var v string
		if err := d.QueryRow(ctx, `SELECT v FROM meta WHERE k = 'schema_version'`).Scan(&v); err != nil || v != stored {
			t.Errorf("version %s: meta now %q, %v", stored, v, err)
		}
	}
}
