package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/storage"
)

func lifecycleService(t *testing.T) (*Service, int64, int64) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, d, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	var sid, uid int64
	err = d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		sid, err = s.CreateHome(ctx, tx, "test")
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO users (username, home_storage_id, created_at) VALUES ('test', ?, 1) RETURNING id`, sid).Scan(&uid)
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, sid, uid
}

func putText(t *testing.T, s *Service, sid int64, p, text string) *Entry {
	t.Helper()
	e, _, err := s.Put(context.Background(), sid, p, strings.NewReader(text), int64(len(text)), 1700000000, "")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func readText(t *testing.T, s *Service, sid int64, p string) string {
	t.Helper()
	be, err := s.Backend(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	f, err := be.Open(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var errBackend = errors.New("backend failed")

type brokenTransfer struct{ storage.Backend }

func (b brokenTransfer) Copy(context.Context, string, string) error   { return errBackend }
func (b brokenTransfer) Rename(context.Context, string, string) error { return errBackend }
func (b brokenTransfer) Write(context.Context, string, io.Reader, int64, time.Time) (storage.Info, error) {
	return storage.Info{}, errBackend
}

func TestFailedTransferPreservesDestination(t *testing.T) {
	for _, method := range []string{"MOVE", "COPY"} {
		t.Run(method, func(t *testing.T) {
			s, sid, _ := lifecycleService(t)
			src := putText(t, s, sid, "source.txt", "source")
			putText(t, s, sid, "target.txt", "previous destination")
			be, err := s.Backend(context.Background(), sid)
			if err != nil {
				t.Fatal(err)
			}
			s.backends[sid] = brokenTransfer{be}
			op := s.Move
			if method == "COPY" {
				op = s.Copy
			}
			if _, _, err := op(context.Background(), src, "target.txt", true); !errors.Is(err, errBackend) {
				t.Fatalf("got %v, want backend failure", err)
			}
			if got := readText(t, s, sid, "target.txt"); got != "previous destination" {
				t.Fatalf("destination changed to %q", got)
			}
			if got := readText(t, s, sid, "source.txt"); got != "source" {
				t.Fatalf("source changed to %q", got)
			}
		})
	}
}

func TestVersionsRestoreAndFailedUpload(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	first := putText(t, s, sid, "note.txt", "first")
	second := putText(t, s, sid, "note.txt", "second")
	if first.ID != second.ID {
		t.Fatal("overwrite changed file ID")
	}
	versions, err := s.Versions(ctx, first.ID)
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions: %+v, %v", versions, err)
	}
	if got := readText(t, s, sid, versions[0].BlobPath); got != "first" {
		t.Fatalf("version has %q", got)
	}
	if _, _, err := s.Put(ctx, sid, "note.txt", strings.NewReader("short"), 99, 0, ""); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short upload: %v", err)
	}
	if got := readText(t, s, sid, "note.txt"); got != "second" {
		t.Fatalf("failed upload replaced original with %q", got)
	}
	unchanged, err := s.Versions(ctx, first.ID)
	if err != nil || len(unchanged) != 1 {
		t.Fatalf("failed upload left a redundant version: %+v, %v", unchanged, err)
	}
	restored, err := s.RestoreVersion(ctx, first.ID, versions[0].ID)
	if err != nil || restored.ID != first.ID {
		t.Fatalf("restore: %+v, %v", restored, err)
	}
	if got := readText(t, s, sid, "note.txt"); got != "first" {
		t.Fatalf("restored %q", got)
	}
	versions, err = s.Versions(ctx, first.ID)
	if err != nil || len(versions) != 2 || readText(t, s, sid, versions[0].BlobPath) != "second" {
		t.Fatalf("restore did not preserve replaced content: %+v, %v", versions, err)
	}
}

func TestTrashRestoresTreeIDsAndRejectsCollisions(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	dir, err := s.Mkdir(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	child := putText(t, s, sid, "docs/a.txt", "child")
	dir, err = s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	tomb, err := s.Trash(ctx, dir, uid, "mounted/docs")
	if err != nil {
		t.Fatal(err)
	}
	if tomb.RootFileID != dir.ID || tomb.ViewPath != "mounted/docs" {
		t.Fatalf("wrong trash identity: %+v", tomb)
	}
	if _, err := s.Get(ctx, sid, "docs"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("deleted tree is visible: %v", err)
	}
	if _, err := s.Get(ctx, sid, tomb.BlobPath); !errors.Is(err, ErrNotExist) {
		t.Fatalf("internal tree is accessible: %v", err)
	}
	root, err := s.Get(ctx, sid, "")
	if err != nil || root.Size != 0 {
		t.Fatalf("trash charged as live bytes: %+v, %v", root, err)
	}
	kids, err := s.Children(ctx, root)
	if err != nil || len(kids) != 0 {
		t.Fatalf("trash appeared in listing: %+v, %v", kids, err)
	}
	if items, err := s.TrashItems(ctx, uid+1); err != nil || len(items) != 0 {
		t.Fatalf("other owner sees trash: %+v, %v", items, err)
	}
	if _, err := s.RestoreTrash(ctx, uid+1, tomb.ID); !errors.Is(err, ErrNotExist) {
		t.Fatalf("other owner restored trash: %v", err)
	}
	putText(t, s, sid, "docs", "collision")
	if _, err := s.RestoreTrash(ctx, uid, tomb.ID); !errors.Is(err, ErrExist) {
		t.Fatalf("restore overwrote collision: %v", err)
	}
	collision, err := s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, collision); err != nil {
		t.Fatal(err)
	}
	restored, err := s.RestoreTrash(ctx, uid, tomb.ID)
	if err != nil || restored.ID != dir.ID {
		t.Fatalf("restored root: %+v, %v", restored, err)
	}
	gotChild, err := s.Get(ctx, sid, "docs/a.txt")
	if err != nil || gotChild.ID != child.ID || readText(t, s, sid, "docs/a.txt") != "child" {
		t.Fatalf("restored child: %+v, %v", gotChild, err)
	}
	items, err := s.TrashItems(ctx, uid)
	if err != nil || len(items) != 0 {
		t.Fatalf("restored item still in trash: %+v, %v", items, err)
	}
}

func TestCrossStorageMoveKeepsIDsAndCopyGetsNewIDs(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	var dstSID int64
	if err := s.DB.InTx(ctx, func(tx *db.Tx) error {
		var err error
		dstSID, err = s.CreateHome(ctx, tx, "other")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
		t.Fatal(err)
	}
	child := putText(t, s, sid, "docs/note.txt", "cross storage")
	source, err := s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	copied, created, err := s.CopyTo(ctx, source, dstSID, "copy", false)
	if err != nil || !created || copied.ID == source.ID {
		t.Fatalf("copy: %+v, %v, %v", copied, created, err)
	}
	if got := readText(t, s, dstSID, "copy/note.txt"); got != "cross storage" {
		t.Fatalf("copy contents %q", got)
	}
	moved, created, err := s.MoveTo(ctx, source, dstSID, "moved", false)
	if err != nil || !created || moved.ID != source.ID {
		t.Fatalf("move: %+v, %v, %v", moved, created, err)
	}
	got, err := s.Get(ctx, dstSID, "moved/note.txt")
	if err != nil || got.ID != child.ID {
		t.Fatalf("child ID changed: %+v, %v", got, err)
	}
	if _, err := s.Get(ctx, sid, "docs"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("source still present: %v", err)
	}
	root, err := s.Get(ctx, sid, "")
	if err != nil || root.Size != 0 {
		t.Fatalf("source size: %+v, %v", root, err)
	}
	root, err = s.Get(ctx, dstSID, "")
	if err != nil || root.Size != int64(2*len("cross storage")) {
		t.Fatalf("destination size: %+v, %v", root, err)
	}
}

// A move inside one storage renames: the child keeps its row and the journal is left empty.
func TestMoveInsideStorageRenames(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
		t.Fatal(err)
	}
	child := putText(t, s, sid, "docs/note.txt", "same storage")
	source, err := s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	moved, created, err := s.MoveTo(ctx, source, sid, "renamed", false)
	if err != nil || !created || moved.ID != source.ID {
		t.Fatalf("move: %+v, %v, %v", moved, created, err)
	}
	got, err := s.Get(ctx, sid, "renamed/note.txt")
	if err != nil || got.ID != child.ID {
		t.Fatalf("child ID changed: %+v, %v", got, err)
	}
	if got := readText(t, s, sid, "renamed/note.txt"); got != "same storage" {
		t.Fatalf("contents %q", got)
	}
	if _, err := s.Get(ctx, sid, "docs"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("source still present: %v", err)
	}
	var journal int
	if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM file_operations`).Scan(&journal); err != nil || journal != 0 {
		t.Fatalf("journal rows %d, %v", journal, err)
	}
}

