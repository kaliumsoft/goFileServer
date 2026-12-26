package slm

import (
	"errors"
	"strings"
	"testing"
	"time"

	"ncclone/internal/files"
)

func TestDeletingMirrorKeepsLastCopies(t *testing.T) {
	f, p := dropMirroredSource(t, true)
	if err := QueueMirrorDeletion(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	w.drain(f.ctx, "delete")
	wantCopies(t, f, p, 1, 1)
	var kept int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_jobs WHERE action='delete' AND state='pending' AND last_error LIKE 'kept: the original "docs/a.txt" is missing%'`).Scan(&kept); err != nil || kept != 2 {
		t.Fatalf("waiting kept jobs = %d, %v", kept, err)
	}
	progress := func() string {
		t.Helper()
		list, err := ListAllPolicies(f.ctx, f.d)
		if err != nil || len(list) != 1 {
			t.Fatalf("policies = %+v, %v", list, err)
		}
		return list[0].Breaking
	}
	const want = "Deleting policy: 0 of 2 copies deleted · 0 pending · 0 running · 0 failed · 2 kept because the original is missing"
	if got := progress(); got != want {
		t.Fatalf("progress = %q", got)
	}
	if err := PurgePolicy(f.ctx, f.d, p.ID); err == nil {
		t.Fatal("purged a policy that still keeps copies")
	}

	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Write(f.ctx, "docs/a.txt", strings.NewReader("hello"), 5, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_jobs SET next_run=0"); err != nil {
		t.Fatal(err)
	}
	w.drain(f.ctx, "again")
	wantCopies(t, f, p, 0, 0)
	if got := progress(); got != "Deleting policy: 2 of 2 copies deleted · 0 pending · 0 running · 0 failed" {
		t.Fatalf("progress = %q", got)
	}
	if err := PurgePolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestDeletingMirrorRemovesSpareCopies(t *testing.T) {
	for name, change := range map[string]func(*testing.T, mirrorFixture){
		"original present": func(*testing.T, mirrorFixture) {},
		"renamed, mirror not following yet": func(t *testing.T, f mirrorFixture) {
			if _, _, err := f.fs.MoveTo(f.ctx, followupEntry(t, f, "docs/a.txt"), f.source, "docs/b.txt", false); err != nil {
				t.Fatal(err)
			}
		},
		"in the user's trash": func(t *testing.T, f mirrorFixture) {
			var uid int64
			if err := f.d.QueryRow(f.ctx, `INSERT INTO users (username, display_name, home_storage_id, created_at) VALUES ('u','u',?,0) RETURNING id`, f.source).Scan(&uid); err != nil {
				t.Fatal(err)
			}
			if _, err := f.fs.Trash(f.ctx, followupEntry(t, f, "docs/a.txt"), uid, "docs/a.txt"); err != nil {
				t.Fatal(err)
			}
		},
		"original missing, source storage removed": func(t *testing.T, f mirrorFixture) {
			removeSourceBytes(t, f)
			if _, err := f.d.Exec(f.ctx, `UPDATE storages SET kind='removed' WHERE id=?`, f.source); err != nil {
				t.Fatal(err)
			}
		},
		"original missing, copy of a deleted file": func(t *testing.T, f mirrorFixture) {
			removeSourceBytes(t, f)
			if _, err := f.d.Exec(f.ctx, `UPDATE slm_copies SET deleted_at=1`); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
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
			change(t, f)
			if err := QueueMirrorDeletion(f.ctx, f.d, p.ID, true); err != nil {
				t.Fatal(err)
			}
			drain(t, f)
			wantCopies(t, f, p, 0, 0)
		})
	}
}

// An unmounted bucket that lost its keys is not a removed home: its original was never checked, so the copy stays.
func TestDeletingMirrorKeepsCopiesOfAnUnmountedBucket(t *testing.T) {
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
	if _, err := f.d.Exec(f.ctx, `UPDATE storages SET kind='removed', config='{"Bucket":"b","Endpoint":"s3.test"}' WHERE id=?`, f.source); err != nil {
		t.Fatal(err)
	}
	if err := f.fs.InvalidateBackend(f.source); err != nil {
		t.Fatal(err)
	}
	if err := QueueMirrorDeletion(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	ok, err := w.RunOnce(f.ctx, "test")
	if !ok || err == nil || !strings.Contains(err.Error(), "cannot be checked") {
		t.Fatalf("the delete was not refused: %v %v", ok, err)
	}
	wantCopies(t, f, p, 1, 0)
}

func TestCleanupRemovesCopyWhileAnotherStays(t *testing.T) {
	f, p := dropMirroredSource(t, true)
	p, err := LoadPolicy(f.ctx, f.d, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.Destinations = p.Destinations[:1]
	if _, err := SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	if err := CleanupDestination(f.ctx, f.d, p.ID, f.destB, "backup"); err != nil {
		t.Fatal(err)
	}
	drain(t, f)
	wantCopies(t, f, p, 1, 0)
}

func TestBreakWaitsForUnreachableSource(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	// An empty folder in place of the source looks like its unmounted disk.
	if _, err := f.d.Exec(f.ctx, `UPDATE storages SET config=? WHERE id=?`, `{"root":"`+t.TempDir()+`"}`, f.source); err != nil {
		t.Fatal(err)
	}
	if err := f.fs.InvalidateBackend(f.source); err != nil {
		t.Fatal(err)
	}
	// The one error that would end a job for good if it were wrapped.
	if _, err := f.fs.Backend(f.ctx, f.source); !errors.Is(err, files.ErrEmptyStorage) {
		t.Fatalf("source opened: %v", err)
	}
	if err := BreakMirror(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	w.drain(f.ctx, "break")
	wantCopies(t, f, p, 1, 0)
	var state, message string
	if err := f.d.QueryRow(f.ctx, `SELECT state, last_error FROM slm_jobs WHERE action='break'`).Scan(&state, &message); err != nil || state != StatePending || !strings.Contains(message, "cannot be checked") {
		t.Fatalf("job = %q %q, %v", state, message, err)
	}
}

func removeSourceBytes(t *testing.T, f mirrorFixture) {
	t.Helper()
	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Remove(f.ctx, "docs/a.txt"); err != nil {
		t.Fatal(err)
	}
}

// wantCopies counts both the records and the files on each destination.
func wantCopies(t *testing.T, f mirrorFixture, p Policy, a, b int) {
	t.Helper()
	for destination, want := range map[int64]int{f.destA: a, f.destB: b} {
		backend, err := f.fs.Backend(f.ctx, destination)
		if err != nil {
			t.Fatal(err)
		}
		stored := 0
		rows, err := f.d.Query(f.ctx, `SELECT object_key FROM slm_jobs WHERE destination_id=? AND action='copy'`, destination)
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, key)
		}
		rows.Close()
		for _, key := range keys {
			if _, err := backend.Stat(f.ctx, key); err == nil {
				stored++
			}
		}
		if n := f.verifiedCopies(t, destination); n != want || stored != want {
			t.Fatalf("policy %d, storage %d: %d records, %d files, want %d", p.ID, destination, n, stored, want)
		}
	}
}
