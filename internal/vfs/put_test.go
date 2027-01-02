package vfs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"kaliumstorage/internal/storage"
)

// A body that can seek is local already, so it must not be copied into TempDir first.
func TestPutDoesNotSpoolASeekableBody(t *testing.T) {
	f := newFixture(t)
	blocker := filepath.Join(t.TempDir(), "file")
	f.must(os.WriteFile(blocker, nil, 0o600))
	f.s.TempDir = filepath.Join(blocker, "spool") // cannot be created
	put := func(body io.Reader, size int64, checksum string) error {
		_, _, err := f.s.Put(f.ctx, f.a, "f.txt", body, size, 0, checksum, Conditions{})
		return err
	}
	f.must(put(strings.NewReader("old"), 3, ""))
	f.must(put(strings.NewReader("new"), 3, "SHA1:c2a6b03f190dfb2b4aa91f8af8d477a9bc3401dc"))
	if err := put(strings.NewReader("bad"), 3, "SHA1:00"); !errors.Is(err, ErrChecksum) {
		t.Fatalf("wrong checksum: %v", err)
	}
	if err := put(strings.NewReader("bad"), 5, ""); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("wrong size: %v", err)
	}
	f.must(f.s.Users.Update(f.ctx, f.a.ID, "", "", false, false, 4))
	if err := put(strings.NewReader("too large"), -1, ""); !errors.Is(err, ErrQuota) {
		t.Fatalf("over quota: %v", err)
	}
	r, err := f.s.Files.Open(f.ctx, f.a.HomeStorageID, "f.txt")
	f.must(err)
	defer r.Close()
	if got, err := io.ReadAll(r); err != nil || string(got) != "new" {
		t.Fatalf("file is %q, %v", got, err)
	}
	// A request body can be read only once and still needs the copy.
	if err := put(io.MultiReader(strings.NewReader("x")), 1, ""); err == nil {
		t.Fatal("a body that cannot seek was not spooled")
	}
}

// remote is a local folder that is not a *storage.Local, like S3, and notes whether Write got an io.ReaderAt.
type remote struct {
	storage.Backend
	readerAt *bool
}

func (b remote) Write(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (storage.Info, error) {
	_, *b.readerAt = r.(io.ReaderAt)
	return b.Backend.Write(ctx, p, r, size, mtime)
}

func TestPutSpoolsForAStorageThatIsNotLocal(t *testing.T) {
	f := newFixture(t)
	be, err := f.s.Files.Backend(f.ctx, f.a.HomeStorageID)
	f.must(err)
	// files offers no way to swap a backend from here, so the test writes its private cache.
	cache := reflect.ValueOf(f.s.Files).Elem().FieldByName("backends")
	var readerAt bool
	(*(*map[int64]storage.Backend)(unsafe.Pointer(cache.UnsafeAddr())))[f.a.HomeStorageID] = remote{be, &readerAt}
	f.s.TempDir = t.TempDir()
	// Seek without ReadAt, like the chunks of an upload: only a spool file can give the backend ReadAt.
	body := struct{ io.ReadSeeker }{strings.NewReader("data")}
	_, _, err = f.s.Put(f.ctx, f.a, "f.txt", body, 4, 0, "", Conditions{})
	f.must(err)
	if !readerAt {
		t.Fatal("the backend did not get the spool file")
	}
}
