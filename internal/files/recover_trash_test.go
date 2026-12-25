package files

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"ncclone/internal/storage"
)

func pendingOperations(t *testing.T, s *Service) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(context.Background(), `SELECT COUNT(*) FROM file_operations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func recoverAll(t *testing.T, s *Service) {
	t.Helper()
	if err := s.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := pendingOperations(t, s); n != 0 {
		t.Fatalf("%d operations left", n)
	}
}

// listRoot reads the storage root as a client would, which drops and adds index rows.
func listRoot(t *testing.T, s *Service, sid int64) map[string]*Entry {
	t.Helper()
	root, err := s.Get(context.Background(), sid, "")
	if err != nil {
		t.Fatal(err)
	}
	kids, err := s.Children(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*Entry{}
	for _, k := range kids {
		out[k.Name] = k
	}
	return out
}

// halfTrash moves e's bytes to the trash folder without recording it. The operation has no Old entry, like those
// written before it was added.
func halfTrash(t *testing.T, s *Service, e *Entry, uid int64) operation {
	t.Helper()
	ctx := context.Background()
	be, err := s.Backend(ctx, e.StorageID)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := backendTree(ctx, be, e.Path)
	if err != nil {
		t.Fatal(err)
	}
	o := operation{ID: randHex(16), Kind: "trash", FileID: e.ID, SrcSID: e.StorageID, SrcPath: e.Path, DstSID: e.StorageID,
		ActorID: uid, Details: operationDetails{ViewPath: e.Path, Fingerprint: fingerprint(tr)}}
	o.DstPath = ".ncc/trash/" + o.ID
	if err := errors.Join(ensureDir(ctx, be, ".ncc/trash"), s.beginOperation(ctx, &o), be.Rename(ctx, e.Path, o.DstPath)); err != nil {
		t.Fatal(err)
	}
	return o
}

// halfRestore moves a trash item's bytes back without recording it.
func halfRestore(t *testing.T, s *Service, item *TrashEntry) {
	t.Helper()
	ctx := context.Background()
	be, err := s.Backend(ctx, item.StorageID)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := backendTree(ctx, be, item.BlobPath)
	if err != nil {
		t.Fatal(err)
	}
	o := operation{Kind: "restore", FileID: item.RootFileID, SrcSID: item.StorageID, SrcPath: item.BlobPath, DstSID: item.StorageID,
		DstPath: item.OriginalPath, ActorID: item.OwnerID, Details: operationDetails{TrashID: item.ID, Fingerprint: fingerprint(tr)}}
	if err := errors.Join(s.beginOperation(ctx, &o), be.Rename(ctx, item.BlobPath, item.OriginalPath)); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverTrashAfterListing(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
		t.Fatal(err)
	}
	putText(t, s, sid, "docs/a.txt", "one")
	dir, err := s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	halfTrash(t, s, dir, uid)
	if _, err := s.DB.Exec(ctx, `UPDATE file_operations SET created_at = 1`); err != nil {
		t.Fatal(err)
	}
	if kids := listRoot(t, s, sid); len(kids) != 0 {
		t.Fatalf("listing: %v", kids)
	}
	recoverAll(t, s)
	if err := s.Prune(ctx, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	items, err := s.TrashItems(ctx, uid)
	if err != nil || len(items) != 1 || items[0].ViewPath != "docs" || !items[0].IsDir || items[0].Size != 3 {
		t.Fatalf("trash: %+v, %v", items, err)
	}
	if kids := listRoot(t, s, sid); len(kids) != 0 {
		t.Fatalf("trashed item is listed: %v", kids)
	}
	if _, err := s.RestoreTrash(ctx, uid, items[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, s, sid, "docs/a.txt"); got != "one" {
		t.Fatalf("restored %q", got)
	}
	if root, err := s.Get(ctx, sid, ""); err != nil || root.Size != 3 {
		t.Fatalf("root size: %+v, %v", root, err)
	}
}

func TestRecoverTrashKeepsNewerFile(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "old")
	o := halfTrash(t, s, e, uid)
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	listRoot(t, s, sid)
	putText(t, s, sid, "a.txt", "new")
	recoverAll(t, s)
	if a, b := readText(t, s, sid, "a.txt"), readText(t, s, sid, o.DstPath); a != "new" || b != "old" {
		t.Fatalf("a.txt %q, trash %q", a, b)
	}
	if _, err := be.Stat(ctx, o.DstPath); err != nil {
		t.Fatal(err)
	}
	if items, err := s.TrashItems(ctx, uid); err != nil || len(items) != 1 {
		t.Fatalf("trash: %+v, %v", items, err)
	}
}

// A file put at the old path outside ncclone: the index still shows the deleted item, unchanged.
func TestRecoverTrashKeepsOutsideFile(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "old")
	o := halfTrash(t, s, e, uid)
	o.Details.Old = e
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	_, werr := be.Write(ctx, "a.txt", strings.NewReader("outside"), 7, time.Time{})
	if err := errors.Join(werr, s.forgetOperation(ctx, o), s.beginOperation(ctx, &o)); err != nil {
		t.Fatal(err)
	}
	recoverAll(t, s)
	if a, b := readText(t, s, sid, "a.txt"), readText(t, s, sid, o.DstPath); a != "outside" || b != "old" {
		t.Fatalf("a.txt %q, trash %q", a, b)
	}
}

func TestRecoverContinuesAfterFailure(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	x := putText(t, s, sid, "x", "lost") // indexed, so its operation must be kept
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	gone := operation{ID: "gone", Kind: "trash", FileID: x.ID, SrcSID: sid, SrcPath: "x", DstSID: sid, DstPath: ".ncc/trash/gone", ActorID: uid}
	if err := errors.Join(be.Remove(ctx, "x"), s.beginOperation(ctx, &gone)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE file_operations SET created_at = 1`); err != nil {
		t.Fatal(err)
	}
	e := putText(t, s, sid, "a.txt", "one")
	halfTrash(t, s, e, uid)
	if err := s.Recover(ctx); err == nil {
		t.Fatal("lost operation not reported")
	}
	if items, err := s.TrashItems(ctx, uid); err != nil || len(items) != 1 || items[0].RootFileID != e.ID {
		t.Fatalf("trash: %+v, %v", items, err)
	}
	if n := pendingOperations(t, s); n != 1 {
		t.Fatalf("%d operations, want only the lost one", n)
	}
}

