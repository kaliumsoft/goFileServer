package files

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

// opens counts the files opened for reading.
type opens struct {
	storage.Backend
	n *atomic.Int64
}

func (b opens) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	b.n.Add(1)
	return b.Backend.Open(ctx, p)
}

// cancelOnRead lets the first open (the copy) pass, cancels the request while a later one (the check) is read,
// and counts the reads of those later opens.
type cancelOnRead struct {
	storage.Backend
	cancel       context.CancelFunc
	opens, reads *atomic.Int64
}

type cancelFile struct {
	io.ReadSeekCloser
	b cancelOnRead
}

func (b cancelOnRead) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	f, err := b.Backend.Open(ctx, p)
	if err != nil || b.opens.Add(1) == 1 {
		return f, err
	}
	return cancelFile{f, b}, nil
}

func (f cancelFile) Read(p []byte) (int, error) {
	f.b.reads.Add(1)
	f.b.cancel()
	return f.ReadSeekCloser.Read(p)
}

// mountedAt fails the rename of one path as a rename across a mounted disk does.
type mountedAt struct {
	storage.Backend
	path string
}

func (b mountedAt) Rename(ctx context.Context, from, to string) error {
	if from == b.path {
		return crossDisk{}.Rename(ctx, from, to)
	}
	return b.Backend.Rename(ctx, from, to)
}

func otherStorage(t *testing.T, s *Service) int64 {
	t.Helper()
	ctx := context.Background()
	var sid int64
	if err := s.DB.InTx(ctx, func(tx *db.Tx) (err error) { sid, err = s.CreateLocal(ctx, tx, "other"); return err }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, sid, ""); err != nil {
		t.Fatal(err)
	}
	return sid
}

func wrapBackend(t *testing.T, s *Service, sid int64, wrap func(storage.Backend) storage.Backend) {
	t.Helper()
	be, err := s.Backend(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	s.backends[sid] = wrap(be)
}

func entry(t *testing.T, s *Service, sid int64, p string) *Entry {
	t.Helper()
	e, err := s.Get(context.Background(), sid, p)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return e
}

func mkdirs(t *testing.T, s *Service, sid int64, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if _, err := s.Mkdir(context.Background(), sid, d); err != nil {
			t.Fatal(err)
		}
	}
}

func forgetHashes(t *testing.T, s *Service) {
	t.Helper()
	if _, err := s.DB.Exec(context.Background(), `UPDATE filecache SET sha256 = ''`); err != nil {
		t.Fatal(err)
	}
}

// nothingLeft checks that a failed transfer left no journal row and no staged bytes.
func nothingLeft(t *testing.T, s *Service, sids ...int64) {
	t.Helper()
	ctx := context.Background()
	var n int
	if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM file_operations`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("journal rows %d, %v", n, err)
	}
	for _, sid := range sids {
		be, err := s.Backend(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if left, err := be.List(ctx, storage.Internal+"/tmp"); err == nil && len(left) != 0 {
			t.Fatalf("storage %d: staging left %v", sid, left)
		}
	}
}

func wantMismatch(t *testing.T, err error, name string) {
	t.Helper()
	want := "the copy of " + name + " does not match the original; the original was kept"
	if !errors.Is(err, ErrInvalid) || !strings.Contains(UserMessage(err), want) {
		t.Fatalf("move error = %v, want %q", err, want)
	}
}

// moveDamaged moves src while one byte of the staged copy that matches staged (a pattern below DataDir) is changed on
// disk, as a bad disk does. The destination stays unwrapped, so it counts as local.
func moveDamaged(t *testing.T, s *Service, src *Entry, dstSID int64, dst string, replace bool, staged string) error {
	t.Helper()
	damaged := false // trackTransfer makes one progress call at a time
	ctx := WithTransferProgress(context.Background(), func(_, _ int64, _ bool) {
		found, _ := filepath.Glob(filepath.Join(s.DataDir, staged))
		if damaged || len(found) != 1 {
			return
		}
		damaged = true
		b, err := os.ReadFile(found[0])
		if err == nil {
			b[0] ^= 1
			err = os.WriteFile(found[0], b, 0o640)
		}
		if err != nil {
			t.Error(err)
		}
	})
	_, _, err := s.MoveTo(ctx, src, dstSID, dst, replace)
	if !damaged {
		t.Fatalf("no staged copy matched %s, so nothing was damaged; move error = %v", staged, err)
	}
	return err
}

func TestMoveToOtherStorageNoticesDamagedCopy(t *testing.T) {
	for _, name := range []string{"recorded hash", "no hash", "remote source"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, sid, uid := lifecycleService(t)
			putText(t, s, sid, "a.raw", "first take")
			e := putText(t, s, sid, "a.raw", "good photo")
			if _, err := s.DB.Exec(ctx, `INSERT INTO shares (owner_id, file_id, type, token, permissions, target_name) VALUES (?, ?, 'link', 'tok', 1, 'a.raw')`, uid, e.ID); err != nil {
				t.Fatal(err)
			}
			if name == "no hash" {
				forgetHashes(t, s)
			}
			dst := otherStorage(t, s)
			if name == "remote source" {
				wrapBackend(t, s, sid, func(b storage.Backend) storage.Backend { return opens{b, new(atomic.Int64)} })
			}

			wantMismatch(t, moveDamaged(t, s, e, dst, "a.raw", false, "other/.ncc/tmp/*/new"), "a.raw")

			now := entry(t, s, sid, "a.raw")
			if now.ID != e.ID || now.ETag != e.ETag || readText(t, s, sid, "a.raw") != "good photo" {
				t.Fatalf("source changed: %+v", now)
			}
			if v, err := s.Versions(ctx, e.ID); err != nil || len(v) != 1 {
				t.Fatalf("versions %v, %v", v, err)
			}
			var shares int
			if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM shares WHERE file_id = ?`, e.ID).Scan(&shares); err != nil || shares != 1 {
				t.Fatalf("shares %d, %v", shares, err)
			}
			if _, err := s.Get(ctx, dst, "a.raw"); !errors.Is(err, ErrNotExist) {
				t.Fatalf("destination entry: %v", err)
			}
			be, _ := s.Backend(ctx, dst)
			if _, err := be.Stat(ctx, "a.raw"); !errors.Is(err, ErrNotExist) {
				t.Fatalf("destination bytes: %v", err)
			}
			nothingLeft(t, s, sid, dst)
		})
	}
}

