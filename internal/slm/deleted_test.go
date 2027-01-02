package slm

import (
	"context"
	"fmt"
	"io"
	"testing"
)

func TestMirrorFollowsRenameDeleteAndPurge(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "keep", "keep", 10) // the source must not look like an unmounted disk
	f.put(t, "a.txt", "data", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	label := fmt.Sprintf("storage-%d", f.source)
	var generation int64
	if err := f.d.QueryRow(f.ctx, "SELECT id FROM slm_generations WHERE source_path='a.txt'").Scan(&generation); err != nil {
		t.Fatal(err)
	}
	check := func(step, key string, rows int) {
		t.Helper()
		if err := w.followSources(f.ctx); err != nil {
			t.Fatalf("%s followSources: %v", step, err)
		}
		drainJobs(t, f.ctx, w)
		if err := w.purgeDeleted(f.ctx); err != nil {
			t.Fatalf("%s purgeDeleted: %v", step, err)
		}
		drainJobs(t, f.ctx, w)
		var n int
		if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_copies WHERE generation_id=? AND object_key=?", generation, key).Scan(&n); err != nil {
			t.Fatalf("%s query: %v", step, err)
		}
		if n != rows {
			t.Fatalf("%s: %d rows at %s, want %d", step, n, key, rows)
		}
		if found, err := exists(f.ctx, b, key); err != nil || found != (rows == 1) {
			t.Fatalf("%s: file at %s = %v %v", step, key, found, err)
		}
	}
	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	moved, _, err := f.fs.MoveTo(f.ctx, e, f.source, "b.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	check("rename", label+"/b.txt", 1)
	if err := f.fs.Delete(f.ctx, moved); err != nil {
		t.Fatal(err)
	}
	trashed := fmt.Sprintf(".trash/%s/b.txt.%d", label, generation)
	check("delete", trashed, 1)
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET deleted_at=deleted_at-31*86400 WHERE generation_id=?", generation); err != nil {
		t.Fatal(err)
	}
	check("purge", trashed, 0)
}

func drainJobs(t *testing.T, ctx context.Context, w Worker) {
	t.Helper()
	for {
		ok, err := w.RunOnce(ctx, "test")
		if err != nil {
			t.Fatalf("drainJobs: %v", err)
		}
		if !ok {
			return
		}
	}
}

