package slm

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kaliumstorage/internal/storage"
)

// remote makes a local folder look like S3, where a rename is a copy and a delete, and runs during in each of them.
type remote struct {
	storage.Backend
	during func(op, p string)
}

func (r remote) Copy(ctx context.Context, from, to string) error {
	r.during("copy", from)
	if err := mkdirParents(ctx, r.Backend, to); err != nil { // S3 needs no folders
		return err
	}
	return r.Backend.Copy(ctx, from, to)
}

func (r remote) Remove(ctx context.Context, p string) error {
	r.during("remove", p)
	return r.Backend.Remove(ctx, p)
}

// List answers for an object as S3 does: nothing is below it.
func (r remote) List(ctx context.Context, p string) ([]storage.Info, error) {
	if i, err := r.Backend.Stat(ctx, p); err != nil || !i.IsDir {
		return nil, err
	}
	return r.Backend.List(ctx, p)
}

func (f mirrorFixture) wantObjects(t *testing.T, b storage.Backend, want map[string]string) {
	t.Helper()
	for key, text := range want {
		r, err := b.Open(f.ctx, key)
		if err != nil {
			t.Fatal(key, err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(got) != text {
			t.Fatalf("%s = %q %v, want %q", key, got, err, text)
		}
		var n int
		if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_copies WHERE object_key=? AND state='verified'", key).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%d copies recorded at %s, %v", n, key, err)
		}
	}
}

// While objects move, other writes go through, and every recorded copy exists.
func TestMirrorMovesOutsideTransactions(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "one", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	local, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	ops := 0
	b := remote{local, func(op, p string) {
		ops++
		start := time.Now()
		f.put(t, fmt.Sprintf("upload-%d", ops), "x", 10) // takes the lock of the source storage too
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("an upload waited %v for %s %s", d, op, p)
		}
		rows, err := f.d.Query(f.ctx, "SELECT object_key FROM slm_copies WHERE storage_id=? AND state='verified'", f.destA)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				t.Fatal(err)
			}
			if op == "remove" && key == p {
				t.Errorf("%s is removed while it is recorded", key)
			}
			if found, err := exists(f.ctx, local, key); err != nil || !found {
				t.Errorf("recorded copy %s does not exist during %s %s: %v", key, op, p, err)
			}
		}
	}}

	// A new version takes the name; the old one moves to .versions.
	f.put(t, "a.txt", "two!", 11)
	if p, err = LoadPolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := scanPage(f.ctx, f.d, p, nil, 0); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	job, err := w.Queue.claim(f.ctx, &claimCache{}, "test", time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v, %v", job, err)
	}
	st, err := w.copyStage(f.ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	st.dst = b
	if err := w.commit(f.ctx, job, st); err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("storage-%d/a.txt", f.source)
	var first int64
	if err := f.d.QueryRow(f.ctx, "SELECT MIN(generation_id) FROM slm_copies").Scan(&first); err != nil {
		t.Fatal(err)
	}
	f.wantObjects(t, local, map[string]string{key: "two!", versionKey("", key, first): "one"})

	// The same for a copy that follows its file.
	c := mirrored{generation: job.GenerationID, dst: f.destA, key: key}
	if err := f.d.QueryRow(f.ctx, "SELECT id FROM slm_copies WHERE object_key=?", key).Scan(&c.id); err != nil {
		t.Fatal(err)
	}
	if err := shift(f.ctx, f.d, b, c, "moved/b.txt", 0); err != nil {
		t.Fatal(err)
	}
	f.wantObjects(t, local, map[string]string{"moved/b.txt": "two!"})
	if ops != 6 {
		t.Fatalf("%d copies and removes, want 6", ops)
	}
	if err := moveObject(f.ctx, f.d, b, "moved", "moved/in", nil); err == nil {
		t.Fatal("moved an object into itself")
	}
}

