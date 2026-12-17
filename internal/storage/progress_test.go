package storage

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestSyncBatchDefersSmallFilesOnly(t *testing.T) {
	l, err := NewLocal(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	ctx, b := WithSyncBatch(context.Background())
	for i := 0; i < batchFiles+3; i++ {
		name := "f" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		if _, err := l.Write(ctx, name, strings.NewReader("x"), 1, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.items) != 3 { // 64 were flushed automatically, 3 wait
		t.Fatalf("queued %d, want 3", len(b.items))
	}
	big := strings.Repeat("y", BatchMax+1)
	if _, err := l.Write(ctx, "big", strings.NewReader(big), int64(len(big)), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if len(b.items) != 3 {
		t.Fatalf("a large file was deferred: %d", len(b.items))
	}
	if err := b.Flush(); err != nil || len(b.items) != 0 {
		t.Fatalf("flush: %v, %d left", err, len(b.items))
	}
}
