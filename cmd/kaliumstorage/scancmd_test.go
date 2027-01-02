package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

func TestScanRefusesBadTargets(t *testing.T) {
	for _, args := range [][]string{{"-path", "a"}, {"-user", "a", "-mount", "b"}, {"--mount", "b", "-s", "1"}, {"-p", "a"}, {"extra"}} {
		if err := scanCmd("missing.yaml", args, &bytes.Buffer{}); err == nil || err.Error() != scanUsage {
			t.Errorf("%v: %v, want usage", args, err)
		}
	}
}

func TestMountStorage(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	vs := vfs.New(fs, &users.Service{DB: d, Files: fs})
	if err := vs.AddMount(ctx, "media", t.TempDir(), "all", "", false, false); err != nil {
		t.Fatal(err)
	}
	ms, err := vs.Mounts(ctx)
	if err != nil || len(ms) != 1 {
		t.Fatal(ms, err)
	}
	for _, ref := range []string{"media", "/media/", strconv.FormatInt(ms[0].ID, 10)} {
		if got, err := mountStorage(ctx, vs, ref); err != nil || got != ms[0].StorageID {
			t.Errorf("%s: %d %v", ref, got, err)
		}
	}
	if _, err := mountStorage(ctx, vs, "nope"); err == nil {
		t.Error("unknown mount: no error")
	}
}

func TestScanVerboseAndProgress(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	us := &users.Service{DB: d, Files: fs}
	vs := vfs.New(fs, us)
	dir := t.TempDir()
	if err := vs.AddMount(ctx, "media", dir, "all", "", false, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	sid, err := mountStorage(ctx, vs, "media")
	if err != nil {
		t.Fatal(err)
	}
	every := scanProgressEvery
	scanProgressEvery = 0
	t.Cleanup(func() { scanProgressEvery = every })

	// The second run knows the file, so it has a total; -path goes through the same count.
	for _, sub := range []string{"", "a.txt"} {
		var out bytes.Buffer
		if err := scanRun(ctx, us, vs, "", sid, sub, true, true, &out); err != nil {
			t.Fatal(err, out.String())
		}
		want := []string{": scanning\n", ": /a.txt\n", ": progress 1/"}
		if sub != "" {
			want = append(want, "progress 1/1 files")
		}
		for _, w := range want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("path %q: no %q in %q", sub, w, out.String())
			}
		}
	}
}