func TestRecoverRestoreAfterListing(t *testing.T) {
	ctx := context.Background()
	for name, edit := range map[string]bool{"unchanged": false, "edited": true} {
		t.Run(name, func(t *testing.T) {
			s, sid, uid := lifecycleService(t)
			putText(t, s, sid, "a.txt", "v1")
			e := putText(t, s, sid, "a.txt", "one")
			item, err := s.Trash(ctx, e, uid, "a.txt")
			if err != nil {
				t.Fatal(err)
			}
			halfRestore(t, s, item)
			listed := listRoot(t, s, sid)["a.txt"]
			if listed == nil || listed.ID == e.ID {
				t.Fatalf("listed: %+v", listed)
			}
			want, id, versions := "one", e.ID, 1
			if edit {
				putText(t, s, sid, "a.txt", "new")
				want, id, versions = "new", listed.ID, 2 // "one" and the older "v1"
			}
			recoverAll(t, s)
			got := listRoot(t, s, sid)["a.txt"]
			if got == nil || got.ID != id || readText(t, s, sid, "a.txt") != want {
				t.Fatalf("got %+v, want ID %d", got, id)
			}
			vs, err := s.Versions(ctx, id)
			if err != nil || len(vs) != versions {
				t.Fatalf("versions: %+v, %v", vs, err)
			}
			for _, v := range vs {
				readText(t, s, sid, v.BlobPath)
			}
			if items, err := s.TrashItems(ctx, uid); err != nil || len(items) != 0 {
				t.Fatalf("trash: %+v, %v", items, err)
			}
			if root, err := s.Get(ctx, sid, ""); err != nil || root.Size != 3 {
				t.Fatalf("root size: %+v, %v", root, err)
			}
		})
	}
}

