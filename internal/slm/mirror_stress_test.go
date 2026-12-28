package slm

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

// Stress tests: many files, concurrent edits during mirror runs, and deletes.
// Skipped under -short. Run with: go test -race -count=1 -run Stress ./internal/slm

func stressSkip(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("stress test")
	}
}

func stressBody(i, gen int) string {
	return fmt.Sprintf("file %d gen %d %s", i, gen, strings.Repeat("x", 64+i%97))
}

func TestStressManyFilesMirror(t *testing.T) {
	stressSkip(t)
	f := newMirrorFixture(t)
	const n = 500
	for i := 0; i < n; i++ {
		f.put(t, fmt.Sprintf("d%02d_f%04d.txt", i%20, i), stressBody(i, 0), int64(1000+i))
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: 30, AutoRecover: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if got := f.verifiedCopies(t, f.destA); got != n {
		t.Fatalf("verified copies = %d, want %d", got, n)
	}
	// Re-run must be a no-op: nothing new, nothing lost.
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if got := f.verifiedCopies(t, f.destA); got != n {
		t.Fatalf("after rerun verified copies = %d, want %d", got, n)
	}
}

func TestStressConcurrentEditsDuringMirror(t *testing.T) {
	stressSkip(t)
	f := newMirrorFixture(t)
	const n = 200
	for i := 0; i < n; i++ {
		f.put(t, fmt.Sprintf("f%04d.txt", i), stressBody(i, 0), int64(1000+i))
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: 30, AutoRecover: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}

	// Writers rewrite every file twice, in order per file; files are written concurrently.
	// files.Put needs its caller to serialize writes to one path, as vfs does.
	var wg sync.WaitGroup
	errs := make(chan error, n)
	slots := make(chan struct{}, 8) // bounded: each writer holds a DB connection (PostgreSQL max_connections is 100)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			for gen := 1; gen <= 2; gen++ {
				body := stressBody(i, gen)
				if _, _, err := f.fs.Put(f.ctx, f.source, fmt.Sprintf("f%04d.txt", i), strings.NewReader(body), int64(len(body)), int64(2000*gen+i), ""); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	// runMirror calls t.Fatal, which must not run off the test goroutine, so the
	// mirror loop only runs the mirror and reports the result through the channel.
	mirrorDone := make(chan error, 3)
	go func() {
		defer close(mirrorDone)
		for r := 0; r < 3; r++ {
			mirrorDone <- f.mirrorOnce(p)
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent put: %v", err)
	}
	// A copy caught mid-edit may fail verification; that is reported, not fatal.
	// The final pass below is the strict check.
	for err := range mirrorDone {
		if err != nil {
			t.Logf("mirror during edits (expected while source changes): %v", err)
		}
	}

	// Final pass after edits settle: every copy must match the latest source bytes.
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	// Older generations stay as verified versions under .versions/; the current copy of each file must be one.
	var current int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_copies WHERE storage_id=? AND state='verified' AND object_key NOT LIKE '.versions/%'`, f.destA).Scan(&current); err != nil {
		t.Fatal(err)
	}
	if current != n {
		t.Fatalf("current verified copies = %d, want %d", current, n)
	}
	dst, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		name, want := fmt.Sprintf("f%04d.txt", i), stressBody(i, 2)
		if got, ok := f.readSource(t, name); !ok || got != want {
			t.Fatalf("%s: source = %q, want %q", name, got, want)
		}
		var key string
		if err := f.d.QueryRow(f.ctx, `SELECT c.object_key FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
			WHERE c.storage_id=? AND c.state='verified' AND c.object_key NOT LIKE '.versions/%' AND g.source_path=?`, f.destA, name).Scan(&key); err != nil {
			t.Fatalf("%s: current copy: %v", name, err)
		}
		r, err := dst.Open(f.ctx, key)
		if err != nil {
			t.Fatalf("%s: open copy: %v", name, err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(got) != want {
			t.Fatalf("%s: copy = %q, want %q (%v)", name, got, want, err)
		}
	}
}

func TestStressDeleteManyThenFollow(t *testing.T) {
	stressSkip(t)
	f, w, p := followupMirror(t)
	const n = 300
	for i := 0; i < n; i++ {
		f.put(t, fmt.Sprintf("f%04d.txt", i), stressBody(i, 0), int64(1000+i))
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var uid int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO users (username, display_name, home_storage_id, created_at) VALUES ('stress','stress',?,0) RETURNING id`, f.source).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	const del = 150
	for i := 0; i < del; i++ {
		name := fmt.Sprintf("f%04d.txt", i)
		if _, err := f.fs.Trash(f.ctx, followupEntry(t, f, name), uid, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, f.ctx, w)
	var marked int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_copies WHERE deleted_at>0`).Scan(&marked); err != nil {
		t.Fatal(err)
	}
	if marked != del {
		t.Fatalf("copies marked deleted = %d, want %d", marked, del)
	}
	// Auto-recovery must not bring back any trashed file.
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < del; i++ {
		if _, ok := f.readSource(t, fmt.Sprintf("f%04d.txt", i)); ok {
			t.Fatalf("trashed file f%04d.txt came back", i)
		}
	}
}

// mirrorOnce is runMirror without t: it returns errors so it can run off the test goroutine.
func (f mirrorFixture) mirrorOnce(p Policy) error {
	entries, err := mirrorTestEntries(f.ctx, f.d)
	if err != nil {
		return err
	}
	plan, err := CreatePlan(f.ctx, f.d, p, seq(entries...))
	if err != nil {
		return err
	}
	if err := ApprovePlan(f.ctx, f.d, plan.ID, p, seq(entries...), 1); err != nil {
		return err
	}
	if err := EnqueueApprovedPlan(f.ctx, f.d, plan.ID); err != nil {
		return err
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	for {
		ok, err := w.RunOnce(f.ctx, "mirror-test")
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}
}
