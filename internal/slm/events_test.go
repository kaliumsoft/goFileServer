package slm

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kaliumstorage/internal/files"
)

func TestMirrorCommittedChanges(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.fs.Changes = make(chan files.Change, 8)
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	wake := make(chan struct{}, 1)
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	go func() { defer close(done); w.processChanges(ctx, wake, make(chan struct{}, 1)) }()
	defer func() { cancel(); <-done }()
	check := func(want int) {
		t.Helper()
		select {
		case <-wake:
		case <-time.After(5 * time.Second):
			t.Fatal("no mirror event")
		}
		w.drain(ctx, "event")
		if n := f.verifiedCopies(t, f.destA); n != want {
			t.Fatalf("copies %d want %d", n, want)
		}
	}
	f.put(t, "a.txt", "one", 10)
	check(1)
	e, err := f.fs.Get(ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	copied, _, err := f.fs.Copy(ctx, e, "b.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	check(2)
	if _, _, err := f.fs.Move(ctx, copied, "c.txt", false); err != nil {
		t.Fatal(err)
	}
	check(2) // the rename moves b's copy instead of copying the file again
	f.fs.Changes <- files.Change{StorageID: f.source, Path: "c.txt"}
	check(2)
}

func TestMirrorLocalWatch(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.d.Exec(f.ctx, "INSERT INTO mounts(storage_id,mount_point) VALUES (?, 'source'), (?, 'dest')", f.source, f.destA); err != nil {
		t.Fatal(err)
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	roots, err := w.localSources(f.ctx)
	if err != nil || len(roots) != 1 || roots[f.source] == "" {
		t.Fatal(roots, err)
	}
	root := roots[f.source]
	dir := filepath.Join(root, "nested")
	if err := os.Mkdir(dir, 0750); err != nil {
		t.Fatal(err)
	}
	f.fs.Changes = make(chan files.Change, 8)
	ctx, cancel := context.WithTimeout(f.ctx, 12*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); w.watchLocal(ctx) }()
	defer func() { cancel(); <-done }()
	// Retry the same file until the asynchronous watch has been installed.
	name := filepath.Join(dir, "external.txt")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("start")
	for {
		select {
		case <-ctx.Done():
			t.Fatal("no external write")
		case <-time.After(time.Second):
			write("start")
		case c := <-f.fs.Changes:
			if c.Path != "nested/external.txt" {
				t.Fatal(c)
			}
			e, err := f.fs.Get(ctx, f.source, c.Path)
			if err != nil {
				t.Fatal(err)
			}
			write("second")
			write("final")
			select {
			case <-ctx.Done():
				t.Fatal("missed overwrite")
			case <-f.fs.Changes:
				updated, err := f.fs.Get(ctx, f.source, c.Path)
				if err != nil || updated.ETag == e.ETag || updated.Size != 5 {
					t.Fatal(updated, err)
				}
			}
			return
		}
	}
}