func TestFailedTrashAndRestoreAreUndone(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "one")
	if _, err := s.Trash(ctx, e, uid+1000, "a.txt"); err == nil { // no such user: recording it fails
		t.Fatal("trash for a missing user succeeded")
	}
	if got := listRoot(t, s, sid)["a.txt"]; got == nil || got.ID != e.ID || readText(t, s, sid, "a.txt") != "one" {
		t.Fatalf("after the failed delete: %+v", got)
	}
	if n := pendingOperations(t, s); n != 0 {
		t.Fatalf("%d operations left", n)
	}

	item, err := s.Trash(ctx, e, uid, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	halfRestore(t, s, item)
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	o := operation{SrcPath: item.BlobPath, DstPath: "a.txt"}
	if err := s.DB.QueryRow(ctx, `SELECT id FROM file_operations`).Scan(&o.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.finishOrUndo(ctx, be, o, func(context.Context, operation) error { return errBackend }); !errors.Is(err, errBackend) {
		t.Fatalf("got %v", err)
	}
	if _, err := be.Stat(ctx, "a.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("restored file left: %v", err)
	}
	if got, err := s.RestoreTrash(ctx, uid, item.ID); err != nil || got.ID != e.ID {
		t.Fatalf("restore after the failed one: %+v, %v", got, err)
	}
}

// cancelOnRename ends the request as soon as the bytes have moved.
type cancelOnRename struct {
	storage.Backend
	cancel func()
}

func (b cancelOnRename) Rename(ctx context.Context, from, to string) error {
	err := b.Backend.Rename(ctx, from, to)
	b.cancel()
	return err
}

func TestTrashAndRestoreFinishAfterDisconnect(t *testing.T) {
	s, sid, uid := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "one")
	be, err := s.Backend(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.backends[sid] = cancelOnRename{be, cancel}
	item, err := s.Trash(ctx, e, uid, "a.txt")
	if err != nil || ctx.Err() == nil {
		t.Fatalf("trash: %v, context %v", err, ctx.Err())
	}
	ctx, cancel = context.WithCancel(context.Background())
	s.backends[sid] = cancelOnRename{be, cancel}
	if got, err := s.RestoreTrash(ctx, uid, item.ID); err != nil || got.ID != e.ID || ctx.Err() == nil {
		t.Fatalf("restore: %+v, %v, context %v", got, err, ctx.Err())
	}
}

// remote is a local folder that is not a *storage.Local: recovery must treat it like S3, where a rename is a copy and a delete.
type remote struct{ storage.Backend }

func TestRecoverUnfinishedRemoteRename(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name          string
		partial, edit bool
		live, trash   string
	}{
		{"source not deleted", false, false, "", "one"},
		{"copy halfway", true, false, "one", ""},
		{"source edited since", false, true, "new", "one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sid, uid := lifecycleService(t)
			e := putText(t, s, sid, "a.txt", "one")
			o := halfTrash(t, s, e, uid)
			be, err := s.Backend(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			if err := be.Copy(ctx, o.DstPath, "a.txt"); err != nil {
				t.Fatal(err)
			}
			o.Details.Old = e
			if tc.partial {
				if _, err := be.Write(ctx, o.DstPath, strings.NewReader("o"), 1, time.Time{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := errors.Join(s.forgetOperation(ctx, o), s.beginOperation(ctx, &o)); err != nil {
				t.Fatal(err)
			}
			if tc.edit {
				putText(t, s, sid, "a.txt", "new")
			}
			s.backends[sid] = remote{be}
			recoverAll(t, s)
			for p, want := range map[string]string{"a.txt": tc.live, o.DstPath: tc.trash} {
				if want == "" {
					if _, err := be.Stat(ctx, p); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("%s left: %v", p, err)
					}
				} else if got := readText(t, s, sid, p); got != want {
					t.Fatalf("%s is %q, want %q", p, got, want)
				}
			}
			items, err := s.TrashItems(ctx, uid)
			if err != nil || (len(items) == 1) != (tc.trash != "") {
				t.Fatalf("trash: %+v, %v", items, err)
			}
		})
	}
}

// failRename cannot rename. Like remote it is not a *storage.Local.
type failRename struct{ storage.Backend }

func (failRename) Rename(context.Context, string, string) error { return errBackend }

func TestFailedLocalTrashLeavesNoOperation(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder that refuses a rename")
	}
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "d"); err != nil {
		t.Fatal(err)
	}
	e := putText(t, s, sid, "d/a.txt", "one")
	dir := filepath.Join(s.DataDir, "home/test/d")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o750) })
	if _, err := s.Trash(ctx, e, uid, "d/a.txt"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("got %v", err)
	}
	if n := pendingOperations(t, s); n != 0 {
		t.Fatalf("%d operations left", n)
	}
	if got := readText(t, s, sid, "d/a.txt"); got != "one" {
		t.Fatalf("file is %q", got)
	}
}

