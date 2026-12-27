package slm

import (
	"strings"
	"testing"
)

func TestCleanupKeepsMirrorReplicasAfterPolicyDelete(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	// A mirror policy cannot be deleted while it has a destination, so its backup survives a cleanup run.
	if _, err := f.d.Exec(f.ctx, `DELETE FROM slm_plans WHERE policy_id = ?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := DeletePolicy(f.ctx, f.d, p.ID); err == nil {
		t.Fatal("delete accepted while the mirror has a destination")
	}
	if _, err := CleanupOrphans(f.ctx, f.d); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("verified copies after cleanup = %d, want 1", n)
	}
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&key); err != nil {
		t.Fatal(err)
	}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(f.ctx, key); err != nil {
		t.Fatalf("replica bytes removed by cleanup: %v", err)
	}
}

func TestWorkerDrainsBacklogInOneRun(t *testing.T) {
	f := newMirrorFixture(t)
	for _, name := range []string{"one.txt", "two.txt", "three.txt"} {
		f.put(t, name, "data", 10)
		e, err := f.fs.Get(f.ctx, f.source, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := (MirrorScheduler{DB: f.d, Destinations: []int64{f.destA}, PolicyRevision: 1}).Schedule(f.ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	(Worker{Queue: Queue{DB: f.d}, Files: f.fs}).drain(f.ctx, "drain-test")
	if n := f.verifiedCopies(t, f.destA); n != 3 {
		t.Fatalf("verified copies after one drain = %d, want 3", n)
	}
}

func TestBreakQueuesRemovalAndKeepsPolicy(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&key); err != nil {
		t.Fatal(err)
	}
	// A copy still queued blocks the break.
	var generation int64
	if err := f.d.QueryRow(f.ctx, `SELECT generation_id FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if _, err := (Queue{DB: f.d}).EnqueueForPolicy(f.ctx, generation, f.destA, 1, p.ID, "copy", "queued-for-break-test", "late.txt"); err != nil {
		t.Fatal(err)
	}
	if err := BreakMirror(f.ctx, f.d, p.ID, true); err == nil || !strings.Contains(err.Error(), "active copy jobs") {
		t.Fatalf("break with queued copy: err = %v, want refusal", err)
	}
	if _, err := f.d.Exec(f.ctx, `DELETE FROM slm_jobs WHERE dedupe_key = 'queued-for-break-test'`); err != nil {
		t.Fatal(err)
	}

	if err := BreakMirror(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPolicy(f.ctx, f.d, p.ID)
	if err != nil {
		t.Fatalf("policy removed by break: %v", err)
	}
	if loaded.Enabled {
		t.Fatal("break left the policy enabled")
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("replica removed before the worker ran: copies = %d", n)
	}
	(Worker{Queue: Queue{DB: f.d}, Files: f.fs}).drain(f.ctx, "break-test")
	if n := f.verifiedCopies(t, f.destA); n != 0 {
		t.Fatalf("verified copies after break = %d, want 0", n)
	}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(f.ctx, key); err == nil {
		t.Fatal("replica bytes survived break")
	}
	if _, err := f.fs.Get(f.ctx, f.source, "docs/a.txt"); err != nil {
		t.Fatalf("source removed by break: %v", err)
	}
}

func TestApprovedPlanQueuesNothingWhenAnyFileIsOwned(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "a.txt", "plain", 10)
	f.put(t, "docs/b.txt", "owned", 10)
	// Plan for the broad policy is made before the narrow policy owns docs/b.txt.
	broad, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, Glob: "*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := mirrorTestEntries(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := CreatePlan(f.ctx, f.d, broad, seq(entries...))
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, narrow); err != nil {
		t.Fatal(err)
	}
	// Approve the stale plan directly, skipping the owner check in ApprovePlan, to hit the enqueue check.
	if _, err := f.d.Exec(f.ctx, `UPDATE slm_plans SET approved_at = 1 WHERE id = ?`, plan.ID); err != nil {
		t.Fatal(err)
	}
	if err := EnqueueApprovedPlan(f.ctx, f.d, plan.ID); err == nil || !strings.Contains(err.Error(), "already mirrored") {
		t.Fatalf("enqueue with owned file: err = %v, want refusal", err)
	}
	var n int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_jobs WHERE policy_id = ?`, broad.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("broad policy queued %d jobs before refusal, want 0", n)
	}
}

func TestBreakAndKeepFilesLeavesReplicas(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, `DELETE FROM slm_plans WHERE policy_id = ?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := DeleteMirrorKeepFiles(f.ctx, f.d, p.ID); err != nil {
		t.Fatalf("break and keep files: %v", err)
	}
	if got := f.verifiedCopies(t, f.destA); got != 0 {
		t.Fatalf("copy rows after keep = %d, want 0", got)
	}
	if _, err := CleanupOrphans(f.ctx, f.d); err != nil {
		t.Fatal(err)
	}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(f.ctx, key); err != nil {
		t.Fatalf("keep removed the bytes: %v", err)
	}
}
