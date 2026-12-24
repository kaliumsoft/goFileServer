package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
	"time"

	"ncclone/internal/storage"
)

// s3Rename is not a local disk: like S3 it renames by copying everything and then deleting the source.
type s3Rename struct {
	storage.Backend
	stop   string // "copy", "delete" or "both" (deletes, and loses a copy): the next rename stops there
	after  func() // runs once, after a rename that did not stop
	goDown bool   // the storage stops answering when a rename stops
	down   bool
}

func (b *s3Rename) Rename(ctx context.Context, from, to string) error {
	if b.down {
		return errBackend
	}
	if err := b.Backend.Copy(ctx, from, to); err != nil {
		return err
	}
	stop := b.stop
	if b.after != nil {
		stop = ""
	}
	switch stop {
	case "copy":
		return b.fail(ctx, to+"/2.raw")
	case "delete":
		return errors.Join(storage.ErrSourceLeft, b.fail(ctx, from+"/1.raw"))
	case "both":
		return errors.Join(storage.ErrSourceLeft, b.Backend.Remove(ctx, to+"/3.raw"), b.fail(ctx, from+"/1.raw"))
	}
	err := b.Backend.Remove(ctx, from)
	if b.after != nil {
		b.after()
		b.after = nil
	}
	return err
}

func (b *s3Rename) fail(ctx context.Context, lost string) error {
	b.stop, b.down = "", b.goDown
	return errors.Join(errBackend, b.Backend.Remove(ctx, lost))
}

func (b *s3Rename) Stat(ctx context.Context, p string) (storage.Info, error) {
	if b.down {
		return storage.Info{}, errBackend
	}
	return b.Backend.Stat(ctx, p)
}

func (b *s3Rename) List(ctx context.Context, p string) ([]storage.Info, error) {
	if b.down {
		return nil, errBackend
	}
	return b.Backend.List(ctx, p)
}

func (b *s3Rename) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	if b.down {
		return nil, errBackend
	}
	return b.Backend.Open(ctx, p)
}

func (b *s3Rename) Remove(ctx context.Context, p string) error {
	if b.down {
		return errBackend
	}
	return b.Backend.Remove(ctx, p)
}

var photoFiles = map[string]string{"1.raw": "new1", "2.raw": "two", "3.raw": "three"}

type photoFixture struct {
	s   *Service
	sid int64
	be  *tiered
	src *Entry
	ids map[string]int64
}

// photos makes a folder of three files; 1.raw has an older version and a share.
func photos(t *testing.T) photoFixture {
	t.Helper()
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	_, err := s.Mkdir(ctx, sid, "Photos")
	mustDo(t, err)
	putText(t, s, sid, "Photos/1.raw", "old1")
	ids := map[string]int64{}
	for name, text := range photoFiles {
		ids[name] = putText(t, s, sid, "Photos/"+name, text).ID
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO shares (owner_id, file_id, type, token, permissions, target_name) VALUES (?, ?, 'link', 'tok', 1, '1.raw')`, uid, ids["1.raw"])
	mustDo(t, err)
	src, err := s.Get(ctx, sid, "Photos")
	mustDo(t, err)
	be, err := s.Backend(ctx, sid)
	mustDo(t, err)
	return photoFixture{s, sid, be.(*tiered), src, ids}
}

func (f photoFixture) s3() *s3Rename {
	b := &s3Rename{Backend: f.be.Backend}
	f.be.Backend = b
	return b
}

// journal writes the row a rename of Photos to Trip leaves when the server stops.
func (f photoFixture) journal(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	tr, err := backendTree(ctx, f.be, "Photos")
	mustDo(t, err)
	mustDo(t, f.s.beginOperation(ctx, &operation{Kind: "move", FileID: f.src.ID, SrcSID: f.sid, SrcPath: "Photos",
		DstSID: f.sid, DstPath: "Trip", Details: operationDetails{Phase: "rename", Fingerprint: fingerprint(tr)}}))
}

// check reads the folder back after a listing: bytes, IDs, the older version and the share.
func (f photoFixture) check(t *testing.T, dir string) {
	t.Helper()
	ctx := context.Background()
	_, err := f.s.Rescan(ctx, f.sid)
	mustDo(t, err)
	for name, want := range photoFiles {
		e, err := f.s.Get(ctx, f.sid, dir+"/"+name)
		if err != nil {
			t.Errorf("%s/%s: %v", dir, name, err)
			continue
		}
		if got := readText(t, f.s, f.sid, e.Path); got != want || e.ID != f.ids[name] {
			t.Errorf("%s is %q with ID %d, want %q with ID %d", e.Path, got, e.ID, want, f.ids[name])
		}
	}
	vs, err := f.s.Versions(ctx, f.ids["1.raw"])
	mustDo(t, err)
	if len(vs) != 1 || readText(t, f.s, vs[0].StorageID, vs[0].BlobPath) != "old1" {
		t.Errorf("versions of 1.raw: %+v", vs)
	}
	var shares int
	mustDo(t, f.s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM shares WHERE file_id = ?`, f.ids["1.raw"]).Scan(&shares))
	if shares != 1 {
		t.Errorf("%d shares of 1.raw", shares)
	}
}

