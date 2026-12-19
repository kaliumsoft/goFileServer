package slm

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestContinuousMirror(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: "photos/", Glob: "*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mirrorPage(f.ctx, f.d, p); err == nil {
		t.Fatal("scan without approval")
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	scan := func() {
		t.Helper()
		if _, err := mirrorPage(f.ctx, f.d, p); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	f.put(t, "a.txt", "world", 10)
	scan()
	scan()
	w.drain(f.ctx, "w")
	if n := f.verifiedCopies(t, f.destA); n != 2 {
		t.Fatalf("copies %d", n)
	}
	var key string
	if err := f.d.QueryRow(f.ctx, "SELECT object_key FROM slm_copies LIMIT 1").Scan(&key); err != nil || !strings.HasPrefix(key, "photos/") {
		t.Fatal(key, err)
	}
	f.put(t, "b.txt", "first", 10)
	scan()
	f.put(t, "b.txt", "other", 10)
	w.drain(f.ctx, "w")
	if n := f.verifiedCopies(t, f.destA); n != 2 {
		t.Fatal("stale job published")
	}
	scan()
	if err := QueueMirrorDeletion(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	w.drain(f.ctx, "w")
	if err := resumeDeletions(f.ctx, f.d); err != nil {
		t.Fatal(err)
	}
	w.drain(f.ctx, "w")
	if n := f.verifiedCopies(t, f.destA); n != 0 {
		t.Fatal("late copy survived deletion")
	}
}

func TestMirrorPrefixesAndRevision(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "hello", 10)
	for _, prefix := range []string{"a", "b"} {
		p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.runMirror(t, p); err != nil {
			t.Fatal(err)
		}
		p.Revision = 0
		edited, err := SavePolicy(f.ctx, f.d, p)
		if err != nil || edited.Revision != 2 {
			t.Fatal(edited, err)
		}
		if _, err := mirrorPage(f.ctx, f.d, edited); err == nil {
			t.Fatal("edit retained authorization")
		}
	}
	if n := f.verifiedCopies(t, f.destA); n != 2 {
		t.Fatal(n)
	}
}
func TestMirrorScanBoundary(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, Glob: "*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1001)
 INSERT INTO filecache(storage_id,path,name,is_dir,size,mtime,storage_mtime,etag) SELECT ?, 'x'||i,'x'||i,FALSE,1,1,1,'v' FROM n`, f.source); err != nil {
		t.Fatal(err)
	}
	cursor, err := mirrorPage(f.ctx, f.d, p)
	if err != nil || cursor == 0 {
		t.Fatal(cursor, err)
	}
	saved, err := LoadPolicy(f.ctx, f.d, p.ID)
	if err != nil || saved.Cursor != cursor {
		t.Fatal(saved, err)
	}
	if next, err := mirrorPage(f.ctx, f.d, saved); err != nil || next != 0 {
		t.Fatal(next, err)
	}
	if err := SetPolicyEnabled(f.ctx, f.d, p.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := mirrorPage(f.ctx, f.d, p); err == nil {
		t.Fatal("paused scan ran")
	}
}
func TestWorkerReconcilesOnStartup(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: "nightly/photos"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.put(t, "new.txt", "new", 10)
	if _, _, err := f.fs.Put(f.ctx, f.destB, "replica.txt", strings.NewReader("hidden"), 6, 10, ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); (Worker{Queue: Queue{DB: f.d}, Files: f.fs}).Run(ctx, "startup") }()
	defer func() { cancel(); <-done }()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal("worker missed new file")
		case <-ticker.C:
			if f.verifiedCopies(t, f.destA) == 0 {
				continue
			}
			var n int
			if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_jobs WHERE policy_id=?", p.ID).Scan(&n); err != nil || n != 1 {
				t.Fatal(n, err)
			}
			policies, err := ListAllPolicies(f.ctx, f.d)
			if err != nil || len(policies) != 1 || strings.Contains(policies[0].Health, "retained") || len(policies[0].Retained) != 0 {
				t.Fatal(policies, err)
			}
			return
		}
	}
}
