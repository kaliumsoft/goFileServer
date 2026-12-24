package files

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

// notLocal makes recovery treat a local disk like S3, where a folder rename is a copy and then a delete.
type notLocal struct{ storage.Backend }

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A crash at each step where an overwritten folder is on its way to the backup, or back.
func TestRecoverOverwrittenFolderKeepsTierRows(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"copy", "move"} {
		for _, step := range []string{"backup", "replaced", "rollback", "rolled back"} {
			t.Run(kind+" "+step, func(t *testing.T) {
				s, sid, _ := lifecycleService(t)
				dst := tierDest(t, s)
				for _, d := range []string{"docs", "src"} {
					_, err := s.Mkdir(ctx, sid, d)
					mustDo(t, err)
				}
				moveToTier(t, s, sid, dst, "docs/a.txt", "one")
				putText(t, s, sid, "docs/b.txt", "two")
				moveToTier(t, s, sid, dst, "src/x.txt", "xxx")
				putText(t, s, sid, "src/y.txt", "yyy")
				src, err := s.Get(ctx, sid, "src")
				mustDo(t, err)
				old, err := s.Get(ctx, sid, "docs")
				mustDo(t, err)
				be, err := s.Backend(ctx, sid)
				mustDo(t, err)
				tr, err := backendTree(ctx, be, "src")
				mustDo(t, err)
				o := operation{ID: randHex(16), Kind: kind, FileID: src.ID, SrcSID: sid, SrcPath: "src", DstSID: sid, DstPath: "docs",
					Details: operationDetails{Old: old, Fingerprint: fingerprint(tr)}}
				o.Details.BackupPath = storage.Internal + "/tmp/" + o.ID + "/old"
				mustDo(t, ensureDir(ctx, be, parentOf(o.stage())))
				mustDo(t, s.beginOperation(ctx, &o))
				mustDo(t, be.Copy(ctx, "src", o.stage()))
				raw := Raw(be)
				if step == "backup" {
					mustDo(t, raw.Rename(ctx, "docs", o.Details.BackupPath)) // the rows stay behind
				} else {
					mustDo(t, be.Rename(ctx, "docs", o.Details.BackupPath))
					mustDo(t, be.Rename(ctx, o.stage(), "docs"))
				}
				if strings.HasPrefix(step, "roll") {
					mustDo(t, be.Remove(ctx, "docs"))
					mustDo(t, s.DB.InTx(ctx, func(tx *db.Tx) error { return operationPhase(ctx, tx, &o, "restoring") }))
				}
				if step == "rolled back" {
					mustDo(t, raw.Rename(ctx, o.Details.BackupPath, "docs")) // the rows stay behind
				}
				s.Close()
				recoverAll(t, s)
				for p, want := range map[string]string{"docs/a.txt": "one", "docs/b.txt": "two", "src/x.txt": "xxx", "src/y.txt": "yyy"} {
					if got := readText(t, s, sid, p); got != want {
						t.Errorf("%s = %q, want %q", p, got, want)
					}
				}
				if n := tierRows(t, s); n != 2 {
					t.Errorf("%d tier rows, want 2", n)
				}
			})
		}
	}
}

// A failed rename is undone; the crash comes between the bytes and the rows of the undo.
func TestRecoverUndoneRenameKeepsTierRows(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	_, err := s.Mkdir(ctx, sid, "docs")
	mustDo(t, err)
	moveToTier(t, s, sid, tierDest(t, s), "docs/a.txt", "one")
	putText(t, s, sid, "docs/b.txt", "two")
	e, err := s.Get(ctx, sid, "docs")
	mustDo(t, err)
	be, err := s.Backend(ctx, sid)
	mustDo(t, err)
	o := operation{Kind: "move", FileID: e.ID, SrcSID: sid, SrcPath: "docs", DstSID: sid, DstPath: "new", Details: operationDetails{Fingerprint: "changed"}}
	mustDo(t, s.beginOperation(ctx, &o))
	mustDo(t, be.Rename(ctx, "docs", "new"))
	mustDo(t, Raw(be).Rename(ctx, "new", "docs"))
	s.Close()
	recoverAll(t, s)
	if readText(t, s, sid, "docs/a.txt") != "one" || readText(t, s, sid, "docs/b.txt") != "two" {
		t.Fatal("content changed")
	}
}

