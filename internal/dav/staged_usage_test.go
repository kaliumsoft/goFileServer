package dav

import (
	"os"
	"path/filepath"
	"testing"
)

// Chunks a PUT adds are counted at once, so the cached figures never fall below the disk.
func TestStagedUsageNeverBelowDisk(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &Handler{}
	if b, n := h.stagedUsage(dir); b != 5 || n != 1 {
		t.Fatalf("walk: got %d bytes, %d files", b, n)
	}
	h.noteStaged(dir, 3, 1)
	if err := os.WriteFile(filepath.Join(dir, "b"), []byte("123"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, n := h.stagedUsage(dir); b < 8 || n < 2 {
		t.Fatalf("cache below disk: got %d bytes, %d files, want at least 8 and 2", b, n)
	}
}