func TestFailedLocalRestoreLeavesNoOperation(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "d"); err != nil {
		t.Fatal(err)
	}
	item, err := s.Trash(ctx, putText(t, s, sid, "d/a.txt", "one"), uid, "d/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.DataDir, "home/test/d")); err != nil { // the rename has no folder to go to
		t.Fatal(err)
	}
	if _, err := s.RestoreTrash(ctx, uid, item.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v", err)
	}
	if n := pendingOperations(t, s); n != 0 {
		t.Fatalf("%d operations left", n)
	}
	if got := readText(t, s, sid, item.BlobPath); got != "one" {
		t.Fatalf("trash holds %q", got)
	}
}

func TestFailedRemoteRenameKeepsOperation(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "one")
	item, err := s.Trash(ctx, putText(t, s, sid, "b.txt", "two"), uid, "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	s.backends[sid] = failRename{be}
	if _, err := s.Trash(ctx, e, uid, "a.txt"); !errors.Is(err, errBackend) {
		t.Fatalf("trash: %v", err)
	}
	if _, err := s.RestoreTrash(ctx, uid, item.ID); !errors.Is(err, errBackend) {
		t.Fatalf("restore: %v", err)
	}
	if n := pendingOperations(t, s); n != 2 {
		t.Fatalf("%d operations, want both", n)
	}
}

func TestForgetUnmovedKeepsOperationInDoubt(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	putText(t, s, sid, "a.txt", "one")
	putText(t, s, sid, "b.txt", "two")
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	for i, paths := range [][2]string{{"gone", "free"}, {"a.txt", "b.txt"}, {"a.txt", "b.txt/below"}} {
		o := operation{Kind: "trash", SrcSID: sid, SrcPath: paths[0], DstSID: sid, DstPath: paths[1], ActorID: uid}
		if err := s.beginOperation(ctx, &o); err != nil {
			t.Fatal(err)
		}
		if err := s.forgetUnmoved(ctx, be, o, errBackend); err != errBackend {
			t.Fatalf("%v: got %v", paths, err)
		}
		if n := pendingOperations(t, s); n != i+1 {
			t.Fatalf("%v: %d operations", paths, n)
		}
	}
}

