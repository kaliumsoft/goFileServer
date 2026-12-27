package slm

import "testing"

// Deleting a mirror while copies are still queued must end in a purgeable policy.
func TestDeleteWithQueuedCopiesCanBePurged(t *testing.T) {
	f, p := queuedMirror(t)
	if err := QueueMirrorDeletion(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	drain(t, f)
	if err := PurgePolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestKeepFilesCancelsQueuedCopies(t *testing.T) {
	f, p := queuedMirror(t)
	if err := DeleteMirrorKeepFiles(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := PurgePolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestKeepFilesRefusesNonMirror(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "tier", SourceScope: "any", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteMirrorKeepFiles(f.ctx, f.d, p.ID); err == nil {
		t.Fatal("keep-files accepted a tier policy")
	}
}

// queuedMirror returns a mirror policy whose copy jobs are queued but not run.
func queuedMirror(t *testing.T) (mirrorFixture, Policy) {
	t.Helper()
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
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
	if snapshot, err := PlanPolicyJSON(f.ctx, f.d, plan.ID); err != nil || snapshot == "" {
		t.Fatalf("plan has no policy snapshot: %v", err)
	}
	return f, p
}

func drain(t *testing.T, f mirrorFixture) {
	t.Helper()
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	for {
		ok, err := w.RunOnce(f.ctx, "drain")
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return
		}
	}
}