// crossDisk is a backend whose rename fails as a rename across a mounted disk does.
type crossDisk struct{ storage.Backend }

func (c crossDisk) Rename(context.Context, string, string) error {
	return &os.LinkError{Op: "rename", Err: syscall.EXDEV}
}

// A rename that crosses a mounted disk reports errCrossDevice and leaves the item and journal untouched.
func TestRenameAcrossMountReportsCrossDevice(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
		t.Fatal(err)
	}
	putText(t, s, sid, "docs/note.txt", "x")
	src, err := s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.renameInStorage(ctx, crossDisk{be}, src, "moved", tree{}); !errors.Is(err, errCrossDevice) {
		t.Fatalf("got %v, want errCrossDevice", err)
	}
	if _, err := s.Get(ctx, sid, "docs/note.txt"); err != nil {
		t.Fatalf("source moved: %v", err)
	}
	var journal int
	if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM file_operations`).Scan(&journal); err != nil || journal != 0 {
		t.Fatalf("journal rows %d, %v", journal, err)
	}
}

// A folder that changes between the listing and the rename is put back, and nothing is recorded.
func TestRenameInStorageUndoesChangedTree(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
		t.Fatal(err)
	}
	putText(t, s, sid, "docs/note.txt", "before")
	src, err := s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	// The listing said the folder was empty, but it holds a file: the fingerprints differ.
	if _, _, err := s.renameInStorage(ctx, be, src, "renamed", tree{}); err == nil {
		t.Fatal("rename with a stale listing succeeded")
	}
	if _, err := s.Get(ctx, sid, "docs/note.txt"); err != nil {
		t.Fatalf("source was not put back: %v", err)
	}
	if _, err := s.Get(ctx, sid, "renamed"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("destination left behind: %v", err)
	}
}

func TestCopyStorageRootToAnotherStorage(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	var dstSID int64
	if err := s.DB.InTx(ctx, func(tx *db.Tx) error {
		var err error
		dstSID, err = s.CreateHome(ctx, tx, "other")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	putText(t, s, sid, "note.txt", "mounted")
	root, err := s.Get(ctx, sid, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CopyTo(ctx, root, dstSID, "copy", false); err != nil {
		t.Fatalf("copy root: %v", err)
	}
	if got := readText(t, s, dstSID, "copy/note.txt"); got != "mounted" {
		t.Fatalf("copy contents %q", got)
	}
	if _, err := s.Get(ctx, dstSID, "copy/.ncc"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("internal folder was copied: %v", err)
	}
	if _, _, err := s.CopyTo(ctx, root, sid, "inside", false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("copy into itself: %v", err)
	}
	if _, _, err := s.MoveTo(ctx, root, dstSID, "moved", false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("move root: %v", err)
	}
}

func TestTransferOverwritePreservesPreviousDestinationVersions(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "target", "oldest")
	putText(t, s, sid, "target", "previous")
	src := putText(t, s, sid, "source", "new")
	got, created, err := s.Move(ctx, src, "target", true)
	if err != nil || created || got.ID != src.ID {
		t.Fatalf("move: %+v, %t, %v", got, created, err)
	}
	versions, err := s.Versions(ctx, got.ID)
	if err != nil || len(versions) != 2 {
		t.Fatalf("versions: %+v, %v", versions, err)
	}
	if readText(t, s, versions[0].StorageID, versions[0].BlobPath) != "previous" ||
		readText(t, s, versions[1].StorageID, versions[1].BlobPath) != "oldest" {
		t.Fatalf("previous destination history was not retained: %+v", versions)
	}
}

func TestRecoveryCompletesInterruptedTrash(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	e := putText(t, s, sid, "recover.txt", "recover me")
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureDir(ctx, be, ".kaliumstorage/trash"); err != nil {
		t.Fatal(err)
	}
	tree, err := backendTree(ctx, be, e.Path)
	if err != nil {
		t.Fatal(err)
	}
	o := operation{Kind: "trash", FileID: e.ID, SrcSID: sid, SrcPath: e.Path, DstSID: sid,
		DstPath: ".kaliumstorage/trash/interrupted", ActorID: uid, Details: operationDetails{ViewPath: e.Path, Fingerprint: fingerprint(tree)}}
	if err := s.beginOperation(ctx, &o); err != nil {
		t.Fatal(err)
	}
	if err := be.Rename(ctx, e.Path, o.DstPath); err != nil {
		t.Fatal(err)
	}
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	items, err := s.TrashItems(ctx, uid)
	if err != nil || len(items) != 1 || items[0].RootFileID != e.ID {
		t.Fatalf("recovered trash: %+v, %v", items, err)
	}
	if _, err := s.RestoreTrash(ctx, uid, items[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, s, sid, "recover.txt"); got != "recover me" {
		t.Fatalf("recovered %q", got)
	}
	if err := s.Recover(ctx); err != nil {
		t.Fatalf("recovery is not idempotent: %v", err)
	}
}

func TestSweepStagingRemovesOnlyUnownedOldFolders(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{".kaliumstorage/tmp/orphan", ".kaliumstorage/tmp/live"} {
		if err := ensureDir(ctx, be, d); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := be.Write(ctx, ".kaliumstorage/tmp/orphan/new", strings.NewReader("x"), 1, time.Time{}); err != nil {
		t.Fatal(err)
	}
	o := operation{ID: "live", Kind: "copy", SrcSID: sid, SrcPath: "a", DstSID: sid, DstPath: "b"}
	if err := s.beginOperation(ctx, &o); err != nil {
		t.Fatal(err)
	}
	// A fresh folder is kept: it may be about to get its row.
	if err := s.SweepStaging(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := be.Stat(ctx, ".kaliumstorage/tmp/orphan"); err != nil {
		t.Fatalf("fresh orphan removed: %v", err)
	}
	// Any age counts as old here; the folder with a row must still survive.
	if err := s.SweepStaging(ctx, -time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := be.Stat(ctx, ".kaliumstorage/tmp/orphan"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("orphan staging folder kept: %v", err)
	}
	if _, err := be.Stat(ctx, ".kaliumstorage/tmp/live"); err != nil {
		t.Fatalf("staging folder with a row removed: %v", err)
	}
}

func TestPruneRemovesExpiredBytesAndMetadata(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	first := putText(t, s, sid, "history.txt", "old")
	putText(t, s, sid, "history.txt", "new")
	versions, err := s.Versions(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	e := putText(t, s, sid, "deleted.txt", "trash")
	tomb, err := s.Trash(ctx, e, uid, e.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE versions SET created_at = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE trash SET deleted_at = 1`); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{versions[0].BlobPath, tomb.BlobPath} {
		if _, err := be.Stat(ctx, p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expired %s still exists: %v", p, err)
		}
	}
	if versions, err := s.Versions(ctx, first.ID); err != nil || len(versions) != 0 {
		t.Fatalf("expired versions remain: %+v, %v", versions, err)
	}
	if items, err := s.TrashItems(ctx, uid); err != nil || len(items) != 0 {
		t.Fatalf("expired trash remains: %+v, %v", items, err)
	}
	if _, err := s.ByID(ctx, tomb.RootFileID); !errors.Is(err, ErrNotExist) {
		t.Fatalf("expired trash metadata remains: %v", err)
	}
	if got := readText(t, s, sid, "history.txt"); got != "new" {
		t.Fatalf("live bytes pruned: %q", got)
	}
}

