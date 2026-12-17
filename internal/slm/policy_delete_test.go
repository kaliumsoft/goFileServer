package slm

import (
	"errors"
	"testing"

	"ncclone/internal/db"
)

func TestDeleteMissingPolicyReportsNotFound(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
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
	for range 2 {
		if err := cleanup("old"); err != nil {
			t.Fatal(err)
		}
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
