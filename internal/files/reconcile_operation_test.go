package files

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"kaliumstorage/internal/storage"
)

// listedRename lists folders right after a rename, as an unlocked request can before the index is moved.
type listedRename struct {
	storage.Backend
	list func()
}

func (b listedRename) Rename(ctx context.Context, from, to string) error {
	err := b.Backend.Rename(ctx, from, to)
	if err == nil {
		b.list()
	}
	return err
}

// etagAfterListing reconciles the indexed folder p and returns its ETag before and after.
func etagAfterListing(t *testing.T, s *Service, sid int64, p string) (string, string) {
	t.Helper()
	ctx := context.Background()
	before, err := row(ctx, s.DB, sid, p)
	if errors.Is(err, ErrNotExist) { // moved away already: there is no folder to list
		return "", ""
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(ctx, before); err != nil {
		t.Fatal(err)
	}
	after, err := row(ctx, s.DB, sid, p)
	if err != nil {
		t.Fatal(err)
	}
	return before.ETag, after.ETag
}

func testListingDuringOperations(t *testing.T, item, file, moved, movedFile string, folders, listed []string) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	for _, p := range folders {
		if _, err := s.Mkdir(ctx, sid, p); err != nil {
			t.Fatal(err)
		}
	}
	putText(t, s, sid, file, "one")
	id := putText(t, s, sid, file, "two").ID
	if _, err := s.DB.Exec(ctx, `INSERT INTO shares (owner_id, file_id, type, token, permissions, target_name)
		VALUES (?, ?, 'link', 'token', 1, 'a.raw')`, uid, id); err != nil {
		t.Fatal(err)
	}
	keeps := func(p string) {
		t.Helper()
		e, err := s.Get(ctx, sid, p)
		if err != nil {
			t.Fatal(err)
		}
		versions, err := s.Versions(ctx, e.ID)
		if err != nil {
			t.Fatal(err)
		}
		var shares int
		if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM shares WHERE file_id = ?`, e.ID).Scan(&shares); err != nil {
			t.Fatal(err)
		}
		if e.ID != id || len(versions) != 1 || shares != 1 {
			t.Fatalf("%s: id %d (want %d), %d versions, %d shares", p, e.ID, id, len(versions), shares)
		}
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	listings := 0
	s.backends[sid] = listedRename{be, func() {
		listings++
		for _, p := range listed {
			if before, after := etagAfterListing(t, s, sid, p); before != after {
				t.Errorf("listing %d of %q: ETag changed", listings, p)
			}
		}
	}}
	get := func(p string) *Entry {
		t.Helper()
		e, err := s.Get(ctx, sid, p)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}

	trashed, err := s.Trash(ctx, get(item), uid, item)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.RestoreTrash(ctx, uid, trashed.ID); err != nil {
		t.Fatalf("restore: %v", err)
	}
	keeps(file)
	if _, _, err := s.Move(ctx, get(item), moved, false); err != nil {
		t.Fatalf("move: %v", err)
	}
	keeps(movedFile)
	if listings != 3 {
		t.Fatalf("%d listings, want 3", listings)
	}
}

func TestListingDuringOperationKeepsFile(t *testing.T) {
	testListingDuringOperations(t, "a.raw", "a.raw", "b.raw", "b.raw", nil, []string{""})
}

func TestListingDuringOperationKeepsFileInFolder(t *testing.T) {
	testListingDuringOperations(t, "parent/folder", "parent/folder/a.raw", "parent/moved", "parent/moved/a.raw",
		[]string{"parent", "parent/folder"}, []string{"parent", "parent/folder"})
}

// addOperation begins a running operation; end stops it and leaves its journal row.
func addOperation(t *testing.T, s *Service, sid int64, kind, src, dst string) (operation, func()) {
	t.Helper()
	o := operation{Kind: kind, FileID: 1, SrcSID: sid, SrcPath: src, DstSID: sid, DstPath: dst}
	end, err := s.startOperation(context.Background(), &o)
	if err != nil {
		t.Fatal(err)
	}
	return o, end
}

func TestListingLeavesCoveredPathsUntilTheOperationEnds(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "deleted", "one")
	edited := putText(t, s, sid, "edited", "one")
	deleted, endDeleted := addOperation(t, s, sid, "move", "deleted", "elsewhere")
	other, endOther := addOperation(t, s, sid, "move", "elsewhere", "edited")
	added, endAdded := addOperation(t, s, sid, "move", "added", "elsewhere")
	if err := os.Remove(filepath.Join(homeDir(s), "deleted")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"edited", "added"} {
		if err := os.WriteFile(filepath.Join(homeDir(s), name), []byte("outside"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if before, after := etagAfterListing(t, s, sid, ""); before != after {
		t.Fatal("ETag changed although every path was covered")
	}
	if _, err := row(ctx, s.DB, sid, "deleted"); err != nil {
		t.Fatalf("covered row removed: %v", err)
	}
	if e, err := row(ctx, s.DB, sid, "edited"); err != nil || e.Size != edited.Size {
		t.Fatalf("covered row changed: %+v, %v", e, err)
	}
	if _, err := row(ctx, s.DB, sid, "added"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("covered path indexed: %v", err)
	}
	endDeleted()
	endOther()
	endAdded()
	for _, o := range []operation{deleted, other, added} {
		if err := s.forgetOperation(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if before, after := etagAfterListing(t, s, sid, ""); before == after {
		t.Fatal("ETag unchanged although files changed")
	}
	if _, err := row(ctx, s.DB, sid, "deleted"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("deleted file still indexed: %v", err)
	}
	if e, err := row(ctx, s.DB, sid, "edited"); err != nil || e.Size != int64(len("outside")) {
		t.Fatalf("edit not indexed: %+v, %v", e, err)
	}
	if _, err := row(ctx, s.DB, sid, "added"); err != nil {
		t.Fatalf("new file not indexed: %v", err)
	}
}

func TestOperationDoesNotCoverLongerName(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "ab", "one")
	addOperation(t, s, sid, "move", "a", "c")
	if err := os.Remove(filepath.Join(homeDir(s), "ab")); err != nil {
		t.Fatal(err)
	}
	etagAfterListing(t, s, sid, "")
	if _, err := row(ctx, s.DB, sid, "ab"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("deleted file still indexed: %v", err)
	}
}

func TestJournalRowWithoutRunningOperationDoesNotCover(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "a", "one")
	o := operation{Kind: "move", FileID: 1, SrcSID: sid, SrcPath: "a", DstSID: sid, DstPath: "b"}
	if err := s.beginOperation(ctx, &o); err != nil { // the row alone, as a crash or a failed undo leaves it
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(homeDir(s), "a")); err != nil {
		t.Fatal(err)
	}
	etagAfterListing(t, s, sid, "")
	if _, err := row(ctx, s.DB, sid, "a"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("deleted file still indexed: %v", err)
	}
}

func TestRunningCopyCoversOnlyItsDestination(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "src", "one")
	addOperation(t, s, sid, "copy", "src", "dst")
	if err := os.Remove(filepath.Join(homeDir(s), "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir(s), "dst"), []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
	etagAfterListing(t, s, sid, "")
	if _, err := row(ctx, s.DB, sid, "src"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("source of the copy still indexed: %v", err)
	}
	if _, err := row(ctx, s.DB, sid, "dst"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("destination of the copy indexed: %v", err)
	}
}

// homeDir is the folder on disk behind the storage of lifecycleService.
func homeDir(s *Service) string { return filepath.Join(s.DataDir, "home/test") }
