package storage

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A power cut cannot be tested. A root folder that can be written but not read shows that it is opened and synced:
// the rename works, the sync cannot. os.Root must read a nested folder to rename in it, so those only have to work.
// Write and Flush then fail; Rename only logs, as its bytes have moved.
func TestRenameSyncsFolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder that cannot be read")
	}
	defer SetFsync(true)
	var logged bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	ctx := context.Background()
	for _, on := range []bool{true, false} {
		SetFsync(on)
		for _, dir := range []string{"", "nested/deeper/"} {
			root := t.TempDir()
			l, err := NewLocal(root, "")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
				t.Fatal(err)
			}
			write := func(ctx context.Context, p string) error {
				_, err := l.Write(ctx, p, strings.NewReader("x"), 1, time.Time{})
				return err
			}
			batched, batch := WithSyncBatch(ctx)
			check := func(name string, err error, wantErr bool) {
				t.Helper()
				if (err != nil) != wantErr {
					t.Errorf("fsync %v, folder %q, %s: err = %v", on, dir, name, err)
				}
			}
			run := func(wantErr bool) {
				check("write", write(ctx, dir+"a"), wantErr)
				logged.Reset()
				check("rename", l.Rename(ctx, dir+"a", dir+"b"), false)
				if got := strings.Contains(logged.String(), "folder sync after rename"); got != wantErr {
					t.Errorf("fsync %v, folder %q: sync warning logged = %v", on, dir, got)
				}
				check("batched write", write(batched, dir+"c"), false)
				check("flush", batch.Flush(), wantErr)
				for _, name := range []string{"b", "c"} { // the files are in place either way
					if _, err := l.Stat(ctx, dir+name); err != nil {
						t.Errorf("fsync %v, folder %q: %v", on, dir, err)
					}
				}
			}
			run(false)
			if dir != "" {
				continue
			}
			if err := os.Chmod(root, 0o300); err != nil {
				t.Fatal(err)
			}
			run(on)
			if err := os.Chmod(root, 0o750); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Linux procfs refuses to sync a folder with EINVAL, as some network filesystems do.
func TestSyncDirAcceptsUnsupported(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs procfs")
	}
	r, err := os.OpenRoot("/proc")
	if err != nil {
		t.Skip(err)
	}
	defer r.Close()
	if err := (&Local{r}).syncDir("."); err != nil {
		t.Fatal(err)
	}
}