func TestPruneBatchesAndSurvivesFailures(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	defer func(b, r int) { pruneBatch, pruneRounds = b, r }(pruneBatch, pruneRounds)
	e := putText(t, s, sid, "h.txt", "v0")
	for i := 1; i <= 5; i++ {
		putText(t, s, sid, "h.txt", fmt.Sprintf("v%d", i))
	}
	if _, err := s.DB.Exec(ctx, `UPDATE versions SET created_at = 1`); err != nil {
		t.Fatal(err)
	}
	left := func() int {
		v, err := s.Versions(ctx, e.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(v)
	}
	if left() != 5 {
		t.Fatalf("setup: %d versions", left())
	}
	pruneBatch, pruneRounds = 2, 2 // one call removes at most 4
	if err := s.Prune(ctx, time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	if left() != 1 {
		t.Fatalf("after one capped call %d versions remain, want 1", left())
	}
	if err := s.Prune(ctx, time.Hour, 0); err != nil || left() != 0 {
		t.Fatalf("next call: %v, %d remain", err, left())
	}

	// One item that fails must not stop the others.
	for i := 1; i <= 3; i++ {
		putText(t, s, sid, "h.txt", fmt.Sprintf("w%d", i))
	}
	if _, err := s.DB.Exec(ctx, `UPDATE versions SET created_at = 1`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	s.Lock = func(context.Context, int64) (func(), error) {
		calls++
		if calls == 1 {
			return nil, errors.New("storage unavailable")
		}
		return func() {}, nil
	}
	pruneBatch, pruneRounds = 500, 20
	if err := s.Prune(ctx, time.Hour, 0); err == nil {
		t.Fatal("failure not reported")
	}
	if left() != 1 {
		t.Fatalf("%d versions remain, want only the failed one", left())
	}
}

func TestPruneTrashBatchesAndStopsWhenBackendIsDown(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	defer func(b, r int) { pruneBatch, pruneRounds = b, r }(pruneBatch, pruneRounds)
	for i := 0; i < 6; i++ {
		e := putText(t, s, sid, fmt.Sprintf("t%d.txt", i), "x")
		if _, err := s.Trash(ctx, e, uid, e.Path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(ctx, `UPDATE trash SET deleted_at = 1`); err != nil {
		t.Fatal(err)
	}
	left := func() int {
		items, err := s.TrashItems(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		return len(items)
	}

	// Every removal fails: the walk stops after the first round and the error stays short.
	calls := 0
	s.Lock = func(context.Context, int64) (func(), error) { calls++; return nil, errors.New("backend down") }
	pruneBatch, pruneRounds = 4, 10
	err := s.Prune(ctx, 0, time.Hour)
	if err == nil || calls != 4 || !strings.Contains(err.Error(), "1 more failures") {
		t.Fatalf("calls=%d err=%v, want 4 calls and a counted error", calls, err)
	}
	if left() != 6 {
		t.Fatalf("%d trash items remain, want 6", left())
	}

	// Healthy again: rounds of 2, at most 2 rounds, so one call removes 4 and the next the rest.
	s.Lock = nil
	pruneBatch, pruneRounds = 2, 2
	if err := s.Prune(ctx, 0, time.Hour); err != nil || left() != 2 {
		t.Fatalf("after one capped call: err=%v, %d remain, want 2", err, left())
	}
	if err := s.Prune(ctx, 0, time.Hour); err != nil || left() != 0 {
		t.Fatalf("next call: err=%v, %d remain", err, left())
	}
}

func TestTransferReportsFileProgress(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
		t.Fatal(err)
	}
	putText(t, s, sid, "docs/a.txt", "12345")
	putText(t, s, sid, "docs/b.txt", "123")
	var files, bytes, totalFiles, totalBytes int64
	pctx := WithTransferProgress(ctx, func(n, b int64, total bool) {
		if total {
			totalFiles, totalBytes = totalFiles+n, totalBytes+b
		} else {
			files, bytes = files+n, bytes+b
		}
	})
	src, err := s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CopyTo(pctx, src, sid, "copy", false); err != nil {
		t.Fatal(err)
	}
	if totalFiles != 2 || totalBytes != 8 || files != 2 || bytes != 8 {
		t.Fatalf("progress: total %d/%d done %d/%d", totalFiles, totalBytes, files, bytes)
	}
}

func TestCancelledCopyLeavesNothingBehind(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
		t.Fatal(err)
	}
	putText(t, s, sid, "docs/a.txt", "1")
	putText(t, s, sid, "docs/b.txt", "2")
	cctx, cancel := context.WithCancel(ctx)
	pctx := WithTransferProgress(cctx, func(n, b int64, total bool) {
		if !total {
			cancel() // cancel after the first file
		}
	})
	src, _ := s.Get(ctx, sid, "docs")
	if _, _, err := s.CopyTo(pctx, src, sid, "copy", false); err == nil {
		t.Fatal("cancelled copy succeeded")
	}
	if _, err := s.Get(ctx, sid, "copy"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("partial copy visible: %v", err)
	}
	be, _ := s.Backend(ctx, sid)
	if left, _ := be.List(ctx, storage.Internal+"/tmp"); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
	var n int
	if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM file_operations`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("operation not forgotten: %d %v", n, err)
	}
}

func TestParallelCopyOfManySmallFiles(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	var dstSID int64
	if err := s.DB.InTx(ctx, func(tx *db.Tx) error {
		var err error
		dstSID, err = s.CreateHome(ctx, tx, "other")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"big", "big/sub"} {
		if _, err := s.Mkdir(ctx, sid, d); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 150; i++ {
		dir := []string{"big", "big/sub"}[i%2]
		putText(t, s, sid, fmt.Sprintf("%s/f%03d.txt", dir, i), fmt.Sprintf("content-%d", i))
	}
	src, _ := s.Get(ctx, sid, "big")
	for _, target := range []int64{sid, dstSID} { // same storage and across storages
		name := fmt.Sprintf("copy%d", target)
		if _, _, err := s.CopyTo(ctx, src, target, name, false); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 150; i++ {
			dir := []string{"big", "big/sub"}[i%2]
			rel := fmt.Sprintf("%s/f%03d.txt", strings.TrimPrefix(dir, "big"), i)
			if got := readText(t, s, target, name+strings.Replace(rel, "//", "/", 1)); got != fmt.Sprintf("content-%d", i) {
				t.Fatalf("file %d in %s: %q", i, name, got)
			}
		}
	}
}

func TestMain(m *testing.M) { dbtest.Main(m) }

// A missing bucket answers 404 to the listing too, which must not look like an empty folder.
func TestListingMissingBucketKeepsIndex(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	putText(t, s, sid, "a.raw", "one")
	e := putText(t, s, sid, "a.raw", "two")
	if _, err := s.DB.Exec(ctx, `INSERT INTO shares (owner_id, file_id, type, token, permissions, expires_at, target_name) VALUES (?, ?, 'link', 'x', 1, 0, 'a')`, uid, e.ID); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`<Error><Code>NoSuchBucket</Code></Error>`))
	}))
	defer srv.Close()
	bad, err := storage.Open("s3", `{"Endpoint":"`+strings.TrimPrefix(srv.URL, "http://")+`","Bucket":"photos","AccessKey":"a","SecretKey":"b","PathStyle":true,"Region":"us-east-1"}`, "")
	if err != nil {
		t.Fatal(err)
	}
	s.backends[sid] = bad
	root, err := s.Get(ctx, sid, "")
	if err != nil {
		t.Fatal(err)
	}
	if kids, err := s.Children(ctx, root); err == nil {
		t.Errorf("listing during the outage returned %d items and no error", len(kids))
	}
	for _, table := range []string{"versions", "shares"} {
		var n int
		if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("%s rows after the outage = %d, want 1", table, n)
		}
	}
}
