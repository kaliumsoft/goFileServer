package files

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/storage"
)

// interrupted starts a move of src to dst and stops it: before the commit, or right after it, before the source is deleted.
func interrupted(t *testing.T, s *Service, src *Entry, dst string, old *Entry, commit bool) operation {
	t.Helper()
	ctx := context.Background()
	be, err := s.Backend(ctx, src.StorageID)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := backendTree(ctx, be, src.Path)
	if err != nil {
		t.Fatal(err)
	}
	o := operation{ID: randHex(16), Kind: "move", FileID: src.ID, SrcSID: src.StorageID, SrcPath: src.Path, DstSID: src.StorageID,
		DstPath: dst, Details: operationDetails{Old: old, Fingerprint: fingerprint(tr)}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(ensureDir(ctx, be, parentOf(o.stage())))
	if old != nil {
		o.Details.BackupPath = parentOf(o.stage()) + "/old"
	}
	must(s.beginOperation(ctx, &o))
	must(be.Copy(ctx, src.Path, o.stage()))
	if old != nil {
		must(be.Rename(ctx, dst, o.Details.BackupPath))
	}
	must(be.Rename(ctx, o.stage(), dst))
	if commit {
		must(s.commitTransfer(ctx, &o, tr))
	}
	return o
}

// recovered runs Recover and checks that it closed every operation and left no staging folder.
func recovered(t *testing.T, s *Service, o operation) storage.Backend {
	t.Helper()
	ctx := context.Background()
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM file_operations`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d operations left, %v", n, err)
	}
	be, err := s.Backend(ctx, o.DstSID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.Stat(ctx, parentOf(o.stage())); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("staging folder left: %v", err)
	}
	return be
}

func TestRecoverKeepsNewFileAtMovedSource(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	o := interrupted(t, s, putText(t, s, sid, "a.txt", "old"), "b.txt", nil, true)
	putText(t, s, sid, "a.txt", "new") // same size, so the same fingerprint
	recovered(t, s, o)
	if a, b := readText(t, s, sid, "a.txt"), readText(t, s, sid, "b.txt"); a != "new" || b != "old" {
		t.Fatalf("a.txt %q, b.txt %q", a, b)
	}

	// A file the index has not seen, put there outside kaliumstorage.
	o = interrupted(t, s, putText(t, s, sid, "c.txt", "old"), "d.txt", nil, true)
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.Write(ctx, "c.txt", strings.NewReader("outside"), 7, time.Time{}); err != nil {
		t.Fatal(err)
	}
	recovered(t, s, o)
	if got := readText(t, s, sid, "c.txt"); got != "outside" {
		t.Fatalf("c.txt %q", got)
	}
}

func TestRecoverFinishesInterruptedInStorageRename(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	src := putText(t, s, sid, "a.txt", "old")
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := backendTree(ctx, be, src.Path)
	if err != nil {
		t.Fatal(err)
	}
	o := operation{ID: randHex(16), Kind: "move", FileID: src.ID, SrcSID: sid, SrcPath: src.Path, DstSID: sid,
		DstPath: "b.txt", Details: operationDetails{Fingerprint: fingerprint(tree)}}
	if err := s.beginOperation(ctx, &o); err != nil {
		t.Fatal(err)
	}
	if err := be.Rename(ctx, src.Path, o.DstPath); err != nil {
		t.Fatal(err)
	}

	recovered(t, s, o)
	if got := readText(t, s, sid, "b.txt"); got != "old" {
		t.Fatalf("b.txt %q", got)
	}
	if _, err := s.Get(ctx, sid, "a.txt"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("source index row remains: %v", err)
	}
	moved, err := s.Get(ctx, sid, "b.txt")
	if err != nil || moved.ID != src.ID {
		t.Fatalf("moved row %#v, %v", moved, err)
	}
}

func TestRecoverRenameChecksRecordedHashes(t *testing.T) {
	ctx := t.Context()
	s, sid, _ := lifecycleService(t)
	dir, err := s.Mkdir(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	child := putText(t, s, sid, "docs/note", "old")
	o := interrupted(t, s, dir, "moved", nil, false)
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := be.Remove(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.Write(ctx, "moved/note", strings.NewReader("new"), 3, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Recover(ctx); !errors.Is(err, ErrInvalid) || pendingOperations(t, s) != 1 {
		t.Fatalf("changed file should keep its journal: %v", err)
	}
	if got := readText(t, s, sid, "moved/note"); got != "new" {
		t.Fatalf("changed bytes lost: %q", got)
	}
	// Older rows without a digest still recover by tree shape.
	if _, err := s.DB.Exec(ctx, `UPDATE filecache SET sha256 = '' WHERE id = ?`, child.ID); err != nil {
		t.Fatal(err)
	}
	recovered(t, s, o)
	if got, err := row(ctx, s.DB, sid, "moved/note"); err != nil || got.ID != child.ID {
		t.Fatalf("missing digest: %+v, %v", got, err)
	}
}

func TestRecoverFinishesSourceDelete(t *testing.T) {
	ctx := context.Background()
	for name, halfway := range map[string]bool{"not started": false, "folder half deleted": true} {
		t.Run(name, func(t *testing.T) {
			s, sid, _ := lifecycleService(t)
			dir, err := s.Mkdir(ctx, sid, "docs")
			if err != nil {
				t.Fatal(err)
			}
			putText(t, s, sid, "docs/1", "one")
			putText(t, s, sid, "docs/2", "two")
			o := interrupted(t, s, dir, "moved", nil, true)
			if halfway {
				be, err := s.Backend(ctx, sid)
				if err != nil {
					t.Fatal(err)
				}
				if err := removeSource(ctx, be, o); err != nil {
					t.Fatal(err)
				}
				if _, err := be.Stat(ctx, "docs"); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("source still at its path: %v", err)
				}
				if err := be.Remove(ctx, parentOf(o.stage())+"/source/1"); err != nil {
					t.Fatal(err)
				}
			}
			be := recovered(t, s, o)
			if _, err := be.Stat(ctx, "docs"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("source left: %v", err)
			}
			if a, b := readText(t, s, sid, "moved/1"), readText(t, s, sid, "moved/2"); a != "one" || b != "two" {
				t.Fatalf("moved files %q %q", a, b)
			}
		})
	}
}

func TestRecoverKeepsNewerDestination(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	o := interrupted(t, s, putText(t, s, sid, "a.txt", "one"), "b.txt", nil, false)
	putText(t, s, sid, "b.txt", "new")
	recovered(t, s, o)
	if a, b := readText(t, s, sid, "a.txt"), readText(t, s, sid, "b.txt"); a != "one" || b != "new" {
		t.Fatalf("a.txt %q, b.txt %q", a, b)
	}

	// The transfer had set an older file aside: it comes back under another name.
	old := putText(t, s, sid, "c.txt", "old")
	o = interrupted(t, s, putText(t, s, sid, "d.txt", "two"), "c.txt", old, false)
	putText(t, s, sid, "c.txt", "new")
	recovered(t, s, o)
	if c, r := readText(t, s, sid, "c.txt"), readText(t, s, sid, "c (recovered "+o.ID+").txt"); c != "new" || r != "old" {
		t.Fatalf("c.txt %q, recovered %q", c, r)
	}

	// Nothing newer: the destination is undone as before.
	old = putText(t, s, sid, "e.txt", "old")
	o = interrupted(t, s, putText(t, s, sid, "f.txt", "two"), "e.txt", old, false)
	recovered(t, s, o)
	o = interrupted(t, s, putText(t, s, sid, "g.txt", "two"), "h.txt", nil, false)
	be := recovered(t, s, o)
	if got := readText(t, s, sid, "e.txt"); got != "old" {
		t.Fatalf("e.txt %q", got)
	}
	if _, err := be.Stat(ctx, "h.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("undone destination left: %v", err)
	}
}

// cancelOnRemove ends the request when the source of a move is deleted.
type cancelOnRemove struct {
	storage.Backend
	cancel func()
}

func (b cancelOnRemove) Remove(ctx context.Context, p string) error {
	b.cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.Backend.Remove(ctx, p)
}

func TestMoveFinishesAfterDisconnect(t *testing.T) {
	s, sid, _ := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "one")
	be, err := s.Backend(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.backends[sid] = cancelOnRemove{be, cancel}
	s.Move(ctx, e, "b.txt", false) // the answer is lost with the client
	if _, err := be.Stat(context.Background(), "a.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("source left: %v", err)
	}
	var n int
	if err := s.DB.QueryRow(context.Background(), `SELECT COUNT(*) FROM file_operations`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d operations left, %v", n, err)
	}
}
