package main

import (
	"bytes"
	"context"
	"strconv"
	"testing"

	"ncclone/internal/dbtest"
	"ncclone/internal/files"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

func TestScanRefusesBadTargets(t *testing.T) {
	for _, args := range [][]string{{"-path", "a"}, {"-user", "a", "-mount", "b"}, {"-mount", "b", "-storage", "1"}, {"extra"}} {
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