var shootFiles = map[string]string{"a.raw": "first photo", "sub/b.raw": "second photo", "sub/c.raw": strings.Repeat("large", storage.SmallFile/4)}

func photoFolder(t *testing.T, s *Service, sid int64) *Entry {
	t.Helper()
	mkdirs(t, s, sid, "shoot", "shoot/sub")
	for p, text := range shootFiles {
		putText(t, s, sid, "shoot/"+p, text)
	}
	return entry(t, s, sid, "shoot")
}

func wantPhotos(t *testing.T, s *Service, sid int64, dir string) {
	t.Helper()
	for p, text := range shootFiles {
		if readText(t, s, sid, dir+"/"+p) != text {
			t.Fatalf("%s/%s differs", dir, p)
		}
	}
}

func TestMoveFolderWithOneDamagedFile(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []string{"b.raw", "c.raw"} {
		s, sid, _ := lifecycleService(t)
		src := photoFolder(t, s, sid)
		dst := otherStorage(t, s)
		wantMismatch(t, moveDamaged(t, s, src, dst, "shoot", false, "other/.ncc/tmp/*/new/sub/"+bad), bad)
		wantPhotos(t, s, sid, "shoot")
		if now := entry(t, s, sid, "shoot"); now.ID != src.ID || now.ETag != src.ETag {
			t.Fatalf("source changed: %+v", now)
		}
		if _, err := s.Get(ctx, dst, "shoot"); !errors.Is(err, ErrNotExist) {
			t.Fatalf("destination entry: %v", err)
		}
		nothingLeft(t, s, sid, dst)
	}
}

func TestVerifiedMoveSucceeds(t *testing.T) {
	ctx := context.Background()
	for name, spoil := range map[string]string{"recorded": "", "none": "", "wrong": strings.Repeat("0", 64)} {
		t.Run(name, func(t *testing.T) {
			s, sid, _ := lifecycleService(t)
			src := photoFolder(t, s, sid)
			if name != "recorded" {
				if _, err := s.DB.Exec(ctx, `UPDATE filecache SET sha256 = ?`, spoil); err != nil {
					t.Fatal(err)
				}
			}
			dst := otherStorage(t, s)
			var srcOpens atomic.Int64
			wrapBackend(t, s, sid, func(b storage.Backend) storage.Backend { return opens{b, &srcOpens} })
			if _, _, err := s.MoveTo(ctx, src, dst, "shoot", false); err != nil {
				t.Fatal(err)
			}
			// Each source is read once to copy it, and again only when its recorded hash cannot vouch for the copy.
			want := int64(len(shootFiles))
			if name != "recorded" {
				want *= 2
			}
			if srcOpens.Load() != want {
				t.Fatalf("source opens %d, want %d", srcOpens.Load(), want)
			}
			wantPhotos(t, s, dst, "shoot")
			if _, err := s.Get(ctx, sid, "shoot"); !errors.Is(err, ErrNotExist) {
				t.Fatalf("source still present: %v", err)
			}
		})
	}
}

func TestReplacingMoveInsideLocalStorageNoticesDamagedCopy(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		t.Run(map[bool]string{true: "recorded hash", false: "no hash"}[recorded], func(t *testing.T) {
			s, sid, _ := lifecycleService(t)
			src := putText(t, s, sid, "a.raw", "good photo")
			old := putText(t, s, sid, "b.raw", "older photo")
			if !recorded {
				forgetHashes(t, s)
			}
			wantMismatch(t, moveDamaged(t, s, src, sid, "b.raw", true, "home/test/.ncc/tmp/*/new"), "a.raw")
			for p, want := range map[*Entry]string{src: "good photo", old: "older photo"} {
				if now := entry(t, s, sid, p.Path); now.ID != p.ID || now.ETag != p.ETag || readText(t, s, sid, p.Path) != want {
					t.Fatalf("%s changed: %+v", p.Path, now)
				}
			}
			nothingLeft(t, s, sid)
		})
	}
}

