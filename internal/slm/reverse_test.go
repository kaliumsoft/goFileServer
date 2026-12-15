package slm

import (
	"context"
	"testing"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
)

func TestBuildReversePlanRequiresVerifiedCopies(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}'), ('local', '{}')`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (1, '', 1, 'ready', 1, 'a.txt') RETURNING id`).Scan(&generation)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildReversePlan(ctx, d, 2); err == nil {
		t.Fatal("planned reverse migration without verified copy")
	}
	if _, err := d.Exec(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
		VALUES (?, 2, 'object', '', 'replica', 'verified', 1, 'test')`, generation); err != nil {
		t.Fatal(err)
	}
	items, err := BuildReversePlan(ctx, d, 2)
	if err != nil || len(items) != 1 || items[0].ObjectKey != "object" {
		t.Fatalf("reverse plan = %+v, err = %v", items, err)
	}
}
