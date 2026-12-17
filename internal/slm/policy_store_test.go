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

func TestSavePolicyRejectsMultiplePathSelectors(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := SavePolicy(ctx, d, Policy{Action: "tier"}); err != nil {
		t.Fatalf("rejected empty selector: %v", err)
	}
	for _, policy := range []Policy{{Action: "tier", Glob: "*.jpg", PathPrefix: "photos"}} {
		if _, err := SavePolicy(ctx, d, policy); err == nil {
			t.Fatalf("accepted invalid selectors: %+v", policy)
		}
	}
}

func TestSavePolicyRejectsExactDuplicate(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var source, destination int64
	if err := d.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}') RETURNING id`).Scan(&source); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}') RETURNING id`).Scan(&destination); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `UPDATE storages SET slm_only = TRUE WHERE id = ?`, destination); err != nil {
		t.Fatal(err)
	}
	p := Policy{Action: "tier", SourceScope: "storage", StorageID: source, DestinationID: destination, Glob: "*.jpg"}
	if _, err := SavePolicy(ctx, d, p); err != nil {
		t.Fatal(err)
	}
	if _, err := SavePolicy(ctx, d, p); err == nil {
		t.Fatal("accepted exact duplicate policy")
	}
}

func TestNewerPlanMarksOlderPlanObsolete(t *testing.T) {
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
	older, err := CreatePlan(ctx, d, p, entries)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := CreatePlan(ctx, d, p, entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApprovePlan(ctx, d, older.ID, p, entries, 7); err == nil {
		t.Fatal("approved obsolete plan")
	}
	if err := ApprovePlan(ctx, d, newer.ID, p, entries, 7); err != nil {
		t.Fatalf("newer plan refused: %v", err)
	}
	plans, err := ListPlans(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	obsolete := map[int64]bool{}
	for _, pl := range plans {
		obsolete[pl.ID] = pl.Obsolete
	}
	if !obsolete[older.ID] || obsolete[newer.ID] {
		t.Fatalf("obsolete flags wrong: %v", obsolete)
	}
}