func (f photoFixture) gone(t *testing.T, p string) {
	t.Helper()
	if _, err := f.be.Stat(context.Background(), p); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is still there: %v", p, err)
	}
}

func (f photoFixture) rows(t *testing.T, want int) {
	t.Helper()
	if n := pendingOperations(t, f.s); n != want {
		t.Errorf("%d journal rows, want %d", n, want)
	}
}

func TestRenameStopsInDeletePart(t *testing.T) {
	f := photos(t)
	f.s3().stop = "delete"
	moved, created, err := f.s.Move(context.Background(), f.src, "Trip", false)
	if err != nil || !created || moved.ID != f.src.ID {
		t.Fatalf("move: %+v, %v, %v", moved, created, err)
	}
	f.rows(t, 0)
	f.check(t, "Trip")
	f.gone(t, "Photos")
}

// The storage says everything was copied, but the check does not find it all.
func TestRenameStopsWithIncompleteCopy(t *testing.T) {
	f := photos(t)
	f.s3().stop = "both"
	if _, _, err := f.s.Move(context.Background(), f.src, "Trip", false); !errors.Is(err, errBackend) {
		t.Fatalf("move: %v", err)
	}
	f.rows(t, 1)
	if _, err := f.s.Get(context.Background(), f.sid, "Photos/1.raw"); err != nil {
		t.Errorf("the index moved: %v", err)
	}
}

func TestRenameStopsInCopyPart(t *testing.T) {
	f := photos(t)
	f.s3().stop = "copy"
	if _, _, err := f.s.Move(context.Background(), f.src, "Trip", false); !errors.Is(err, errBackend) {
		t.Fatalf("move: %v", err)
	}
	f.rows(t, 0)
	f.gone(t, "Trip")
	f.check(t, "Photos")
}

// The commit fails after the rename, and the undo stops after it has copied everything back.
func TestRenameUndoStopsInDeletePart(t *testing.T) {
	f := photos(t)
	b := f.s3()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.after = func() { b.stop = "delete" }
	f.s.backends[f.sid] = cancelOnRename{f.be, cancel} // outside the tier layer, so the rename itself succeeds
	if _, _, err := f.s.Move(ctx, f.src, "Trip", false); !errors.Is(err, errBackend) {
		t.Fatalf("move: %v", err)
	}
	f.rows(t, 0)
	f.gone(t, "Trip")
	f.check(t, "Photos")
}

func TestRecoverRenameStoppedInDeletePart(t *testing.T) {
	ctx := context.Background()
	f := photos(t)
	b := f.s3()
	f.journal(t)
	mustDo(t, b.Backend.Copy(ctx, "Photos", "Trip"))
	mustDo(t, b.Backend.Remove(ctx, "Photos/1.raw"))
	recoverAll(t, f.s)
	f.check(t, "Trip")
	f.gone(t, "Photos")
}

