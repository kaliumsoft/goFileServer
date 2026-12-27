package slm

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ncclone/internal/storage"
)

// reuseFixture mirrors source to destA and holds that storage's folder, so tests can leave files there first.
type reuseFixture struct {
	mirrorFixture
	p    Policy
	dir  string // folder of destA
	key  string // where the copy of a.txt belongs
	kept string // .versions name of that key, without its suffix
}

func newReuseFixture(t *testing.T) reuseFixture {
	t.Helper()
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	label := "storage-" + strconv.FormatInt(f.source, 10)
	return reuseFixture{f, p, filepath.Join(f.fs.DataDir, "mirror-a"), label + "/a.txt", ".versions/" + label + "/a.txt"}
}

var oldTime = time.Unix(1000, 0)

// place leaves a file on destA that no copy records.
func (f reuseFixture) place(t *testing.T, key, body string) {
	t.Helper()
	name := filepath.Join(f.dir, key)
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(name, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
}

func (f reuseFixture) wantFile(t *testing.T, key, body string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(f.dir, key))
	if err != nil || string(got) != body {
		t.Fatalf("%s = %q, %v; want %q", key, got, err, body)
	}
}

func (f reuseFixture) wantUntouched(t *testing.T, key string) {
	t.Helper()
	fi, err := os.Stat(filepath.Join(f.dir, key))
	if err != nil || !fi.ModTime().Equal(oldTime) {
		t.Fatalf("%s was written: %v, %v", key, fi, err)
	}
}

// enqueue queues the copy jobs without running them.
func (f reuseFixture) enqueue(t *testing.T) Worker {
	t.Helper()
	entries, err := mirrorTestEntries(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := CreatePlan(f.ctx, f.d, f.p, seq(entries...))
	if err != nil {
		t.Fatal(err)
	}
	if err := ApprovePlan(f.ctx, f.d, plan.ID, f.p, seq(entries...), 1); err != nil {
		t.Fatal(err)
	}
	if err := EnqueueApprovedPlan(f.ctx, f.d, plan.ID); err != nil {
		t.Fatal(err)
	}
	return Worker{Queue: Queue{DB: f.d}, Files: f.fs}
}

func TestMirrorReusesIdenticalFile(t *testing.T) {
	for name, clear := range map[string]string{"recorded hash": "", "no recorded hash": "UPDATE filecache SET sha256=''"} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", "hello", 10)
			if clear != "" {
				if _, err := f.d.Exec(f.ctx, clear); err != nil {
					t.Fatal(err)
				}
			}
			f.place(t, f.key, "hello")
			if err := f.runMirror(t, f.p); err != nil {
				t.Fatal(err)
			}
			wantCopies(t, f.mirrorFixture, f.p, 1, 0)
			f.wantUntouched(t, f.key)
			for _, dir := range []string{".staging", ".versions"} {
				if _, err := os.Stat(filepath.Join(f.dir, dir)); !os.IsNotExist(err) {
					t.Fatalf("%s: %v", dir, err)
				}
			}
		})
	}
}

func TestMirrorKeepsUnknownFile(t *testing.T) {
	for name, old := range map[string]string{"same size": "HELLO", "other size": "an older file"} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", "hello", 10)
			f.place(t, f.key, old)
			w := f.enqueue(t)
			var job int64
			if err := f.d.QueryRow(f.ctx, "SELECT id FROM slm_jobs").Scan(&job); err != nil {
				t.Fatal(err)
			}
			// The first name for the kept file is taken.
			taken := f.kept + ".existing-" + strconv.FormatInt(job, 10)
			f.place(t, taken, "kept before")
			if ok, err := w.RunOnce(f.ctx, "test"); err != nil || !ok {
				t.Fatal(ok, err)
			}
			wantCopies(t, f.mirrorFixture, f.p, 1, 0)
			f.wantFile(t, f.key, "hello")
			f.wantFile(t, taken, "kept before")
			f.wantFile(t, taken+"-2", old)
		})
	}
}

// A recorded copy that is damaged is replaced, not reused or kept.
func TestMirrorRepairsQuarantinedCopyInPlace(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.place(t, f.key, "HELLO")
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET state='quarantined'"); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: Queue{DB: f.d}, Files: f.fs}).RunOnce(f.ctx, "test"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.wantFile(t, f.key, "hello")
	wantCopies(t, f.mirrorFixture, f.p, 1, 0)
	if _, err := os.Stat(filepath.Join(f.dir, ".versions")); !os.IsNotExist(err) {
		t.Fatal(".versions", err)
	}
}