// journal records an operation that never ran.
func journal(t *testing.T, s *Service, o operation) {
	t.Helper()
	if err := s.beginOperation(context.Background(), &o); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverOperationWithBothPathsMissing(t *testing.T) {
	ctx := context.Background()
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"trash", "restore"} {
		for _, tc := range []struct {
			name string
			// left changes what remains of the item after its bytes are gone and its index rows are dropped.
			indexed, noTrashDir bool
			left                func(t *testing.T, s *Service, o operation)
			forgotten           bool
		}{
			{name: "gone", forgotten: true},
			{name: "indexed", indexed: true},
			{name: "no trash folder", noTrashDir: true},
			{name: "file id in use elsewhere", left: func(t *testing.T, s *Service, o operation) {
				other := putText(t, s, o.SrcSID, "other.txt", "x")
				_, err := s.DB.Exec(ctx, `UPDATE filecache SET id = ? WHERE id = ?`, o.FileID, other.ID)
				must(t, err)
			}},
			{name: "another file at the path", left: func(t *testing.T, s *Service, o operation) {
				p := o.SrcPath
				if o.Kind == "restore" {
					p = o.DstPath
				}
				// An explicit ID: SQLite would reuse the deleted one, and then the file ID alone would keep the row.
				_, err := s.DB.Exec(ctx, `INSERT INTO filecache (id, storage_id, path, name, is_dir, size, mtime, storage_mtime, etag)
					VALUES (?, ?, ?, ?, FALSE, 1, 1, 1, 'x')`, o.FileID+1000, o.SrcSID, p, p)
				must(t, err)
			}},
		} {
			t.Run(kind+" "+tc.name, func(t *testing.T) {
				s, sid, uid := lifecycleService(t)
				e := putText(t, s, sid, "a.txt", "one")
				be, err := s.Backend(ctx, sid)
				must(t, err)
				must(t, ensureDir(ctx, be, ".ncc/trash"))
				o := operation{ID: randHex(16), Kind: kind, FileID: e.ID, SrcSID: sid, SrcPath: "a.txt", DstSID: sid, ActorID: uid}
				o.DstPath = ".ncc/trash/" + o.ID
				gone := "a.txt"
				var item *TrashEntry
				if kind == "restore" {
					item, err = s.Trash(ctx, e, uid, "a.txt")
					must(t, err)
					o.SrcPath, o.DstPath, o.Details.TrashID = item.BlobPath, item.OriginalPath, item.ID
					gone = item.BlobPath
				}
				journal(t, s, o)
				switch {
				case tc.indexed:
					must(t, be.Remove(ctx, gone))
				case kind == "restore":
					must(t, s.PurgeTrash(ctx, *item))
				default:
					must(t, be.Remove(ctx, gone))
					listRoot(t, s, sid)
				}
				if tc.noTrashDir {
					must(t, be.Remove(ctx, ".ncc/trash"))
				}
				if tc.left != nil {
					tc.left(t, s, o)
				}
				err = s.Recover(ctx)
				n := pendingOperations(t, s)
				if tc.forgotten {
					if err != nil || n != 0 {
						t.Fatalf("%d operations, %v", n, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "lost both paths") || n != 1 {
					t.Fatalf("%d operations, %v", n, err)
				}
			})
		}
	}
}

func TestForgetGoneKeepsOperationForTierRecord(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	e := moveToTier(t, s, sid, tierDest(t, s), "a.txt", "one")
	be, err := s.Backend(ctx, sid)
	mustDo(t, err)
	mustDo(t, ensureDir(ctx, be, ".ncc/trash"))
	// Only the tier row is left: no index row, and no bytes on the disk. Raw hides the row from the path checks.
	_, err = s.DB.Exec(ctx, `DELETE FROM filecache WHERE id = ?`, e.ID)
	mustDo(t, err)
	o := operation{Kind: "trash", FileID: e.ID, SrcSID: sid, SrcPath: "a.txt", DstSID: sid, DstPath: ".ncc/trash/x", ActorID: uid}
	mustDo(t, s.beginOperation(ctx, &o))
	lost := errors.New("lost")
	if err := s.forgetGone(ctx, Raw(be), o, lost); err != lost || pendingOperations(t, s) != 1 {
		t.Fatalf("%d operations, %v", pendingOperations(t, s), err)
	}
	// Seen through the tier view, the file is not missing.
	if _, err := be.Stat(ctx, "a.txt"); err != nil {
		t.Fatal(err)
	}
	// Tier rows under the trash folder must not make a disk without it look like the right one.
	_, err = s.DB.Exec(ctx, `UPDATE slm_tiered SET path = '.ncc/trash/y', dir = '.ncc/trash'`)
	mustDo(t, err)
	mustDo(t, Raw(be).Remove(ctx, ".ncc/trash"))
	if err := s.forgetGone(ctx, be, o, lost); err != lost || pendingOperations(t, s) != 1 {
		t.Fatalf("without a trash folder: %d operations, %v", pendingOperations(t, s), err)
	}
}
