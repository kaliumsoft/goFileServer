package files

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"kaliumstorage/internal/storage"
)

// A storage whose disk is not mounted must be refused, not indexed as empty.
func TestMissingDiskKeepsIndex(t *testing.T) {
	ctx := context.Background()
	for name, leftover := range map[string]bool{"bare mount point": false, "with .ncc from an earlier boot": true} {
		t.Run(name, func(t *testing.T) {
			s, sid, _ := lifecycleService(t)
			e := putText(t, s, sid, "a.txt", "one")
			root, disk := filepath.Join(s.DataDir, "home/test"), filepath.Join(s.DataDir, "disk")
			s.Close() // a restart
			if err := os.Rename(root, disk); err != nil {
				t.Fatal(err)
			}
			bare := root
			if leftover {
				bare = filepath.Join(root, storage.Internal, "tmp")
			}
			if err := os.MkdirAll(bare, 0o750); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Rescan(ctx, sid); err == nil {
				t.Fatal("rescan of a missing disk succeeded")
			}
			if !leftover {
				if ents, _ := os.ReadDir(root); len(ents) != 0 {
					t.Fatalf("the refused mount point was written to: %v", ents)
				}
			}
			if _, err := s.ByID(ctx, e.ID); err != nil {
				t.Fatalf("index row lost: %v", err)
			}

			// Mounting the disk is enough, without a restart.
			if err := os.RemoveAll(root); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(disk, root); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Rescan(ctx, sid); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ByID(ctx, e.ID); err != nil {
				t.Fatalf("index row lost after mounting: %v", err)
			}
		})
	}
}

func TestAcceptEmptyMarker(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "a.txt", "one")
	s.Close()
	root := filepath.Join(s.DataDir, "home/test")
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Backend(ctx, sid); err == nil {
		t.Fatal("emptied storage opened without the marker")
	}
	marker := filepath.Join(root, acceptEmpty)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rescan(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, sid, "a.txt"); err != ErrNotExist {
		t.Fatalf("index not updated: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("marker still there: %v", err)
	}
	s.Close()
	if _, err := s.Backend(ctx, sid); err != nil {
		t.Fatalf("reopen after accepting: %v", err)
	}
}

// Deleting the last file through KaliumStorage leaves an empty root that is no missing disk.
func TestAllFilesTrashedIsNoMissingDisk(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "one")
	if _, err := s.Trash(ctx, e, uid, "a.txt"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := s.Backend(ctx, sid); err != nil {
		t.Fatal(err)
	}
	// Without .ncc the trash is gone too, so the disk is missing.
	s.Close()
	if err := os.RemoveAll(filepath.Join(s.DataDir, "home/test", storage.Internal)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Backend(ctx, sid); err == nil {
		t.Fatal("storage without its trash opened")
	}
}
