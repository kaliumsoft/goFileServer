package slm

import (
	"fmt"
	"testing"
)

// With more copies than one pass can check, every copy still gets its turn.
func TestCheckDueReachesEveryReplica(t *testing.T) {
	defer func(n int) { checkPassLimit = n }(checkPassLimit)
	checkPassLimit = 2
	f := newMirrorFixture(t)
	for i := range 5 {
		f.put(t, fmt.Sprintf("f%d", i), "data", 10)
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at = 1"); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	for range 6 { // a pass every 12 hours, each copy due again after 24
		if err := w.checkDue(f.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at = checked_at - 43201 WHERE checked_at > 100000"); err != nil {
			t.Fatal(err)
		}
	}
	var never, all int
	if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FILTER (WHERE checked_at = 1), COUNT(*) FROM slm_copies").Scan(&never, &all); err != nil {
		t.Fatal(err)
	}
	if all != 5 || never != 0 {
		t.Fatalf("%d of %d copies never checked", never, all)
	}
}
