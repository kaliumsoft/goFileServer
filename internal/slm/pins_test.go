package slm

import (
	"context"
	"testing"

	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

func TestPinnedPathIsExcludedFromTierPlan(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}')`); err != nil {
		t.Fatal(err)
	}
	if err := Pin(ctx, d, 1, 7, "photos"); err != nil {
		t.Fatal(err)
	}
	p, err := SavePolicy(ctx, d, Policy{Action: "tier", StorageID: 1, PathPrefix: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := CreatePlan(ctx, d, p, []files.Entry{{ID: 1, StorageID: 1, Path: "photos/a.jpg", Size: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Decisions) != 0 {
		t.Fatalf("pinned plan decisions = %+v", plan.Decisions)
	}
}
