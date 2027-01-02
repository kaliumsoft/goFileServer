package files

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type hookReader struct {
	io.Reader
	hook func()
}

func (h *hookReader) Read(b []byte) (int, error) {
	if h.hook != nil {
		f := h.hook
		h.hook = nil
		f()
	}
	return h.Reader.Read(b)
}

func TestRestoreMissingKeepsFileSavedDuringCopy(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	locked := false
	s.Lock = func(context.Context, int64) (func(), error) {
		locked = true
		return func() { locked = false }, nil
	}
	r := &hookReader{Reader: strings.NewReader("old copy"), hook: func() {
		if locked {
			t.Error("the storage lock is held during the copy")
		}
		if _, _, err := s.Put(ctx, sid, "x.txt", strings.NewReader("new edit"), 8, 0, ""); err != nil {
			t.Fatal(err)
		}
	}}
	if _, err := s.RestoreMissing(ctx, sid, "x.txt", r, 8, 0, ""); !errors.Is(err, ErrExist) {
		t.Errorf("err = %v, want ErrExist", err)
	}
	f, err := s.Open(ctx, sid, "x.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := io.ReadAll(f); err != nil || string(got) != "new edit" {
		t.Fatalf("content %q, %v", got, err)
	}
	requireNoStaging(t, s, sid)
}

func TestRestoreMissingUsesRecreatedParent(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	first, err := s.Mkdir(ctx, sid, "docs")
	if err != nil {
		t.Fatal(err)
	}
	var second *Entry
	r := &hookReader{Reader: strings.NewReader("hello"), hook: func() {
		if _, _, err := s.Move(ctx, first, "moved", false); err != nil {
			t.Fatal(err)
		}
		if second, err = s.Mkdir(ctx, sid, "docs"); err != nil {
			t.Fatal(err)
		}
	}}
	e, err := s.RestoreMissing(ctx, sid, "docs/a.txt", r, 5, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if e.ParentID != second.ID || second.ID == first.ID {
		t.Fatalf("parent %d, want the new folder %d (old %d)", e.ParentID, second.ID, first.ID)
	}
}

func TestRestoreMissingKeepsIndexedDate(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	old := time.Date(2015, 5, 1, 0, 0, 0, 0, time.UTC).Unix()
	if _, _, err := s.Put(ctx, sid, "a.txt", strings.NewReader("hello"), 5, old, ""); err != nil {
		t.Fatal(err)
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := be.Remove(ctx, "a.txt"); err != nil {
		t.Fatal(err)
	}
	e, err := s.RestoreMissing(ctx, sid, "a.txt", strings.NewReader("hello"), 5, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	info, err := be.Stat(ctx, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if e.MTime != old || info.MTime.Unix() != old {
		t.Fatalf("date in the index %d, on disk %d, want %d", e.MTime, info.MTime.Unix(), old)
	}
	requireNoStaging(t, s, sid)
}

func requireNoStaging(t *testing.T, s *Service, sid int64) {
	t.Helper()
	be, err := s.Backend(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if left, err := be.List(context.Background(), ".kaliumstorage/tmp"); err != nil || len(left) != 0 {
		t.Fatalf("left in staging: %v, %v", left, err)
	}
}

// A server that stops during an upload leaves a plain file, not a folder.
func TestSweepStagingRemovesOldUploadFiles(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".kaliumstorage/tmp/stale", ".kaliumstorage/tmp/fresh"} {
		if _, err := be.Write(ctx, p, strings.NewReader("x"), 1, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := ensureDir(ctx, be, ".kaliumstorage/tmp/live"); err != nil {
		t.Fatal(err)
	}
	o := operation{ID: "live", Kind: "copy", SrcSID: sid, SrcPath: "a", DstSID: sid, DstPath: "b"}
	if err := s.beginOperation(ctx, &o); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	for _, p := range []string{"stale", "live"} {
		if err := os.Chtimes(filepath.Join(s.DataDir, "home/test/.kaliumstorage/tmp", p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SweepStaging(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	left, err := be.List(ctx, ".kaliumstorage/tmp")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, i := range left {
		names[i.Name] = true
	}
	if len(names) != 2 || !names["fresh"] || !names["live"] {
		t.Fatalf("left %v, want fresh and live", names)
	}
}
