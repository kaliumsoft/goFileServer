package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

// tierDest adds an SLM-only storage.
func tierDest(t *testing.T, s *Service) int64 {
	t.Helper()
	ctx := context.Background()
	var dst int64
	if err := s.DB.InTx(ctx, func(tx *db.Tx) (err error) {
		dst, err = s.CreateLocal(ctx, tx, "tier")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE storages SET slm_only = TRUE WHERE id = ?`, dst); err != nil {
		t.Fatal(err)
	}
	return dst
}

// recordTier stores a verified tier copy of e with its row, and leaves the source file on disk.
func recordTier(t *testing.T, s *Service, dst int64, e *Entry, key string) {
	t.Helper()
	ctx := context.Background()
	text := readText(t, s, e.StorageID, e.Path)
	b, err := s.Backend(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(ctx, key, strings.NewReader(text), int64(len(text)), time.Time{}); err != nil {
		t.Fatal(err)
	}
	var gen, copyID int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO slm_generations(size,sha256,created_at,state,source_storage_id,source_path,source_etag,source_file_id)
		VALUES (?,(SELECT sha256 FROM filecache WHERE id=?),0,'ready',?,?,?,?) RETURNING id`, e.Size, e.ID, e.StorageID, e.Path, e.ETag, e.ID).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow(ctx, `INSERT INTO slm_copies(generation_id,storage_id,object_key,object_version,role,state,verified_at)
		VALUES (?,?,?,'','tier','verified',1) RETURNING id`, gen, dst, key).Scan(&copyID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO slm_tiered(storage_id,path,dir,copy_id,size,mtime,released) VALUES (?,?,?,?,?,?,FALSE)`,
		e.StorageID, e.Path, parentOf(e.Path), copyID, e.Size, e.StorageMTime); err != nil {
		t.Fatal(err)
	}
}

func yes() (bool, error) { return true, nil }

func onDisk(s *Service, p string) bool {
	_, err := os.Lstat(filepath.Join(s.DataDir, "home/test", filepath.FromSlash(p)))
	return err == nil
}

// moveToTier puts a file and moves its bytes to the tier storage.
func moveToTier(t *testing.T, s *Service, sid, dst int64, p, text string) *Entry {
	t.Helper()
	e := putText(t, s, sid, p, text)
	recordTier(t, s, dst, e, "obj-"+strings.ReplaceAll(p, "/", "_"))
	if err := s.ReleaseTiered(context.Background(), sid, p, e.ETag, yes); err != nil {
		t.Fatal(err)
	}
	if onDisk(s, p) {
		t.Fatalf("%s is still on the source disk", p)
	}
	return e
}

func tierRows(t *testing.T, s *Service) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(context.Background(), `SELECT COUNT(*) FROM slm_tiered`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTieredFileLooksUnchanged(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	dst := tierDest(t, s)
	if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
		t.Fatal(err)
	}
	e := moveToTier(t, s, sid, dst, "docs/a.txt", "hello tier")
	root := listRoot(t, s, sid)["docs"]
	for range 2 {
		if _, err := s.Rescan(ctx, sid); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, sid, "docs/a.txt")
		if err != nil || *got != *e {
			t.Fatalf("entry %+v, want %+v, %v", got, e, err)
		}
		if now := listRoot(t, s, sid)["docs"]; now.ETag != root.ETag || now.Size != root.Size {
			t.Fatal("the folder changed")
		}
		f, err := s.Open(ctx, sid, "docs/a.txt")
		if err != nil {
			t.Fatal(err)
		}
		f.Seek(6, io.SeekStart)
		b, _ := io.ReadAll(f)
		f.Close()
		if string(b) != "tier" {
			t.Fatalf("range read %q", b)
		}
		s.Close() // a restart
	}
}

// A storage whose files were all moved opens again; a bare mount point is still refused.
func TestTieredOnlyStorageOpens(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	moveToTier(t, s, sid, tierDest(t, s), "a.txt", "one")
	s.Close()
	if _, err := s.Rescan(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, s, sid, "a.txt"); got != "one" {
		t.Fatalf("read %q", got)
	}
	s.Close()
	if err := os.RemoveAll(filepath.Join(s.DataDir, "home/test/.ncc")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Backend(ctx, sid); err == nil {
		t.Fatal("a bare mount point was accepted")
	}
}

func TestTierUnavailableIsNotMissing(t *testing.T) {
	ctx := context.Background()
	for name, breakIt := range map[string]func(*Service) error{
		"object gone": func(s *Service) error { return os.Remove(filepath.Join(s.DataDir, "tier/obj-a.txt")) },
		"truncated": func(s *Service) error {
			return os.WriteFile(filepath.Join(s.DataDir, "tier/obj-a.txt"), []byte("o"), 0o600)
		},
		"quarantined": func(s *Service) error {
			_, err := s.DB.Exec(ctx, `UPDATE slm_copies SET state='quarantined'`)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, sid, _ := lifecycleService(t)
			e := moveToTier(t, s, sid, tierDest(t, s), "a.txt", "one")
			if err := breakIt(s); err != nil {
				t.Fatal(err)
			}
			_, err := s.Open(ctx, sid, "a.txt")
			if !errors.Is(err, ErrTierUnavailable) || errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("open: %v", err)
			}
			if name == "quarantined" {
				var dst int64
				if err := s.DB.QueryRow(ctx, `SELECT storage_id FROM slm_copies WHERE role='tier'`).Scan(&dst); err != nil {
					t.Fatal(err)
				}
				if want := fmt.Sprintf(`the tier copy of "a.txt" on storage %d is quarantined`, dst); err.Error() != want {
					t.Fatalf("open: %q, want %q", err, want)
				}
			}
			if _, err := s.Rescan(ctx, sid); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ByID(ctx, e.ID); err != nil {
				t.Fatalf("the file is no longer listed: %v", err)
			}
		})
	}
}

func TestTieredOverwriteKeepsVersion(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	e := moveToTier(t, s, sid, tierDest(t, s), "a.txt", "old")
	putText(t, s, sid, "a.txt", "newer")
	if !onDisk(s, "a.txt") || readText(t, s, sid, "a.txt") != "newer" {
		t.Fatal("the new bytes are not on the source")
	}
	vs, err := s.Versions(ctx, e.ID)
	if err != nil || len(vs) != 1 {
		t.Fatalf("versions %v, %v", vs, err)
	}
	if _, err := s.RestoreVersion(ctx, e.ID, vs[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, s, sid, "a.txt"); got != "old" {
		t.Fatalf("restored %q", got)
	}
	vs, _ = s.Versions(ctx, e.ID)
	for _, v := range vs {
		if err := s.DeleteVersion(ctx, e.ID, v.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n := tierRows(t, s); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

func TestTieredFolderMovesEverywhere(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	dst := tierDest(t, s)
	for _, d := range []string{"döcs", "döcs/sub"} { // a non-ASCII name: rows are cut by characters, not bytes
		if _, err := s.Mkdir(ctx, sid, d); err != nil {
			t.Fatal(err)
		}
	}
	moveToTier(t, s, sid, dst, "döcs/a.txt", "one")
	moveToTier(t, s, sid, dst, "döcs/sub/b.txt", "two")
	putText(t, s, sid, "döcs/c.txt", "disk")
	check := func(sid int64, dir string) {
		t.Helper()
		if _, err := s.Rescan(ctx, sid); err != nil {
			t.Fatal(err)
		}
		for p, want := range map[string]string{"a.txt": "one", "sub/b.txt": "two", "c.txt": "disk"} {
			if got := readText(t, s, sid, dir+"/"+p); got != want {
				t.Fatalf("%s/%s = %q, want %q", dir, p, got, want)
			}
		}
		e, err := s.Get(ctx, sid, dir)
		if err != nil || e.Size != 10 {
			t.Fatalf("%s: %+v, %v", dir, e, err)
		}
	}
	get := func(p string) *Entry {
		t.Helper()
		e, err := s.Get(ctx, sid, p)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	id := get("döcs").ID
	if _, _, err := s.Move(ctx, get("döcs"), "möved", false); err != nil {
		t.Fatal(err)
	}
	check(sid, "möved")
	if _, _, err := s.Copy(ctx, get("möved"), "copy", false); err != nil {
		t.Fatal(err)
	}
	check(sid, "copy")
	if onDisk(s, "copy/a.txt") {
		t.Fatal("a copy inside the storage brought the bytes back")
	}
	item, err := s.Trash(ctx, get("möved"), uid, "möved")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreTrash(ctx, uid, item.ID); err != nil {
		t.Fatal(err)
	}
	check(sid, "möved")
	var other int64
	if err := s.DB.InTx(ctx, func(tx *db.Tx) (err error) { other, err = s.CreateLocal(ctx, tx, "other"); return err }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, other, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.MoveTo(ctx, get("möved"), other, "there", false); err != nil {
		t.Fatal(err)
	}
	check(other, "there")
	if e, err := s.ByID(ctx, id); err != nil || e.StorageID != other {
		t.Fatalf("identity lost: %+v, %v", e, err)
	}
	item, err = s.Trash(ctx, get("copy"), uid, "copy")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeTrash(ctx, *item); err != nil {
		t.Fatal(err)
	}
	if n := tierRows(t, s); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

func TestTieredReplacedByMove(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	dst := tierDest(t, s)
	a := moveToTier(t, s, sid, dst, "a.txt", "aaa")
	moveToTier(t, s, sid, dst, "b.txt", "bbbb")
	e, _, err := s.Move(ctx, a, "b.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if got := readText(t, s, sid, "b.txt"); got != "aaa" {
		t.Fatalf("read %q", got)
	}
	vs, err := s.Versions(ctx, e.ID)
	if err != nil || len(vs) != 1 || readText(t, s, sid, vs[0].BlobPath) != "bbbb" {
		t.Fatalf("versions %v, %v", vs, err)
	}
	// A moved file replaced by one on disk, and the other way round.
	disk := putText(t, s, sid, "disk.txt", "disk")
	if _, _, err := s.Move(ctx, disk, "b.txt", true); err != nil || readText(t, s, sid, "b.txt") != "disk" {
		t.Fatalf("replace with a file on disk: %v", err)
	}
	c := moveToTier(t, s, sid, dst, "c.txt", "cc")
	if _, _, err := s.Copy(ctx, c, "b.txt", true); err != nil || readText(t, s, sid, "b.txt") != "cc" {
		t.Fatalf("replace with a moved file: %v", err)
	}
}

func TestFileOnDiskWinsOverTier(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	moveToTier(t, s, sid, tierDest(t, s), "a.txt", "one")
	if err := os.WriteFile(filepath.Join(s.DataDir, "home/test/a.txt"), []byte("dropped in"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rescan(ctx, sid); err != nil {
		t.Fatal(err)
	}
	e, err := s.Get(ctx, sid, "a.txt")
	if err != nil || e.Size != 10 || readText(t, s, sid, "a.txt") != "dropped in" {
		t.Fatalf("%+v, %v", e, err)
	}
	if tierRows(t, s) != 0 {
		t.Fatal("the replaced content is still referenced")
	}
}

// A folder deleted on disk behind the server's back keeps its moved files, also inside a copy of its parent.
func TestTieredFolderGoneFromDisk(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	for _, d := range []string{"top", "top/in"} {
		if _, err := s.Mkdir(ctx, sid, d); err != nil {
			t.Fatal(err)
		}
	}
	moveToTier(t, s, sid, tierDest(t, s), "top/in/a.txt", "one")
	if err := os.RemoveAll(filepath.Join(s.DataDir, "home/test/top/in")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rescan(ctx, sid); err != nil {
		t.Fatal(err)
	}
	top, err := s.Get(ctx, sid, "top")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Copy(ctx, top, "copy", false); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, s, sid, "copy/in/a.txt"); got != "one" {
		t.Fatalf("read %q", got)
	}
	putText(t, s, sid, "top/in/new.txt", "x") // its folder is created again
}

func TestReleaseKeepsWhatChanged(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	dst := tierDest(t, s)
	no := func() (bool, error) { return false, nil }

	e := putText(t, s, sid, "a.txt", "one")
	recordTier(t, s, dst, e, "a")
	if err := s.ReleaseTiered(ctx, sid, "a.txt", e.ETag, no); err != nil || !onDisk(s, "a.txt") {
		t.Fatalf("released although not allowed: %v", err)
	}
	if err := os.Remove(filepath.Join(s.DataDir, "tier/a")); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseTiered(ctx, sid, "a.txt", e.ETag, yes); err == nil || !onDisk(s, "a.txt") {
		t.Fatalf("released without its tier object: %v", err)
	}
	// Changed on disk, unseen by the index: same size, other time.
	if err := os.Chtimes(filepath.Join(s.DataDir, "home/test/a.txt"), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseTiered(ctx, sid, "a.txt", e.ETag, yes); err != nil || !onDisk(s, "a.txt") || tierRows(t, s) != 0 {
		t.Fatalf("a changed file was released: %v", err)
	}
	b := putText(t, s, sid, "b.txt", "two")
	recordTier(t, s, dst, b, "b")
	if err := s.ReleaseTiered(ctx, sid, "b.txt", "other", yes); err != nil || !onDisk(s, "b.txt") {
		t.Fatalf("another version was released: %v", err)
	}
}

// Each crash point around a recorded tier copy leaves the file readable, and the next pass finishes the move.
func TestReleaseAfterCrash(t *testing.T) {
	ctx := context.Background()
	for name, removed := range map[string]bool{"before the delete": false, "after the delete": true} {
		t.Run(name, func(t *testing.T) {
			s, sid, _ := lifecycleService(t)
			e := putText(t, s, sid, "a.txt", "one")
			recordTier(t, s, tierDest(t, s), e, "a")
			if removed {
				if err := os.Remove(filepath.Join(s.DataDir, "home/test/a.txt")); err != nil {
					t.Fatal(err)
				}
			}
			s.Close()
			if _, err := s.Rescan(ctx, sid); err != nil || readText(t, s, sid, "a.txt") != "one" {
				t.Fatalf("after restart: %v", err)
			}
			if removed { // copied before the pass could record the delete
				if _, _, err := s.Copy(ctx, e, "b.txt", false); err != nil || readText(t, s, sid, "b.txt") != "one" {
					t.Fatalf("copy: %v", err)
				}
			}
			if err := s.ReleaseTiered(ctx, sid, "a.txt", e.ETag, yes); err != nil {
				t.Fatal(err)
			}
			var released bool
			if err := s.DB.QueryRow(ctx, `SELECT released FROM slm_tiered WHERE path='a.txt'`).Scan(&released); err != nil || !released || onDisk(s, "a.txt") {
				t.Fatalf("not released: %v", err)
			}
			if readText(t, s, sid, "a.txt") != "one" {
				t.Fatal("content lost")
			}
		})
	}
}

// A crash between the folder rename on disk and its rows, for each journaled operation.
func TestRecoverMovesTierRows(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"move", "trash", "restore"} {
		t.Run(kind, func(t *testing.T) {
			s, sid, uid := lifecycleService(t)
			if _, err := s.Mkdir(ctx, sid, "docs"); err != nil {
				t.Fatal(err)
			}
			moveToTier(t, s, sid, tierDest(t, s), "docs/a.txt", "one")
			putText(t, s, sid, "docs/b.txt", "two")
			e, err := s.Get(ctx, sid, "docs")
			if err != nil {
				t.Fatal(err)
			}
			be, err := s.Backend(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			from := "docs"
			o := operation{ID: randHex(16), Kind: kind, FileID: e.ID, SrcSID: sid, DstSID: sid, ActorID: uid, DstPath: "new"}
			switch kind {
			case "trash":
				if err := ensureDir(ctx, be, storage.Internal+"/trash"); err != nil {
					t.Fatal(err)
				}
				o.DstPath, o.Details.Old = storage.Internal+"/trash/"+o.ID, e
			case "restore":
				item, err := s.Trash(ctx, e, uid, "docs")
				if err != nil {
					t.Fatal(err)
				}
				from, o.DstPath, o.Details.TrashID = item.BlobPath, "docs", item.ID
			}
			o.SrcPath = from
			tr, err := backendTree(ctx, be, from)
			if err != nil {
				t.Fatal(err)
			}
			o.Details.Fingerprint = fingerprint(tr)
			if err := s.beginOperation(ctx, &o); err != nil {
				t.Fatal(err)
			}
			if err := Raw(be).Rename(ctx, from, o.DstPath); err != nil { // the rows stay behind
				t.Fatal(err)
			}
			s.Close()
			recoverAll(t, s)
			if got := readText(t, s, sid, o.DstPath+"/a.txt"); got != "one" {
				t.Fatalf("read %q", got)
			}
			got, err := s.ByID(ctx, e.ID)
			if err != nil || got.Path != o.DstPath || got.Size != 6 {
				t.Fatalf("%+v, %v", got, err)
			}
		})
	}
}

// hooked runs something else right after a rename or a listing.
type hooked struct {
	storage.Backend
	renamed func()
	listed  func(dir string)
}

func (b hooked) Rename(ctx context.Context, from, to string) error {
	err := b.Backend.Rename(ctx, from, to)
	b.renamed()
	return err
}

func (b hooked) List(ctx context.Context, dir string) ([]storage.Info, error) {
	out, err := b.Backend.List(ctx, dir)
	b.listed(dir)
	return out, err
}

const staged = ".ncc/tmp/tier-1/new"

// stageCopy writes the copy that will replace the only moved file, with another time, as on S3.
func stageCopy(t *testing.T, s *Service, raw storage.Backend) (copyID int64) {
	t.Helper()
	ctx := context.Background()
	if err := raw.Mkdir(ctx, ".ncc/tmp/tier-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Write(ctx, staged, strings.NewReader("hello tier"), 10, time.Unix(99, 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow(ctx, `SELECT copy_id FROM slm_tiered`).Scan(&copyID); err != nil {
		t.Fatal(err)
	}
	return copyID
}

func TestRestoreTiered(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		before  func(t *testing.T, s *Service, sid int64)
		done    bool
		fails   bool
		content string // "" for a file that is still on the tier
	}{
		"moved file":              {func(*testing.T, *Service, int64) {}, true, false, "hello tier"},
		"file written meanwhile":  {func(t *testing.T, s *Service, sid int64) { putText(t, s, sid, "a.txt", "newer") }, false, false, "newer"},
		"file dropped on disk":    {func(t *testing.T, s *Service, _ int64) { write(t, s, "a.txt", "dropped") }, false, false, "dropped"},
		"folder made on the disk": {func(t *testing.T, s *Service, _ int64) { write(t, s, "a.txt/b.txt", "inside") }, false, true, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s, sid, _ := lifecycleService(t)
			e := moveToTier(t, s, sid, tierDest(t, s), "a.txt", "hello tier")
			be, err := s.Backend(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			raw := Raw(be)
			copyID := stageCopy(t, s, raw)
			c.before(t, s, sid)
			be.(*tiered).Backend = hooked{raw, func() {
				if _, err := s.Rescan(ctx, sid); err != nil { // before the new time is recorded
					t.Error(err)
				}
			}, func(string) {}}
			done, err := s.RestoreTiered(ctx, sid, "a.txt", copyID, staged)
			if done != c.done || (err != nil) != c.fails {
				t.Fatalf("done %v, %v", done, err)
			}
			var rows int
			if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM slm_tiered WHERE path = 'a.txt'`).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if c.fails {
				if rows != 1 {
					t.Fatal("the entry of the hidden file is lost")
				}
				return
			}
			if got := readText(t, s, sid, "a.txt"); rows != 0 || got != c.content {
				t.Fatalf("%d entries left, content %q", rows, got)
			}
			if _, err := s.Rescan(ctx, sid); err != nil {
				t.Fatal(err)
			}
			if got, err := s.Get(ctx, sid, "a.txt"); err != nil || c.done && (got.ETag != e.ETag || got.MTime != e.MTime || got.StorageMTime != 99) {
				t.Fatalf("entry %+v, want the ETag and date of %+v: %v", got, e, err)
			}
		})
	}
}

