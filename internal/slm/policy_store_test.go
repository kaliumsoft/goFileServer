package slm

import (
	"context"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

func TestStoredPlanRejectsChangedPolicy(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	target := tierPolicyTarget(t, ctx, d)
	p, err := SavePolicy(ctx, d, Policy{Action: "tier", Glob: "*.jpg", DestinationID: target})
	if err != nil {
		t.Fatal(err)
	}
	entries := []files.Entry{{ID: 1, Path: "a.jpg", Size: 1}}
	plan, err := CreatePlan(ctx, d, p, seq(entries...))
	if err != nil {
		t.Fatal(err)
	}
	// Same revision, but the settings now select other files.
	changed := p
	changed.Exclude = []string{"a.jpg"}
	if err := ApprovePlan(ctx, d, plan.ID, changed, seq(entries...), 7); err == nil || err.Error() != "stale policy plan" {
		t.Fatalf("changed settings: err = %v", err)
	}
	p, err = SavePolicy(ctx, d, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApprovePlan(ctx, d, plan.ID, p, seq(entries...), 7); err == nil {
		t.Fatal("approved stale persisted plan")
	}
}

func TestSavePolicyRejectsMultiplePathSelectors(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	target := tierPolicyTarget(t, ctx, d)
	if _, err := SavePolicy(ctx, d, Policy{Action: "tier", DestinationID: target}); err != nil {
		t.Fatalf("rejected empty selector: %v", err)
	}
	for _, policy := range []Policy{{Action: "tier", DestinationID: target, Glob: "*.jpg", PathPrefix: "photos"}} {
		if _, err := SavePolicy(ctx, d, policy); err == nil {
			t.Fatalf("accepted invalid selectors: %+v", policy)
		}
	}
}

func tierPolicyTarget(t *testing.T, ctx context.Context, d *db.DB) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(ctx, `INSERT INTO storages (kind, config, slm_only) VALUES ('local', '{}', TRUE) RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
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
	target := tierPolicyTarget(t, ctx, d)
	p, err := SavePolicy(ctx, d, Policy{Action: "tier", Glob: "*.jpg", DestinationID: target})
	if err != nil {
		t.Fatal(err)
	}
	entries := []files.Entry{{ID: 1, Path: "a.jpg", Size: 1}}
	older, err := CreatePlan(ctx, d, p, seq(entries...))
	if err != nil {
		t.Fatal(err)
	}
	newer, err := CreatePlan(ctx, d, p, seq(entries...))
	if err != nil {
		t.Fatal(err)
	}
	if err := ApprovePlan(ctx, d, older.ID, p, seq(entries...), 7); err == nil {
		t.Fatal("approved obsolete plan")
	}
	if err := ApprovePlan(ctx, d, newer.ID, p, seq(entries...), 7); err != nil {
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

func TestEditedPolicyKeepsRunningJobUntilNewOneRuns(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "data", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	run := func(p Policy) int64 {
		t.Helper()
		entries, err := mirrorTestEntries(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := CreatePlan(f.ctx, f.d, p, seq(entries...))
		if err != nil {
			t.Fatal(err)
		}
		if err := ApprovePlan(f.ctx, f.d, plan.ID, p, seq(entries...), 1); err != nil {
			t.Fatal(err)
		}
		if err := EnqueueApprovedPlan(f.ctx, f.d, plan.ID); err != nil {
			t.Fatal(err)
		}
		return plan.ID
	}
	state := func(id int64) StoredPlan {
		t.Helper()
		plans, err := ListPlans(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		for _, pl := range plans {
			if pl.ID == id {
				return pl
			}
		}
		t.Fatalf("no plan %d", id)
		return StoredPlan{}
	}
	old := run(p)
	p.TrashDays = 7
	if p, err = SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: f.d}
	if err := q.expire(f.ctx); err != nil {
		t.Fatal(err)
	}
	// The edited mirror has not been run: the old settings stay live, also for new files.
	live, err := liveMirrors(f.ctx, f.d)
	if err != nil || len(live) != 1 || live[0].TrashDays != 0 || live[0].Revision == p.Revision {
		t.Fatalf("live mirror after edit: %+v %v", live, err)
	}
	f.put(t, "late.txt", "new", 10)
	if _, err := mirrorPage(f.ctx, f.d, live[0]); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_jobs j JOIN slm_generations g ON g.id=j.generation_id WHERE g.source_path='late.txt' AND j.state='pending'").Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("new file after edit: %d jobs %v", queued, err)
	}
	if !state(old).Continuous {
		t.Fatal("old job not continuous after edit")
	}
	if _, err := f.d.Exec(f.ctx, "DELETE FROM slm_jobs WHERE generation_id IN (SELECT id FROM slm_generations WHERE source_path='late.txt')"); err != nil {
		t.Fatal(err)
	}
	if err := f.fs.Delete(f.ctx, func() *files.Entry {
		e, err := f.fs.Get(f.ctx, f.source, "late.txt")
		if err != nil {
			t.Fatal(err)
		}
		return e
	}()); err != nil {
		t.Fatal(err)
	}
	if pl := state(old); !pl.Obsolete || pl.JobPending != 1 {
		t.Fatalf("after edit: obsolete=%v pending=%d", pl.Obsolete, pl.JobPending)
	}
	job, err := q.Claim(f.ctx, "test", time.Minute)
	if err != nil || job == nil {
		t.Fatalf("old job not claimable after edit: %v %v", job, err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_jobs SET state='pending', lease_until=0 WHERE id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	current := run(p)
	if !state(current).Continuous || state(old).Continuous {
		t.Fatal("only the job that was just run is continuous")
	}
	if pl := state(old); !pl.Obsolete || pl.JobPending != 0 || pl.JobFailed != 1 {
		t.Fatalf("after new run: pending=%d failed=%d", pl.JobPending, pl.JobFailed)
	}
}
