package slm

import (
	"context"
	"testing"

	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

func TestStoredPlanRejectsChangedPolicy(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := SavePolicy(ctx, d, Policy{Action: "tier", Glob: "*.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	entries := []files.Entry{{ID: 1, Path: "a.jpg", Size: 1}}
	plan, err := CreatePlan(ctx, d, p, entries)
	if err != nil {
		t.Fatal(err)
	}
	p, err = SavePolicy(ctx, d, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApprovePlan(ctx, d, plan.ID, p, entries, 7); err == nil {
		t.Fatal("approved stale persisted plan")
	}
}

func TestSavePolicyRequiresExactlyOnePathSelector(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []Policy{{Action: "tier"}, {Action: "tier", Glob: "*.jpg", PathPrefix: "photos"}} {
		if _, err := SavePolicy(ctx, d, policy); err == nil {
			t.Fatalf("accepted invalid selectors: %+v", policy)
		}
	}
}
