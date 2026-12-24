package files

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

// stamping is not a local disk: like S3 it gives every file a new time when it writes, copies or renames it.
type stamping struct {
	storage.Backend
	root     string
	clock    atomic.Int64 // distinct times, so that no test depends on a second passing
	failRead string       // the first Stat of the next rename to a path with this prefix fails
	broken   string
}

func (b *stamping) stamp(p string) error {
	return filepath.WalkDir(filepath.Join(b.root, p), func(f string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		at := time.Unix(1_800_000_000+b.clock.Add(1), 0)
		return os.Chtimes(f, at, at)
	})
}

func (b *stamping) Write(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (storage.Info, error) {
	if _, err := b.Backend.Write(ctx, p, r, size, mtime); err != nil {
		return storage.Info{}, err
	}
	if err := b.stamp(p); err != nil {
		return storage.Info{}, err
	}
	return b.Backend.Stat(ctx, p)
}

func (b *stamping) Copy(ctx context.Context, from, to string) error {
	if err := b.Backend.Copy(ctx, from, to); err != nil {
		return err
	}
	return b.stamp(to)
}

func (b *stamping) Rename(ctx context.Context, from, to string) error {
	if err := b.Backend.Rename(ctx, from, to); err != nil {
		return err
	}
	if b.failRead != "" && strings.HasPrefix(to, b.failRead) {
		b.failRead, b.broken = "", to
	}
	return b.stamp(to)
}

func (b *stamping) Stat(ctx context.Context, p string) (storage.Info, error) {
	if p != "" && p == b.broken {
		b.broken = ""
		return storage.Info{}, errBackend
	}
	return b.Backend.Stat(ctx, p)
}

// stampIn puts stamping under the tier layer of a local storage with the given root.
func stampIn(t *testing.T, s *Service, sid int64, root string) *stamping {
	t.Helper()
	be, err := s.Backend(context.Background(), sid)
	mustDo(t, err)
	b := &stamping{Backend: be.(*tiered).Backend, root: filepath.Join(s.DataDir, root)}
	be.(*tiered).Backend = b
	return b
}

func addFile(t *testing.T, s *Service, sid int64, p, text string) {
	t.Helper()
	e := putText(t, s, sid, p, text)
	_, err := s.DB.Exec(context.Background(), `UPDATE filecache SET checksum = ? WHERE id = ?`, "MD5:"+text, e.ID)
	mustDo(t, err)
}

// photoTree makes Photos/1.raw and Photos/sub/2.raw.
func photoTree(t *testing.T, s *Service, sid int64) {
	t.Helper()
	for _, d := range []string{"Photos", "Photos/sub"} {
		_, err := s.Mkdir(context.Background(), sid, d)
		mustDo(t, err)
	}
	addFile(t, s, sid, "Photos/1.raw", "one")
	addFile(t, s, sid, "Photos/sub/2.raw", "two")
}

func entryAt(t *testing.T, s *Service, sid int64, p string) *Entry {
	t.Helper()
	e, err := s.Get(context.Background(), sid, p)
	mustDo(t, err)
	return e
}

// meta is what a move must not change.
func meta(t *testing.T, s *Service, sid int64, p string) string {
	t.Helper()
	var mtime int64
	var etag, checksum, sum string
	mustDo(t, s.DB.QueryRow(context.Background(), `SELECT mtime, etag, checksum, sha256 FROM filecache WHERE storage_id = ? AND path = ?`,
		sid, p).Scan(&mtime, &etag, &checksum, &sum))
	return fmt.Sprintf("mtime=%d etag=%s checksum=%q sha256=%.8q", mtime, etag, checksum, sum)
}

// kept lists the storage and compares the file at p with what meta returned before the operation.
func kept(t *testing.T, s *Service, sid int64, p, want string) {
	t.Helper()
	_, err := s.Rescan(context.Background(), sid)
	mustDo(t, err)
	if got := meta(t, s, sid, p); got != want {
		t.Errorf("%s:\n got %s\nwant %s", p, got, want)
	}
}

func TestRenameKeepsTimes(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	stampIn(t, s, sid, "home/test")
	addFile(t, s, sid, "a.raw", "photo")
	photoTree(t, s, sid)
	a, one, two := meta(t, s, sid, "a.raw"), meta(t, s, sid, "Photos/1.raw"), meta(t, s, sid, "Photos/sub/2.raw")

	_, _, err := s.Move(ctx, entryAt(t, s, sid, "a.raw"), "b.raw", false)
	mustDo(t, err)
	kept(t, s, sid, "b.raw", a)

	_, _, err = s.Move(ctx, entryAt(t, s, sid, "Photos"), "Trip", false)
	mustDo(t, err)
	kept(t, s, sid, "Trip/1.raw", one)
	kept(t, s, sid, "Trip/sub/2.raw", two)
}

func TestMoveBetweenStoragesKeepsTimes(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	var other int64
	mustDo(t, s.DB.InTx(ctx, func(tx *db.Tx) (err error) {
		other, err = s.CreateLocal(ctx, tx, "other")
		return err
	}))
	stampIn(t, s, other, "other")
	photoTree(t, s, sid)
	one, two := meta(t, s, sid, "Photos/1.raw"), meta(t, s, sid, "Photos/sub/2.raw")
	for _, hop := range []struct{ from, to int64 }{{sid, other}, {other, sid}} {
		_, _, err := s.MoveTo(ctx, entryAt(t, s, hop.from, "Photos"), hop.to, "Photos", false)
		mustDo(t, err)
		kept(t, s, hop.to, "Photos/1.raw", one)
		kept(t, s, hop.to, "Photos/sub/2.raw", two)
	}
}

func TestReplacingMoveKeepsTimes(t *testing.T) {
	s, sid, _ := lifecycleService(t)
	stampIn(t, s, sid, "home/test")
	addFile(t, s, sid, "a.raw", "photo")
	addFile(t, s, sid, "b.raw", "replaced")
	want := meta(t, s, sid, "a.raw")
	_, _, err := s.Move(context.Background(), entryAt(t, s, sid, "a.raw"), "b.raw", true)
	mustDo(t, err)
	kept(t, s, sid, "b.raw", want)
}

func TestTrashAndRestoreKeepTimes(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	stampIn(t, s, sid, "home/test")
	photoTree(t, s, sid)
	one, two := meta(t, s, sid, "Photos/1.raw"), meta(t, s, sid, "Photos/sub/2.raw")
	item, err := s.Trash(ctx, entryAt(t, s, sid, "Photos"), uid, "Photos")
	mustDo(t, err)
	_, err = s.RestoreTrash(ctx, uid, item.ID)
	mustDo(t, err)
	kept(t, s, sid, "Photos/1.raw", one)
	kept(t, s, sid, "Photos/sub/2.raw", two)
}

func TestCopyKeepsETag(t *testing.T) {
	s, sid, _ := lifecycleService(t)
	stampIn(t, s, sid, "home/test")
	photoTree(t, s, sid)
	_, _, err := s.Copy(context.Background(), entryAt(t, s, sid, "Photos"), "Copy", false)
	mustDo(t, err)
	one, two := meta(t, s, sid, "Copy/1.raw"), meta(t, s, sid, "Copy/sub/2.raw")
	kept(t, s, sid, "Copy/1.raw", one)
	kept(t, s, sid, "Copy/sub/2.raw", two)
}

func TestChangeBeforeMoveIsStillNoticed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, path string
		move       func(*testing.T, *Service, int64, int64)
	}{
		{"rename", "b.raw", func(t *testing.T, s *Service, sid, _ int64) {
			_, _, err := s.Move(ctx, entryAt(t, s, sid, "a.raw"), "b.raw", false)
			mustDo(t, err)
		}},
		{"trash and restore", "a.raw", func(t *testing.T, s *Service, sid, uid int64) {
			item, err := s.Trash(ctx, entryAt(t, s, sid, "a.raw"), uid, "a.raw")
			mustDo(t, err)
			_, err = s.RestoreTrash(ctx, uid, item.ID)
			mustDo(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sid, uid := lifecycleService(t)
			b := stampIn(t, s, sid, "home/test")
			addFile(t, s, sid, "a.raw", "photo")
			before := entryAt(t, s, sid, "a.raw")
			p := filepath.Join(b.root, "a.raw")
			mustDo(t, os.WriteFile(p, []byte("other"), 0o644))
			mustDo(t, os.Chtimes(p, time.Unix(1_750_000_000, 0), time.Unix(1_750_000_000, 0)))
			tc.move(t, s, sid, uid)
			_, err := s.Children(ctx, entryAt(t, s, sid, ""))
			mustDo(t, err)
			var sum string
			mustDo(t, s.DB.QueryRow(ctx, `SELECT sha256 FROM filecache WHERE storage_id = ? AND path = ?`, sid, tc.path).Scan(&sum))
			if after := entryAt(t, s, sid, tc.path); after.ETag == before.ETag || after.Checksum != "" || sum != "" {
				t.Errorf("the outside change is lost: etag %s was %s, checksum %q, sha256 %q", after.ETag, before.ETag, after.Checksum, sum)
			}
		})
	}
}

