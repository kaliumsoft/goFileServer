package slm

import (
	"strings"
	"testing"
	"time"
)

// A primary that changed under an unchanged size and mtime must not be replicated.
func TestMirrorRefusesPrimaryDifferingFromUpload(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "data", 10)
	b, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(f.ctx, "a.txt", strings.NewReader("DATA"), 4, time.Unix(10, 0)); err != nil {
		t.Fatal(err)
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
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
	_, err = (Worker{Queue: Queue{DB: f.d}, Files: f.fs}).RunOnce(f.ctx, "hash-test")
	if err == nil || !strings.Contains(err.Error(), "verification failed") {
		t.Fatalf("err = %v, want verification failure", err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 0 {
		t.Fatalf("verified copies = %d, want 0", n)
	}
}