func TestVerifiedMoveOfTieredFolder(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*Service, int64, *Entry) {
		s, sid, _ := lifecycleService(t)
		mkdirs(t, s, sid, "docs")
		moveToTier(t, s, sid, tierDest(t, s), "docs/a.txt", "one")
		putText(t, s, sid, "docs/c.txt", "disk")
		return s, sid, entry(t, s, sid, "docs")
	}
	check := func(t *testing.T, s *Service, sid int64, dir string) {
		t.Helper()
		if a, c := readText(t, s, sid, dir+"/a.txt"), readText(t, s, sid, dir+"/c.txt"); a != "one" || c != "disk" {
			t.Fatalf("%s: %q, %q", dir, a, c)
		}
	}
	t.Run("other storage", func(t *testing.T) {
		s, _, src := setup(t)
		forgetHashes(t, s) // forces the source to be read from its tier
		dst := otherStorage(t, s)
		if _, _, err := s.MoveTo(ctx, src, dst, "there", false); err != nil {
			t.Fatal(err)
		}
		check(t, s, dst, "there")
	})
	// The wrapper hides that the storage is local, so this covers only the copy, not the check.
	t.Run("mounted disk", func(t *testing.T) {
		s, sid, src := setup(t)
		wrapBackend(t, s, sid, func(b storage.Backend) storage.Backend { return mountedAt{b, "docs"} })
		if _, _, err := s.MoveTo(ctx, src, sid, "moved", false); err != nil {
			t.Fatal(err)
		}
		check(t, s, sid, "moved")
	})
	// Replacing a folder takes the same copy path on the unwrapped storage, so the tiered file is checked here.
	t.Run("replace inside storage", func(t *testing.T) {
		s, sid, src := setup(t)
		mkdirs(t, s, sid, "moved")
		if _, _, err := s.MoveTo(ctx, src, sid, "moved", true); err != nil {
			t.Fatal(err)
		}
		check(t, s, sid, "moved")
		if onDisk(s, "moved/a.txt") {
			t.Fatal("the move brought the tiered bytes back")
		}
	})
}

func TestCopyIsNotReadBack(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	src := photoFolder(t, s, sid)
	dst := otherStorage(t, s)
	var n atomic.Int64
	wrapBackend(t, s, dst, func(b storage.Backend) storage.Backend { return opens{b, &n} })
	if _, _, err := s.CopyTo(ctx, src, dst, "shoot", false); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 0 {
		t.Fatalf("copy read back %d files", n.Load())
	}
}

// Any wrapper hides *storage.Local, so this storage counts as one that copies by itself, like S3.
func TestMoveInsideRemoteStorageIsNotReadBack(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	src := putText(t, s, sid, "a.raw", "good photo")
	putText(t, s, sid, "b.raw", "older photo")
	var n atomic.Int64
	wrapBackend(t, s, sid, func(b storage.Backend) storage.Backend { return opens{b, &n} })
	if _, _, err := s.MoveTo(ctx, src, sid, "b.raw", true); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 0 {
		t.Fatalf("move read back %d files", n.Load())
	}
}

func TestMoveToRemoteStorageIsNotReadBack(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	src := photoFolder(t, s, sid)
	dst := otherStorage(t, s)
	var n atomic.Int64
	wrapBackend(t, s, dst, func(b storage.Backend) storage.Backend { return opens{b, &n} })
	if _, _, err := s.MoveTo(ctx, src, dst, "shoot", false); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 0 {
		t.Fatalf("move read back %d files", n.Load())
	}
	wantPhotos(t, s, dst, "shoot")
	if _, err := s.Get(ctx, sid, "shoot"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("source still present: %v", err)
	}
}

func TestCancelDuringMoveCheckKeepsSource(t *testing.T) {
	s, sid, _ := lifecycleService(t)
	text := strings.Repeat("large", storage.SmallFile)
	src := putText(t, s, sid, "a.raw", text)
	dst := otherStorage(t, s)
	// A wrong recorded hash makes the check read the source again.
	if _, err := s.DB.Exec(context.Background(), `UPDATE filecache SET sha256 = ?`, strings.Repeat("0", 64)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var n, reads atomic.Int64
	wrapBackend(t, s, sid, func(b storage.Backend) storage.Backend { return cancelOnRead{b, cancel, &n, &reads} })
	if _, _, err := s.MoveTo(ctx, src, dst, "a.raw", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("move error = %v", err)
	}
	if n.Load() != 2 || reads.Load() != 1 {
		t.Fatalf("%d opens, %d reads: the check did not stop at the cancel", n.Load(), reads.Load())
	}
	if readText(t, s, sid, "a.raw") != text || entry(t, s, sid, "a.raw").ID != src.ID {
		t.Fatal("source changed")
	}
	if _, err := s.Get(context.Background(), dst, "a.raw"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("destination entry: %v", err)
	}
	nothingLeft(t, s, sid, dst)
}
