package files

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// An unreadable subfolder must not fail listings of its parent; it is retried once readable.
func TestUnreadableSubfolderIsSkippedAndRetried(t *testing.T) {
	s, sid, _ := lifecycleService(t)
	ctx := context.Background()
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := be.Mkdir(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	putText(t, s, sid, "docs/ok.txt", "ok")
	root, err := s.Get(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}

	// A folder that appears on disk behind our back, then becomes unreadable.
	var docsDir string
	filepath.WalkDir(s.DataDir, func(p string, de fs.DirEntry, err error) error {
		if err == nil && de.IsDir() && de.Name() == "docs" {
			docsDir = p
		}
		return nil
	})
	locked := filepath.Join(docsDir, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "secret.txt"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if f, err := os.Open(locked); err == nil {
		f.Close()
		t.Skip("mode 0 does not block this user (root?)")
	}

	// Listing the parent must succeed and index the readable child; the unreadable one is cached empty.
	kids, err := s.Children(ctx, root)
	if err != nil {
		t.Fatalf("children of parent with unreadable subfolder: %v", err)
	}
	if len(kids) != 2 {
		t.Fatalf("want ok.txt and locked, got %d entries", len(kids))
	}
	if len(s.skipped) != 1 {
		t.Fatalf("want 1 queued folder while locked, got %d", len(s.skipped))
	}

	// Still locked: retry keeps it queued.
	s.RetrySkipped(ctx)
	if len(s.skipped) != 1 {
		t.Fatalf("want 1 queued folder after retry while locked, got %d", len(s.skipped))
	}

	// Readable again: retry indexes its children and clears the queue.
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	s.RetrySkipped(ctx)
	if len(s.skipped) != 0 {
		t.Fatalf("queue not cleared after folder became readable: %v", s.skipped)
	}
	lk, err := s.Get(ctx, sid, "docs/locked")
	if err != nil {
		t.Fatal(err)
	}
	kids, err = s.Children(ctx, lk)
	if err != nil || len(kids) != 1 || kids[0].Name != "secret.txt" {
		t.Fatalf("children after retry: %v %d", err, len(kids))
	}
}