// On S3 a folder with moved files goes to the trash, or comes back, by copy and delete. The server stops during either.
func TestRecoverHalfDoneS3RenameWithTier(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"trash", "restore"} {
		for _, stopped := range []string{"copy", "delete"} {
			t.Run(kind+" stopped in the "+stopped, func(t *testing.T) {
				s, sid, uid := lifecycleService(t)
				_, err := s.Mkdir(ctx, sid, "docs")
				mustDo(t, err)
				moveToTier(t, s, sid, tierDest(t, s), "docs/a.txt", "one")
				putText(t, s, sid, "docs/b.txt", "two")
				putText(t, s, sid, "docs/c.txt", "three")
				e, err := s.Get(ctx, sid, "docs")
				mustDo(t, err)
				o := operation{ID: randHex(16), Kind: kind, FileID: e.ID, SrcSID: sid, SrcPath: "docs", DstSID: sid, ActorID: uid, Details: operationDetails{Old: e}}
				o.DstPath = storage.Internal + "/trash/" + o.ID
				if kind == "restore" {
					item, err := s.Trash(ctx, e, uid, "docs")
					mustDo(t, err)
					o.SrcPath, o.DstPath, o.Details = item.BlobPath, "docs", operationDetails{TrashID: item.ID}
				}
				be, err := s.Backend(ctx, sid)
				mustDo(t, err)
				tb := be.(*tiered)
				tb.Backend = notLocal{tb.Backend}
				tr, err := backendTree(ctx, be, o.SrcPath)
				mustDo(t, err)
				o.Details.Fingerprint = fingerprint(tr)
				mustDo(t, ensureDir(ctx, be, storage.Internal+"/trash"))
				mustDo(t, s.beginOperation(ctx, &o))
				mustDo(t, copyBetween(ctx, tb.Backend, o.SrcPath, tb.Backend, o.DstPath)) // S3 copies no bytes of a moved file
				half, at := o.DstPath, o.SrcPath
				if stopped == "delete" {
					half, at = at, half
				}
				mustDo(t, tb.Backend.Remove(ctx, half+"/b.txt"))
				recoverAll(t, s)
				for n, want := range map[string]string{"a.txt": "one", "b.txt": "two", "c.txt": "three"} {
					if got := readText(t, s, sid, at+"/"+n); got != want {
						t.Errorf("%s = %q, want %q", n, got, want)
					}
				}
				if _, err := be.Stat(ctx, half); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s is still there: %v", half, err)
				}
			})
		}
	}
}

// Another program writes a file at the path of a moved one and deletes it before the watcher looks.
func TestRefreshKeepsMovedFile(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	e := moveToTier(t, s, sid, tierDest(t, s), "a.txt", "one")
	mustDo(t, s.RefreshLocal(ctx, Change{StorageID: sid, Path: "a.txt"}, true))
	got, err := s.Get(ctx, sid, "a.txt")
	if err != nil || got.ETag != e.ETag || readText(t, s, sid, "a.txt") != "one" {
		t.Fatalf("%+v, %v", got, err)
	}
}

// Another program saves the file while the release checks the tier.
func TestReleaseKeepsLateEdit(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "one")
	recordTier(t, s, tierDest(t, s), e, "a")
	err := s.ReleaseTiered(ctx, sid, "a.txt", e.ETag, func() (bool, error) {
		return true, os.WriteFile(filepath.Join(s.DataDir, "home/test/a.txt"), []byte("new"), 0o600)
	})
	if err != nil || !onDisk(s, "a.txt") || readText(t, s, sid, "a.txt") != "new" {
		t.Fatalf("the late edit was deleted: %v", err)
	}
}