func TestMirrorFollowsFileIdentity(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "keep", "keep", 10)
	f.put(t, "a.txt", "old", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	label := fmt.Sprintf("storage-%d", f.source)
	follow := func(key string) {
		t.Helper()
		if err := w.followSources(f.ctx); err != nil {
			t.Fatal(err)
		}
		if found, err := exists(f.ctx, b, key); err != nil || !found {
			t.Fatalf("no copy at %s: %v", key, err)
		}
	}
	move := func(from, to string) {
		t.Helper()
		e, err := f.fs.Get(f.ctx, f.source, from)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.fs.MoveTo(f.ctx, e, f.source, to, false); err != nil {
			t.Fatal(err)
		}
	}
	// Edited and renamed before the new content is copied: still a rename, and a new file at the old name is left alone.
	f.put(t, "a.txt", "edited", 11)
	move("a.txt", "b.txt")
	f.put(t, "a.txt", "other", 12)
	follow(label + "/b.txt")

	// A deleted file's copy is removed; restored from the trash, it is copied again.
	e, err := f.fs.Get(f.ctx, f.source, "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	var owner int64
	if err := f.d.QueryRow(f.ctx, "INSERT INTO users(username,display_name,password_hash,created_at) VALUES ('u','u','',0) RETURNING id").Scan(&owner); err != nil {
		t.Fatal(err)
	}
	trashed, err := f.fs.Trash(f.ctx, e, owner, "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, f.ctx, w)
	if found, _ := exists(f.ctx, b, label+"/b.txt"); found {
		t.Fatal("copy of deleted file kept")
	}
	if _, err := f.fs.RestoreItem(f.ctx, owner, trashed); err != nil {
		t.Fatal(err)
	}
	if p, err = LoadPolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := scanPage(f.ctx, f.d, p, nil, 0); err != nil {
		t.Fatal(err)
	}
	for ok := true; ok; {
		if ok, err = w.RunOnce(f.ctx, "mirror-test"); err != nil {
			t.Fatal(err)
		}
	}
	follow(label + "/b.txt")

	// A retry after a rollback finds the other file already moved aside and must not overwrite it.
	other := label + "/a.txt"
	var c mirrored
	if err := f.d.QueryRow(f.ctx, "SELECT generation_id,storage_id,object_key FROM slm_copies WHERE object_key=?", label+"/b.txt").Scan(&c.generation, &c.dst, &c.key); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := f.d.QueryRow(f.ctx, "SELECT generation_id FROM slm_copies WHERE object_key=?", other).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	aside := versionKey("", other, generation)
	if err := mkdirParents(f.ctx, b, aside); err != nil {
		t.Fatal(err)
	}
	if err := b.Rename(f.ctx, other, aside); err != nil {
		t.Fatal(err)
	}
	if err := b.Rename(f.ctx, c.key, other); err != nil {
		t.Fatal(err)
	}
	if err := makeRoom(f.ctx, f.d, b, c, other, ""); err != nil {
		t.Fatal(err)
	}
	if err := shift(f.ctx, f.d, b, c, other, 0); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{aside: "other", other: "edited"} {
		r, err := b.Open(f.ctx, key)
		if err != nil {
			t.Fatal(key, err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q %v, want %q", key, got, err, want)
		}
	}
}

// TestTrashMoveReDelete: a deleted file restored and re-deleted must re-queue
// the trash-move job. A 'done' trash-move job must not block re-enqueue, or the
// mirror copy stays at its original location and is never purged.
func TestTrashMoveReDelete(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "keep", "keep", 10)
	f.put(t, "a.txt", "data", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	label := fmt.Sprintf("storage-%d", f.source)

	var generation int64
	if err := f.d.QueryRow(f.ctx, "SELECT id FROM slm_generations WHERE source_path='a.txt'").Scan(&generation); err != nil {
		t.Fatal(err)
	}
	var owner int64
	if err := f.d.QueryRow(f.ctx, "INSERT INTO users(username,display_name,password_hash,created_at) VALUES ('u','u','',0) RETURNING id").Scan(&owner); err != nil {
		t.Fatal(err)
	}

	copyCount := func(key string) int {
		var n int
		if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_copies WHERE generation_id=? AND object_key=?", generation, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	existsObj := func(key string) bool {
		ok, err := exists(f.ctx, b, key)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	// First delete: copy moves to .trash/ via the trash-move job.
	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	trashed, err := f.fs.Trash(f.ctx, e, owner, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, f.ctx, w)
	trashedKey := fmt.Sprintf(".trash/%s/a.txt.%d", label, generation)
	if n := copyCount(trashedKey); n != 1 {
		t.Fatalf("after first delete: %d copies at %s, want 1", n, trashedKey)
	}
	if !existsObj(trashedKey) {
		t.Fatalf("object missing at %s", trashedKey)
	}

	// Restore: copy comes back from .trash/ to the original location.
	if _, err := f.fs.RestoreItem(f.ctx, owner, trashed); err != nil {
		t.Fatal(err)
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, f.ctx, w)
	origKey := fmt.Sprintf("%s/a.txt", label)
	if n := copyCount(origKey); n != 1 {
		t.Fatalf("after restore: %d copies at %s, want 1", n, origKey)
	}
	if !existsObj(origKey) {
		t.Fatalf("object missing at %s", origKey)
	}
	if n := copyCount(trashedKey); n != 0 {
		t.Fatalf("after restore: %d copies still at %s, want 0", n, trashedKey)
	}

	// Re-delete: copy must move to .trash/ again. The old 'done' trash-move job
	// must not block re-enqueue.
	e2, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.fs.Trash(f.ctx, e2, owner, "a.txt"); err != nil {
		t.Fatal(err)
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, f.ctx, w)
	if n := copyCount(trashedKey); n != 1 {
		t.Fatalf("after re-delete: %d copies at %s, want 1", n, trashedKey)
	}
	if n := copyCount(origKey); n != 0 {
		t.Fatalf("after re-delete: %d copies still at %s, want 0", n, origKey)
	}
}

// A copy that is not at its old name must not be queued for the trash again on every pass: its record moves to
// the trash name when the object is there, and is dropped when the object is gone.
func TestTrashMoveObjectNotAtOldName(t *testing.T) {
	for _, moved := range []bool{true, false} {
		t.Run(fmt.Sprintf("moved=%v", moved), func(t *testing.T) {
			f := newMirrorFixture(t)
			f.put(t, "keep", "keep", 10)
			f.put(t, "a.txt", "data", 10)
			p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: 30})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.runMirror(t, p); err != nil {
				t.Fatal(err)
			}
			w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
			b, err := f.fs.Backend(f.ctx, f.destA)
			if err != nil {
				t.Fatal(err)
			}
			var generation, owner int64
			if err := f.d.QueryRow(f.ctx, "SELECT id FROM slm_generations WHERE source_path='a.txt'").Scan(&generation); err != nil {
				t.Fatal(err)
			}
			if err := f.d.QueryRow(f.ctx, "INSERT INTO users(username,display_name,password_hash,created_at) VALUES ('u','u','',0) RETURNING id").Scan(&owner); err != nil {
				t.Fatal(err)
			}
			key := fmt.Sprintf("storage-%d/a.txt", f.source)
			trashedKey := fmt.Sprintf(".trash/%s.%d", key, generation)
			if moved { // an earlier run moved the object and did not record it
				if err := mkdirParents(f.ctx, b, trashedKey); err != nil {
					t.Fatal(err)
				}
				err = b.Rename(f.ctx, key, trashedKey)
			} else {
				err = b.Remove(f.ctx, key)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.fs.Trash(f.ctx, followupEntry(t, f, "a.txt"), owner, "a.txt"); err != nil {
				t.Fatal(err)
			}
			if err := w.followSources(f.ctx); err != nil {
				t.Fatal(err)
			}
			drainJobs(t, f.ctx, w)
			count := func(query string, args ...any) (n int) {
				t.Helper()
				if err := f.d.QueryRow(f.ctx, query, args...).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			want := 0
			if moved {
				want = 1
			}
			if n := count("SELECT COUNT(*) FROM slm_copies WHERE generation_id=?", generation); n != want {
				t.Fatalf("%d records, want %d", n, want)
			}
			if n := count("SELECT COUNT(*) FROM slm_copies WHERE generation_id=? AND object_key=? AND deleted_at>0", generation, trashedKey); n != want {
				t.Fatalf("%d records in the trash, want %d", n, want)
			}
			if err := w.followSources(f.ctx); err != nil {
				t.Fatal(err)
			}
			if n := count("SELECT COUNT(*) FROM slm_jobs WHERE action='trash-move' AND state='pending'"); n != 0 {
				t.Fatalf("the move is queued again: %d", n)
			}
		})
	}
}
