package storage

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestWriteWithFsyncOff(t *testing.T) {
	SetFsync(false)
	defer SetFsync(true)
	l, err := NewLocal(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Write(context.Background(), "a.txt", strings.NewReader("hello"), 5, time.Time{}); err != nil {
		t.Fatal(err)
	}
	r, err := l.Open(context.Background(), "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, _ := io.ReadAll(r)
	if string(b) != "hello" {
		t.Fatalf("content %q", b)
	}
}
