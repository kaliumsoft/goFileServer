package slm

import (
	"context"
	"testing"

	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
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
	plan, err := CreatePlan(ctx, d, p, seq(files.Entry{ID: 1, StorageID: 1, Path: "photos/a.jpg", Size: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Decisions) != 0 {
		t.Fatalf("pinned plan decisions = %+v", plan.Decisions)
	}
}

func TestMinimumCopiesBlocksUncoveredTierPlan(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}')`); err != nil {
		t.Fatal(err)
	}
	p, err := SavePolicy(ctx, d, Policy{Action: "tier", StorageID: 1, PathPrefix: "photos", MinimumCopies: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreatePlan(ctx, d, p, seq(files.Entry{ID: 1, StorageID: 1, Path: "photos/a.jpg", Size: 1})); err == nil {
		t.Fatal("created tier plan below minimum copies")
	}
}
