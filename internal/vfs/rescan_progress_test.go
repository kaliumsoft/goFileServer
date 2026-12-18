package vfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRescanAllReportsProgress(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	if err := f.s.AddMount(f.ctx, "scan", dir, "all", "", false, false); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a"), []byte("a"), 0o640); err != nil {
		t.Fatal(err)
	}
	var last RescanProgress
	folders, err := f.s.RescanAll(f.ctx, func(p RescanProgress) { last = p })
	want := RescanProgress{Point: "scan", Dir: "sub", Mount: 1, Mounts: 1, Folders: 2, Files: 1}
	if err != nil || folders != 2 || last != want {
		t.Fatalf("%d %v %+v", folders, err, last)
	}
}