// A destination that fails does not undo or stop the others, and catches up on the next run.
func TestFollowContinuesPastFailingDestination(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "one", 10)
	for _, dst := range []int64{f.destA, f.destB} {
		p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: dst})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.runMirror(t, p); err != nil {
			t.Fatal(err)
		}
	}
	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.fs.MoveTo(f.ctx, e, f.source, "b.txt", false); err != nil {
		t.Fatal(err)
	}
	disk, away := filepath.Join(f.fs.DataDir, "mirror-a"), filepath.Join(f.fs.DataDir, "away")
	f.fs.Close()
	if err := os.Rename(disk, away); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	at := func(dst int64, name string) {
		t.Helper()
		var key string
		if err := f.d.QueryRow(f.ctx, "SELECT object_key FROM slm_copies WHERE storage_id=?", dst).Scan(&key); err != nil || key != fmt.Sprintf("storage-%d/%s", f.source, name) {
			t.Fatalf("copy on %d at %q, %v; want %s", dst, key, err, name)
		}
	}
	if err := w.followSources(f.ctx); err == nil {
		t.Fatal("missing destination not reported")
	}
	at(f.destA, "a.txt")
	at(f.destB, "b.txt")
	if err := os.Rename(away, disk); err != nil {
		t.Fatal(err)
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	at(f.destA, "b.txt")
	at(f.destB, "b.txt")
}

// Edit, rename, delete and purge against a real S3 server.
func TestMirrorMovesLiveS3(t *testing.T) {
	config := os.Getenv("KALIUMSTORAGE_TEST_S3")
	if config == "" {
		t.Skip("KALIUMSTORAGE_TEST_S3 not set")
	}
	f := newMirrorFixture(t)
	if _, err := f.d.Exec(f.ctx, "UPDATE storages SET kind='s3', config=? WHERE id=?", config, f.destA); err != nil {
		t.Fatal(err)
	}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("slm-move-test-%d", time.Now().UnixNano())
	defer b.Remove(f.ctx, prefix)
	f.put(t, "keep", "keep", 10)
	f.put(t, "a.txt", "one", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: prefix, TrashDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.put(t, "a.txt", "two!", 11)
	if p, err = LoadPolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := scanPage(f.ctx, f.d, p, nil, 0); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if ok, err := w.RunOnce(f.ctx, "live"); err != nil || !ok {
		t.Fatalf("run: %v, %v", ok, err)
	}
	var first, second int64
	if err := f.d.QueryRow(f.ctx, "SELECT MIN(id), MAX(id) FROM slm_generations WHERE source_path='a.txt'").Scan(&first, &second); err != nil {
		t.Fatal(err)
	}
	dir := fmt.Sprintf("storage-%d/", f.source)
	f.wantObjects(t, b, map[string]string{prefix + "/" + dir + "a.txt": "two!", fmt.Sprintf("%s/.versions/%sa.txt.%d", prefix, dir, first): "one"})

	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if e, _, err = f.fs.MoveTo(f.ctx, e, f.source, "b.txt", false); err != nil {
		t.Fatal(err)
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.wantObjects(t, b, map[string]string{prefix + "/" + dir + "b.txt": "two!", fmt.Sprintf("%s/.versions/%sb.txt.%d", prefix, dir, first): "one"})

	if err := f.fs.Delete(f.ctx, e); err != nil {
		t.Fatal(err)
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	trashed := map[string]string{fmt.Sprintf("%s/.trash/%sb.txt.%d", prefix, dir, second): "two!", fmt.Sprintf("%s/.trash/%sb.txt.%d", prefix, dir, first): "one"}
	f.wantObjects(t, b, trashed)
	if found, err := exists(f.ctx, b, prefix+"/"+dir+"b.txt"); err != nil || found {
		t.Fatalf("copy left at its old name: %v, %v", found, err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET deleted_at=1 WHERE deleted_at>0"); err != nil {
		t.Fatal(err)
	}
	if err := w.purgeDeleted(f.ctx); err != nil {
		t.Fatal(err)
	}
	for key := range trashed {
		if found, err := exists(f.ctx, b, key); err != nil || found {
			t.Fatalf("%s not purged: %v", key, err)
		}
	}
}