func TestRecoverRenameKeepsNewDataAtSource(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, file, text string
		mtime            time.Time
		kept             bool
	}{
		{"new file", "4.raw", "four", time.Unix(1700000000, 0), true},
		{"another size", "2.raw", "edited", time.Unix(1700000000, 0), true},
		{"same size, other content", "2.raw", "owt", time.Unix(1700000000, 0), true},
		{"same content, newer date", "2.raw", "two", time.Now().Add(time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := photos(t)
			b := f.s3()
			f.journal(t)
			mustDo(t, b.Backend.Copy(ctx, "Photos", "Trip"))
			mustDo(t, b.Backend.Remove(ctx, "Photos/1.raw"))
			_, err := b.Write(ctx, "Photos/"+tc.file, strings.NewReader(tc.text), int64(len(tc.text)), tc.mtime)
			mustDo(t, err)
			recoverAll(t, f.s)
			f.check(t, "Trip")
			if !tc.kept {
				f.gone(t, "Photos")
				return
			}
			left := map[string]string{"2.raw": "two", "3.raw": "three"}
			left[tc.file] = tc.text
			for name, want := range left {
				if got := readText(t, f.s, f.sid, "Photos/"+name); got != want {
					t.Errorf("Photos/%s is %q, want %q", name, got, want)
				}
			}
		})
	}
}

func TestRecoverRenameBothIncomplete(t *testing.T) {
	ctx := context.Background()
	f := photos(t)
	b := f.s3()
	f.journal(t)
	mustDo(t, b.Backend.Copy(ctx, "Photos", "Trip"))
	mustDo(t, b.Backend.Remove(ctx, "Photos/1.raw"))
	mustDo(t, b.Backend.Remove(ctx, "Trip/3.raw"))
	err := f.s.Recover(ctx)
	if err == nil || !strings.Contains(err.Error(), `"Photos"`) || !strings.Contains(err.Error(), `"Trip"`) {
		t.Errorf("recover: %v", err)
	}
	f.rows(t, 1)
	for _, p := range []string{"Photos/2.raw", "Photos/3.raw", "Trip/1.raw", "Trip/2.raw"} {
		if got := readText(t, f.s, f.sid, p); got != photoFiles[p[strings.Index(p, "/")+1:]] {
			t.Errorf("%s is %q", p, got)
		}
	}
}

func TestRenameStorageDownInDeletePart(t *testing.T) {
	ctx := context.Background()
	for _, first := range []string{"listing", "recover"} {
		t.Run(first+" first", func(t *testing.T) {
			f := photos(t)
			b := f.s3()
			b.stop, b.goDown = "delete", true
			moved, _, err := f.s.Move(ctx, f.src, "Trip", false)
			if err != nil || moved.ID != f.src.ID {
				t.Fatalf("move: %+v, %v", moved, err)
			}
			f.rows(t, 1)
			if err := f.s.Recover(ctx); !errors.Is(err, errBackend) {
				t.Errorf("recover while down: %v", err)
			}
			f.rows(t, 1)
			b.down = false
			if first == "recover" {
				recoverAll(t, f.s)
				f.check(t, "Trip")
				f.gone(t, "Photos")
				return
			}
			f.check(t, "Trip") // lists before any restart
			for _, name := range []string{"2.raw", "3.raw"} {
				e, err := f.s.Get(ctx, f.sid, "Photos/"+name)
				mustDo(t, err)
				if got := readText(t, f.s, f.sid, e.Path); got != photoFiles[name] || e.ID == f.ids[name] {
					t.Errorf("%s is %q with ID %d", e.Path, got, e.ID)
				}
			}
			recoverAll(t, f.s) // the listed rest is in use: it stays
			f.check(t, "Trip")
			if got := readText(t, f.s, f.sid, "Photos/2.raw"); got != "two" {
				t.Errorf("Photos/2.raw is %q", got)
			}
		})
	}
}

