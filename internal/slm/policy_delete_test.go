package slm

import (
	"errors"
	"strings"
	"testing"

	"kaliumstorage/internal/db"
)

func TestDeleteMissingPolicyReportsNotFound(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := BreakMirror(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := DeletePolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
	// A second delete (double submit, stale page) must say "not found", not a raw SQL error.
	if err := DeletePolicy(f.ctx, f.d, p.ID); !errors.Is(err, ErrPolicyNotFound) {
		t.Fatalf("second delete err = %v, want ErrPolicyNotFound", err)
	}
}

func TestCleanupDestinationSharedGeneration(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: "live"})
	if err != nil {
		t.Fatal(err)
	}
	f.put(t, "a.txt", "hello", 10)
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.d.Exec(f.ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO slm_jobs(dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id,destination_prefix)
 SELECT 'old-copy',generation_id,'copy',destination_id,policy_revision,'done',0,'old/a',policy_id,'old' FROM slm_jobs WHERE action='copy'`)
	for _, key := range []string{"old/a", "old/unrelated"} {
		exec(`INSERT INTO slm_copies(generation_id,storage_id,object_key,object_version,role,state)
 SELECT generation_id,destination_id,?,'','replica','verified' FROM slm_jobs WHERE dedupe_key='old-copy'`, key)
	}
	cleanup := func(prefix string) error { return CleanupDestination(f.ctx, f.d, p.ID, f.destA, prefix) }
	if err := cleanup("live"); err == nil {
		t.Fatal("accepted configured target")
	}
	retained := func() []Retained {
		t.Helper()
		current, err := LoadPolicy(f.ctx, f.d, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		out, err := retainedCopies(f.ctx, f.d, current)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if r := retained(); len(r) != 1 || r[0].StorageID != f.destA || r[0].Prefix != "old" || r[0].Copies != 1 || r[0].Bytes != 5 {
		t.Fatalf("retained = %+v", r)
	}
	for range 2 {
		if err := cleanup("old"); err != nil {
			t.Fatal(err)
		}
	}
	if r := retained(); len(r) != 0 {
		t.Fatalf("queued deletes still listed: %+v", r)
	}
	// A failed delete is listed again, and Delete queues it again.
	exec(`UPDATE slm_jobs SET state='failed' WHERE action='break'`)
	if r := retained(); len(r) != 1 {
		t.Fatalf("failed delete not listed: %+v", r)
	}
	if err := cleanup("old"); err != nil {
		t.Fatal(err)
	}
	if r := retained(); len(r) != 0 {
		t.Fatalf("failed delete not queued again: %+v", r)
	}
	check := func() error {
		return f.d.InTx(f.ctx, func(tx *db.Tx) error {
			return checkDestinationCleanup(f.ctx, tx, p.ID, Destination{StorageID: f.destA, Prefix: "old"})
		})
	}
	if err := check(); err == nil {
		t.Fatal("allowed re-add during cleanup")
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if ok, err := w.RunOnce(f.ctx, "cleanup"); err != nil || !ok {
		t.Fatalf("cleanup: %v %v", ok, err)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 2 {
		t.Fatalf("remaining copies = %d", n)
	}
	if err := QueueMirrorDeletion(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	w.drain(f.ctx, "delete")
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies`).Scan(&key); err != nil || key != "old/unrelated" || f.verifiedCopies(t, f.destA) != 1 {
		t.Fatalf("remaining replica %q: %v", key, err)
	}
}

