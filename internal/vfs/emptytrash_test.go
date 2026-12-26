package vfs

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEmptyTrashGoesOnAfterAnError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder that cannot be emptied")
	}
	f := newFixture(t)
	f.setup()
	f.must(f.s.Delete(f.ctx, f.a, "secret.txt", Conditions{}))
	f.must(f.s.Delete(f.ctx, f.a, "X", Conditions{})) // newest first, so this one is purged first
	items, err := f.s.TrashItems(f.ctx, f.a)
	f.must(err)
	if len(items) != 2 || !items[0].IsDir {
		t.Fatalf("trash: %+v", items)
	}
	stuck := filepath.Join(f.s.Files.DataDir, "home/alice", items[0].BlobPath)
	f.must(os.Chmod(stuck, 0o500))
	defer os.Chmod(stuck, 0o750)
	if err := f.s.EmptyTrash(f.ctx, f.a); err == nil {
		t.Error("the failure is not reported")
	}
	left, err := f.s.TrashItems(f.ctx, f.a)
	f.must(err)
	if len(left) != 1 || left[0].ID != items[0].ID {
		t.Fatalf("left in the trash: %+v", left)
	}
}

func TestEmptyTrashOutlivesTheRequest(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.must(f.s.Delete(f.ctx, f.a, "secret.txt", Conditions{}))
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	f.must(f.s.EmptyTrash(ctx, f.a))
	left, err := f.s.TrashItems(f.ctx, f.a)
	f.must(err)
	if len(left) != 0 {
		t.Fatalf("left in the trash: %+v", left)
	}
}