func TestRenameStorageDownInCopyPart(t *testing.T) {
	ctx := context.Background()
	for _, first := range []string{"listing", "recover"} {
		t.Run(first+" first", func(t *testing.T) {
			f := photos(t)
			b := f.s3()
			b.stop, b.goDown = "copy", true
			if _, _, err := f.s.Move(ctx, f.src, "Trip", false); !errors.Is(err, errBackend) {
				t.Fatalf("move: %v", err)
			}
			f.rows(t, 1)
			var details string
			if err := f.s.DB.QueryRow(ctx, `SELECT details FROM file_operations`).Scan(&details); err != nil || !strings.Contains(details, `"phase":"rename"`) {
				t.Errorf("details %q, %v", details, err)
			}
			if err := f.s.Recover(ctx); !errors.Is(err, errBackend) {
				t.Errorf("recover while down: %v", err)
			}
			f.rows(t, 1)
			b.down = false
			if first == "listing" {
				f.check(t, "Photos")
			}
			recoverAll(t, f.s)
			f.check(t, "Photos")
			if first == "recover" {
				f.gone(t, "Trip")
			}
		})
	}
}

// The tiered file has no bytes on the storage, so the copy there is complete only together with its row.
func TestRenameStopsInDeletePartWithTieredFile(t *testing.T) {
	ctx := context.Background()
	f := photos(t)
	moveToTier(t, f.s, f.sid, tierDest(t, f.s), "Photos/3.raw", "three")
	f.s3().stop = "delete"
	src, err := f.s.Get(ctx, f.sid, "Photos")
	mustDo(t, err)
	moved, _, err := f.s.Move(ctx, src, "Trip", false)
	if err != nil || moved.ID != f.src.ID {
		t.Fatalf("move: %+v, %v", moved, err)
	}
	f.rows(t, 0)
	f.check(t, "Trip") // reads 3.raw from the tier
	f.gone(t, "Photos")
	if n := tierRows(t, f.s); n != 1 {
		t.Errorf("%d tier rows, want 1", n)
	}
}

// On a local disk a rename is one step: with the source whole, what is at the destination is someone else's.
func TestRecoverLocalRenameKeepsForeignDestination(t *testing.T) {
	ctx := context.Background()
	f := photos(t)
	f.journal(t)
	mustDo(t, f.be.Mkdir(ctx, "Trip"))
	_, err := f.be.Write(ctx, "Trip/other.raw", strings.NewReader("theirs"), 6, time.Time{})
	mustDo(t, err)
	recoverAll(t, f.s)
	if _, err := f.be.Stat(ctx, "Trip/other.raw"); err != nil {
		t.Fatalf("foreign item removed: %v", err)
	}
	if got := readText(t, f.s, f.sid, "Trip/other.raw"); got != "theirs" {
		t.Errorf("foreign item is %q", got)
	}
	f.check(t, "Photos")
}

type tierRename struct {
	photoFixture
	uid  int64
	raw  storage.Backend // the bytes on disk, without the view of moved files
	o    operation
	item *TrashEntry // of a restore
	sub  bool
}

