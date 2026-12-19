package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

// A file that changed on disk is hashed by the startup scan, so its new SHA-256 is recorded.
func TestStartupScanHashesChangedFile(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "a.txt", "old")
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	const fresh = "new content, different size"
	if _, err := be.Write(ctx, "a.txt", strings.NewReader(fresh), int64(len(fresh)), time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rescan(ctx, sid); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := s.DB.QueryRow(ctx, `SELECT COALESCE(sha256, '') FROM filecache WHERE storage_id = ? AND path = ?`, sid, "a.txt").Scan(&got); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256([]byte(fresh))
	if got != hex.EncodeToString(want[:]) {
		t.Fatalf("sha256 after startup scan = %q, want hash of new content", got)
	}
}
