package slm

import (
	"os"
	"path/filepath"
	"testing"
)

// One unreachable mirror must not hold back the jobs of the others in the same run.
func TestDeadDestinationDoesNotBlockOthers(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "one", 10)
	for _, dst := range []int64{f.destA, f.destB} {
		p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: dst})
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
	}
	disk, away := filepath.Join(f.fs.DataDir, "mirror-a"), filepath.Join(f.fs.DataDir, "away")
	// A file where the folder was: the destination cannot be opened, unlike an empty folder that would be recreated.
	if err := os.Rename(disk, away); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(disk, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { os.Remove(disk); os.Rename(away, disk) }()
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	w.drain(f.ctx, "dead-test")
	if n := f.verifiedCopies(t, f.destB); n != 1 {
		t.Fatalf("healthy destination got %d verified copies, want 1", n)
	}
}