// tierCrash journals a trash, restore or move of Photos, where 3.raw was moved to a tier, and copies what an S3 rename
// copies: the bytes on disk only. With sub, a folder in Photos holds nothing but a tiered file.
func tierCrash(t *testing.T, kind string, sub bool) tierRename {
	t.Helper()
	ctx := context.Background()
	f := tierRename{photoFixture: photos(t), sub: sub}
	mustDo(t, f.s.DB.QueryRow(ctx, `SELECT id FROM users`).Scan(&f.uid))
	dst := tierDest(t, f.s)
	moveToTier(t, f.s, f.sid, dst, "Photos/3.raw", "three")
	if sub {
		_, err := f.s.Mkdir(ctx, f.sid, "Photos/sub")
		mustDo(t, err)
		moveToTier(t, f.s, f.sid, dst, "Photos/sub/4.raw", "four")
	}
	e, err := f.s.Get(ctx, f.sid, "Photos")
	mustDo(t, err)
	f.o = operation{ID: randHex(16), Kind: kind, FileID: e.ID, SrcSID: f.sid, SrcPath: "Photos", DstSID: f.sid, ActorID: f.uid}
	switch kind {
	case "move":
		f.o.DstPath, f.o.Details.Phase = "Trip", "rename"
	case "trash":
		f.o.DstPath, f.o.Details.Old = storage.Internal+"/trash/"+f.o.ID, e
	case "restore":
		f.item, err = f.s.Trash(ctx, e, f.uid, "Photos")
		mustDo(t, err)
		f.o.SrcPath, f.o.DstPath, f.o.Details.TrashID = f.item.BlobPath, "Photos", f.item.ID
	}
	f.raw = f.s3().Backend
	if sub { // S3 has no folder without a key
		mustDo(t, f.raw.Remove(ctx, f.o.SrcPath+"/sub"))
	}
	tr, err := backendTree(ctx, f.be, f.o.SrcPath)
	mustDo(t, err)
	f.o.Details.Fingerprint = fingerprint(tr)
	mustDo(t, ensureDir(ctx, f.raw, storage.Internal+"/trash"))
	mustDo(t, f.s.beginOperation(ctx, &f.o))
	mustDo(t, f.raw.Copy(ctx, f.o.SrcPath, f.o.DstPath))
	return f
}

func (f tierRename) files() map[string]string {
	out := map[string]string{"1.raw": "new1", "2.raw": "two", "3.raw": "three"}
	if f.sub {
		out["sub/4.raw"] = "four"
	}
	return out
}

func (f tierRename) readable(t *testing.T, dir string) {
	t.Helper()
	for name, want := range f.files() {
		if got := readText(t, f.s, f.sid, dir+"/"+name); got != want {
			t.Errorf("%s/%s is %q, want %q", dir, name, got, want)
		}
	}
}

func TestRecoverRenameWithTieredFile(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"trash", "restore", "move"} {
		for _, stopped := range []string{"delete", "copy"} {
			for _, sub := range []bool{false, true} {
				name := kind + " stopped in the " + stopped
				if sub {
					name += " with a tiered folder"
				}
				t.Run(name, func(t *testing.T) {
					f := tierCrash(t, kind, sub)
					done := stopped == "delete" // the operation is finished, not undone
					gone, at := f.o.DstPath, f.o.SrcPath
					if done {
						gone, at = at, gone
					}
					mustDo(t, f.raw.Remove(ctx, gone+"/1.raw"))
					recoverAll(t, f.s)
					f.gone(t, gone)
					f.readable(t, at)
					switch {
					case kind == "trash" && done, kind == "restore" && !done:
						items, err := f.s.TrashItems(ctx, f.uid)
						mustDo(t, err)
						if len(items) != 1 {
							t.Fatalf("trash: %+v", items)
						}
						_, err = f.s.RestoreTrash(ctx, f.uid, items[0].ID)
						mustDo(t, err)
						f.check(t, "Photos")
					case kind == "move" && done:
						f.check(t, "Trip")
					default:
						f.check(t, "Photos")
					}
				})
			}
		}
	}
}

func TestRecoverRenameWithTieredFileBothIncomplete(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"trash", "restore", "move"} {
		t.Run(kind, func(t *testing.T) {
			f := tierCrash(t, kind, false)
			mustDo(t, f.raw.Remove(ctx, f.o.SrcPath+"/1.raw"))
			mustDo(t, f.raw.Remove(ctx, f.o.DstPath+"/2.raw"))
			err := f.s.Recover(ctx)
			if err == nil || !strings.Contains(err.Error(), `"`+f.o.SrcPath+`"`) || !strings.Contains(err.Error(), `"`+f.o.DstPath+`"`) {
				t.Errorf("recover: %v", err)
			}
			f.rows(t, 1)
			for p, want := range map[string]string{f.o.SrcPath + "/2.raw": "two", f.o.SrcPath + "/3.raw": "three", f.o.DstPath + "/1.raw": "new1"} {
				if got := readText(t, f.s, f.sid, p); got != want {
					t.Errorf("%s is %q, want %q", p, got, want)
				}
			}
		})
	}
}