func TestProtectedMirrorCannotBeBrokenOrDeleted(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", PathPrefix: "docs", MinimumCopies: 2,
		Destinations: []Destination{{StorageID: f.destA, Priority: 1, Role: "required"}, {StorageID: f.destB, Priority: 2, Role: "secondary"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Plain delete refuses while destinations remain; break still needs minimum copies 1 and one destination.
	if err := DeletePolicy(f.ctx, f.d, p.ID); err == nil {
		t.Fatal("delete accepted while mirror destinations remain")
	}
	if err := BreakMirror(f.ctx, f.d, p.ID, true); err == nil {
		t.Fatal("break of a policy with minimum copies 2 was accepted")
	}
	// Delete with mirrors detaches the mirror itself: minimum drops to 1, destinations go, the policy goes.
	if err := QueueMirrorDeletion(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatalf("delete with mirrors: %v", err)
	}
	list, err := ListAllPolicies(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !list[0].Deleted {
		t.Fatalf("deleted policy not kept as a record: %+v", list)
	}
	if err := PurgePolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatalf("purge: %v", err)
	}
	var n int
	if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_policies WHERE id=?", p.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("policy rows after purge = %d, err %v", n, err)
	}
}

func TestBreakAndKeepDetachesMirrorAtAnyMinimum(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", PathPrefix: "docs", MinimumCopies: 2,
		Destinations: []Destination{{StorageID: f.destA, Priority: 1, Role: "required"}, {StorageID: f.destB, Priority: 2, Role: "secondary"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Approved plan and replicas exist: keep must still go through, as the UI offers it on any mirror.
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if err := DeleteMirrorKeepFiles(f.ctx, f.d, p.ID); err != nil {
		t.Fatalf("break and keep files at minimum 2: %v", err)
	}
	var plans, replicas int
	if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_plans WHERE policy_id=?", p.ID).Scan(&plans); err != nil || plans != 0 {
		t.Fatalf("plans after keep = %d, err %v", plans, err)
	}
	if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_copies WHERE role='replica'").Scan(&replicas); err != nil || replicas != 0 {
		t.Fatalf("replica rows after keep = %d, err %v", replicas, err)
	}
	if err := PurgePolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatalf("purge after keep: %v", err)
	}
	var n int
	if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_policies WHERE id=?", p.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("policy rows after purge = %d, err %v", n, err)
	}
}

func TestRemovingDestinationBelowMinimumIsRefused(t *testing.T) {
	f := newMirrorFixture(t)
	both := []Destination{{StorageID: f.destA, Priority: 1, Role: "required"}, {StorageID: f.destB, Priority: 2, Role: "optional"}}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", PathPrefix: "docs", MinimumCopies: 2, Destinations: both})
	if err != nil {
		t.Fatal(err)
	}
	p.Destinations = both[:1]
	if _, err := SavePolicy(f.ctx, f.d, p); err == nil {
		t.Fatal("removing the optional destination kept minimum copies 2 without an error")
	}
	var minimum int64
	if err := f.d.QueryRow(f.ctx, "SELECT minimum_copies FROM slm_policies WHERE id=?", p.ID).Scan(&minimum); err != nil || minimum != 2 {
		t.Fatalf("minimum changed by refused save: %d err=%v", minimum, err)
	}
}

func TestBreakProgressShownForPolicy(t *testing.T) {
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
	if err := BreakMirror(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	list, err := ListAllPolicies(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for _, q := range list {
		if q.ID == p.ID {
			got = q.Breaking
		}
	}
	if !strings.HasPrefix(got, "Breaking mirror: 0 of 1 copies deleted") || !strings.Contains(got, "· 1 pending") {
		t.Fatalf("break progress = %q", got)
	}
}

func TestDeleteWithMirrorsStaysListedUntilReplicasGone(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	f.put(t, "docs/b.txt", "world", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if err := QueueMirrorDeletion(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	progress := func() (bool, string) {
		t.Helper()
		list, err := ListAllPolicies(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range list {
			if q.ID == p.ID {
				return true, q.Breaking
			}
		}
		return false, ""
	}
	present, got := progress()
	if !present || !strings.Contains(got, "of 2 copies deleted") || !strings.Contains(got, "· 2 pending") {
		t.Fatalf("before work: present=%v progress=%q", present, got)
	}
	if err := PurgePolicy(f.ctx, f.d, p.ID); err == nil {
		t.Fatal("purge accepted while replicas are still queued")
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	w.drain(f.ctx, "w")
	present, got = progress()
	if !present || !strings.Contains(got, "Deleting policy: 2 of 2 copies deleted") {
		t.Fatalf("after work: present=%v progress=%q", present, got)
	}
	if err := PurgePolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatalf("purge after every replica was deleted: %v", err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 0 {
		t.Fatalf("verified copies after break = %d, want 0", n)
	}
}