// The extra read only serves the times: the bytes have moved, so the operation goes through without it.
func TestFailedReadAfterRename(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	b := stampIn(t, s, sid, "home/test")
	addFile(t, s, sid, "a.raw", "photo")
	addFile(t, s, sid, "b.raw", "replaced")
	var item *TrashEntry
	for _, step := range []struct {
		name, to string
		run      func() error
	}{
		{"copy", "c.raw", func() error {
			_, _, err := s.Copy(ctx, entryAt(t, s, sid, "a.raw"), "c.raw", false)
			return err
		}},
		{"replacing move", "b.raw", func() error {
			_, _, err := s.Move(ctx, entryAt(t, s, sid, "a.raw"), "b.raw", true)
			return err
		}},
		{"trash", storage.Internal + "/trash/", func() (err error) {
			item, err = s.Trash(ctx, entryAt(t, s, sid, "b.raw"), uid, "b.raw")
			return err
		}},
		{"restore", "b.raw", func() error {
			_, err := s.RestoreTrash(ctx, uid, item.ID)
			return err
		}},
	} {
		b.failRead = step.to
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if b.failRead != "" || b.broken != "" {
			t.Fatalf("%s: the read after the rename did not happen", step.name)
		}
		if n := pendingOperations(t, s); n != 0 {
			t.Fatalf("%s: %d journal rows", step.name, n)
		}
	}
	if got := readText(t, s, sid, "b.raw"); got != "photo" {
		t.Errorf("b.raw is %q", got)
	}
}

func TestTieredFolderKeepsTimes(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	dst := tierDest(t, s)
	_, err := s.Mkdir(ctx, sid, "docs")
	mustDo(t, err)
	moveToTier(t, s, sid, dst, "docs/cold.txt", "cold")
	stampIn(t, s, sid, "home/test")
	addFile(t, s, sid, "docs/warm.txt", "warm")
	cold, warm := meta(t, s, sid, "docs/cold.txt"), meta(t, s, sid, "docs/warm.txt")

	_, _, err = s.Move(ctx, entryAt(t, s, sid, "docs"), "moved", false)
	mustDo(t, err)
	kept(t, s, sid, "moved/cold.txt", cold)
	kept(t, s, sid, "moved/warm.txt", warm)

	item, err := s.Trash(ctx, entryAt(t, s, sid, "moved"), uid, "moved")
	mustDo(t, err)
	_, err = s.RestoreTrash(ctx, uid, item.ID)
	mustDo(t, err)
	kept(t, s, sid, "moved/cold.txt", cold)
	kept(t, s, sid, "moved/warm.txt", warm)
	if n := tierRows(t, s); n != 1 || onDisk(s, "moved/cold.txt") {
		t.Errorf("%d tier rows", n)
	}
}
