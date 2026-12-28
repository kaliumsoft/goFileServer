package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"ncclone/internal/dbtest"
	"ncclone/internal/files"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

func TestScanRefusesBadTargets(t *testing.T) {
	for _, args := range [][]string{{"-path", "a"}, {"-user", "a", "-mount", "b"}, {"--mount", "b", "-s", "1"}, {"-p", "a"}, {"extra"}} {
		if err := scanCmd("missing.yaml", args, &bytes.Buffer{}); err == nil || err.Error() != scanUsage {
			t.Errorf("%v: %v, want usage", args, err)
		}
	}
}

func TestScanOutput(t *testing.T) {
	dir, shared := t.TempDir(), t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("base_url: http://localhost\ndata_dir: "+strconv.Quote(dir)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := offline(cfg, func(ctx context.Context, _ *users.Service, vs *vfs.Service) error {
		return vs.AddMount(ctx, "Team", shared, "all", "", false, false)
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "a b.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{nil, {"--verbose"}, {"--progress"}, {"--verbose", "--progress"}} {
		var out bytes.Buffer
		args := append([]string{"-mount", "Team"}, flags...)
		if err := scanCmd(cfg, args, &out); err != nil {
			t.Fatal(err, out.String())
		}
		got := out.String()
		if !strings.Contains(got, "1 files read") ||
			strings.Contains(got, "a b.txt") != slices.Contains(flags, "--verbose") ||
			strings.Contains(got, "scanning file 1") != slices.Contains(flags, "--progress") {
			t.Errorf("%v: %q", flags, got)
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