// The existing file stays when the job ends without a record.
func TestMirrorReuseNeverRemovesTheFile(t *testing.T) {
	for name, c := range map[string]struct {
		change func(t *testing.T, f reuseFixture, job *Job)
		state  string
	}{
		"source changed": {func(t *testing.T, f reuseFixture, _ *Job) { f.put(t, "a.txt", "changed", 11) }, StateFailed},
		"mirror removed": {func(t *testing.T, f reuseFixture, _ *Job) {
			if _, err := f.d.Exec(f.ctx, "UPDATE slm_policies SET enabled=FALSE"); err != nil {
				t.Fatal(err)
			}
		}, StatePending},
		"source renamed": {func(t *testing.T, f reuseFixture, job *Job) {
			if _, err := f.d.Exec(f.ctx, "UPDATE slm_jobs SET object_key='moved/b.txt' WHERE id=?", job.ID); err != nil {
				t.Fatal(err)
			}
		}, StatePending},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", "hello", 10)
			f.place(t, f.key, "hello")
			w := f.enqueue(t)
			job, err := w.Queue.Claim(f.ctx, "test", time.Minute)
			if err != nil || job == nil {
				t.Fatal(job, err)
			}
			batch := w.newCopyBatch(f.ctx)
			if err := w.stage(f.ctx, &held{job: job, ctx: batch.ctx, release: func() {}}, batch); err != nil {
				t.Fatal(err)
			}
			c.change(t, f, job)
			_ = w.commitBatch(f.ctx, batch)
			f.wantFile(t, f.key, "hello")
			f.wantUntouched(t, f.key)
			var state string
			if err := f.d.QueryRow(f.ctx, "SELECT state FROM slm_jobs WHERE id=?", job.ID).Scan(&state); err != nil || state != c.state {
				t.Fatal(state, err)
			}
			if n := f.verifiedCopies(t, f.destA); n != 0 {
				t.Fatalf("%d copies recorded", n)
			}
		})
	}
}

// S3 moves by copy and delete, and a crash can leave this job's own copy in place with its staged object.
func TestMirrorReuseAndKeepOnObjectStore(t *testing.T) {
	for name, c := range map[string]struct{ old, kept string }{"reuse": {"hello", ""}, "keep": {"HELLO", "HELLO"}} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", "hello", 10)
			f.place(t, f.key, c.old)
			w := f.enqueue(t)
			job, err := w.Queue.Claim(f.ctx, "test", time.Minute)
			if err != nil || job == nil {
				t.Fatal(job, err)
			}
			staged := ".staging/" + strconv.FormatInt(job.ID, 10)
			f.place(t, staged, "hello")
			st, err := w.copyStage(f.ctx, job)
			if err != nil {
				t.Fatal(err)
			}
			st.dst = remote{st.dst, func(string, string) {}}
			if err := w.commit(f.ctx, job, st); err != nil {
				t.Fatal(err)
			}
			f.wantFile(t, f.key, "hello")
			if c.kept != "" {
				f.wantFile(t, f.kept+".existing-"+strconv.FormatInt(job.ID, 10), c.kept)
			} else {
				f.wantUntouched(t, f.key)
			}
			if _, err := os.Stat(filepath.Join(f.dir, staged)); !os.IsNotExist(err) {
				t.Fatal("staged object left", err)
			}
		})
	}
}

// prefixed is an object store where an object also has objects below its name.
type prefixed struct{ storage.Backend }

func (p prefixed) List(context.Context, string) ([]storage.Info, error) {
	return []storage.Info{{Name: "below"}}, nil
}

// Moving it would move what is below it too, so the job waits instead of overwriting it.
func TestMirrorDoesNotOverwriteObjectWithObjectsBelow(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	f.place(t, f.key, "HELLO")
	w := f.enqueue(t)
	job, err := w.Queue.Claim(f.ctx, "test", time.Minute)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	st, err := w.copyStage(f.ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	st.dst = prefixed{st.dst}
	if err := w.commit(f.ctx, job, st); err == nil {
		t.Fatal("overwritten")
	}
	f.wantFile(t, f.key, "HELLO")
}

// opened counts the reads of the destination.
type opened struct {
	storage.Backend
	n *int
}

func (o opened) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	*o.n++
	return o.Backend.Open(ctx, p)
}

