package slm

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// An unmounted mirror disk is refused and keeps its copies verified; files on an unmounted source are still read from the mirror.
func TestMissingDiskWithMirror(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "data", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	mirror, disk := filepath.Join(f.fs.DataDir, "mirror-a"), filepath.Join(f.fs.DataDir, "disk")
	f.fs.Close() // a restart
	if err := os.Rename(mirror, disk); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fs.Backend(f.ctx, f.destA); err == nil {
		t.Fatal("unmounted mirror opened")
	}
	if _, err := os.Stat(mirror); !os.IsNotExist(err) {
		t.Fatalf("the refused mirror folder was created: %v", err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if _, err := w.sampleReplica(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("%d verified copies, want 1", n)
	}

	if err := os.Rename(disk, mirror); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(f.fs.DataDir, "source")); err != nil {
		t.Fatal(err)
	}
	r, err := f.fs.Open(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatalf("read from the mirror: %v", err)
	}
	defer r.Close()
	if b, err := io.ReadAll(r); err != nil || string(b) != "data" {
		t.Fatalf("read %q, %v", b, err)
	}
}