// A listing that saw the new time before it was recorded, and ends after that, finds nothing to change.
func TestRestoreTieredDuringListing(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	e := moveToTier(t, s, sid, tierDest(t, s), "a.txt", "hello tier")
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	raw := Raw(be)
	copyID := stageCopy(t, s, raw)
	write(t, s, "new/b.txt", "b") // a new folder is read after the index and before the changes are recorded
	inside, recorded, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	be.(*tiered).Backend = hooked{raw, func() {
		go func() {
			_, err := s.Rescan(ctx, sid)
			ended <- err
		}()
		<-inside
	}, func(dir string) {
		if dir != "new" {
			return
		}
		select {
		case <-inside:
		default:
			close(inside)
		}
		<-recorded
	}}
	if done, err := s.RestoreTiered(ctx, sid, "a.txt", copyID, staged); err != nil || !done {
		t.Fatalf("done %v, %v", done, err)
	}
	close(recorded)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, sid, "a.txt"); err != nil || got.ETag != e.ETag || got.MTime != e.MTime {
		t.Fatalf("entry %+v, want the ETag and date of %+v: %v", got, e, err)
	}
}

// write puts a file on the source disk behind the server's back.
func write(t *testing.T, s *Service, p, text string) {
	t.Helper()
	full := filepath.Join(s.DataDir, "home/test", filepath.FromSlash(p))
	if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o750), os.WriteFile(full, []byte(text), 0o640)); err != nil {
		t.Fatal(err)
	}
}