func TestReusableDoesNotReadFileOfOtherSize(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	f.place(t, f.key, "an older file")
	w := f.enqueue(t)
	job, err := w.Queue.Claim(f.ctx, "test", time.Minute)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	dst, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	for body, want := range map[string]int{"an older file": 0, "HELLO": 1} {
		f.place(t, f.key, body)
		reads = 0
		seen, _, _, err := w.reusable(f.ctx, job, opened{dst, &reads}, strings.NewReader("hello"), 5, "")
		if err != nil || seen != nil || reads != want {
			t.Fatal(body, seen, reads, err)
		}
	}
}

// renameMirrored mirrors a.txt and renames it to b.txt in ncclone; the mirror has not followed yet.
func renameMirrored(t *testing.T) (reuseFixture, string) {
	t.Helper()
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.fs.MoveTo(f.ctx, e, f.source, "b.txt", false); err != nil {
		t.Fatal(err)
	}
	return f, "storage-" + strconv.FormatInt(f.source, 10) + "/b.txt"
}

func (f reuseFixture) follow(t *testing.T, key string) {
	t.Helper()
	if err := (Worker{Queue: Queue{DB: f.d}, Files: f.fs}).followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := f.d.QueryRow(f.ctx, "SELECT object_key FROM slm_copies").Scan(&got); err != nil || got != key {
		t.Fatal(got, err)
	}
}

func TestMirrorRenameKeepsUnknownFile(t *testing.T) {
	f, key := renameMirrored(t)
	f.place(t, key, "someone else's")
	var id int64
	if err := f.d.QueryRow(f.ctx, "SELECT id FROM slm_copies").Scan(&id); err != nil {
		t.Fatal(err)
	}
	f.follow(t, key)
	f.wantFile(t, key, "hello")
	f.wantFile(t, ".versions/"+key+".existing-r"+strconv.FormatInt(id, 10), "someone else's")
}

// A crash after the local rename and before the record leaves the copy at its new name: it stays there.
func TestMirrorRenameFinishesInterruptedMove(t *testing.T) {
	f, key := renameMirrored(t)
	if err := os.Rename(filepath.Join(f.dir, f.key), filepath.Join(f.dir, key)); err != nil {
		t.Fatal(err)
	}
	f.follow(t, key)
	f.wantFile(t, key, "hello")
	if _, err := os.Stat(filepath.Join(f.dir, ".versions")); !os.IsNotExist(err) {
		t.Fatal(".versions", err)
	}
}

// Tier copies share the staging and publishing code: what lies at their name is neither reused nor kept.
func TestTierJobDoesNotReuseOrKeep(t *testing.T) {
	for name, old := range map[string]string{"identical": "hello", "other": "HELLO"} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", "hello", 10)
			f.place(t, f.key, old)
			var g int64
			if err := f.d.QueryRow(f.ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
				VALUES (5, '', 0, 'ready', ?, 'a.txt') RETURNING id`, f.source).Scan(&g); err != nil {
				t.Fatal(err)
			}
			q := Queue{DB: f.d}
			if _, err := q.Enqueue(f.ctx, g, f.destA, 1, "tier", "tier-1", f.key); err != nil {
				t.Fatal(err)
			}
			if ok, err := (Worker{Queue: q, Files: f.fs}).RunOnce(f.ctx, "test"); err != nil || !ok {
				t.Fatal(ok, err)
			}
			f.wantFile(t, f.key, "hello")
			if fi, err := os.Stat(filepath.Join(f.dir, f.key)); err != nil || fi.ModTime().Equal(oldTime) {
				t.Fatal("not written", err)
			}
			if _, err := os.Stat(filepath.Join(f.dir, ".versions")); !os.IsNotExist(err) {
				t.Fatal(".versions", err)
			}
		})
	}
}

// Deleting the mirror does not remove a reused file that is the last copy.
func TestReusedCopyIsKeptAsLastCopy(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	f.place(t, f.key, "hello")
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.wantUntouched(t, f.key)
	if err := os.Remove(filepath.Join(f.fs.DataDir, "source", "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := BreakMirror(f.ctx, f.d, f.p.ID, true); err != nil {
		t.Fatal(err)
	}
	ok, err := (Worker{Queue: Queue{DB: f.d}, Files: f.fs}).RunOnce(f.ctx, "test")
	if !ok || err == nil || !strings.Contains(err.Error(), "kept:") {
		t.Fatal(ok, err)
	}
	f.wantUntouched(t, f.key)
}
