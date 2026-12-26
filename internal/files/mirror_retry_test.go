package files

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// fakeMirror records the paths Mirror is asked to queue and fails while down.
type fakeMirror struct {
	down  bool
	paths []string
}

func (m *fakeMirror) schedule(_ context.Context, e *Entry) error {
	if m.down {
		return errors.New("queue unavailable")
	}
	m.paths = append(m.paths, e.Path)
	return nil
}

func TestPutSucceedsWhenMirrorFailsAndRetries(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	m := &fakeMirror{down: true}
	s.Mirror = m.schedule

	e, created, err := s.Put(ctx, sid, "a.txt", strings.NewReader("saved"), 5, 1700000000, "")
	if err != nil || !created {
		t.Fatalf("Put: created=%v err=%v", created, err)
	}
	if got := readText(t, s, sid, "a.txt"); got != "saved" {
		t.Fatalf("content %q", got)
	}
	if v, err := s.Versions(ctx, e.ID); err != nil || len(v) != 0 {
		t.Fatalf("versions %v, err %v", v, err)
	}
	if _, _, err := s.Move(ctx, e, "b.txt", false); err != nil {
		t.Fatal(err)
	}

	s.RetrySkipped(ctx) // still down: stays queued
	m.down = false
	s.RetrySkipped(ctx)
	s.RetrySkipped(ctx)
	if !slices.Equal(m.paths, []string{"b.txt"}) {
		t.Fatalf("mirrored %v", m.paths)
	}
}

func TestMirrorRetryWaitsForTrashAndDropsDeletedFile(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	m := &fakeMirror{down: true}
	s.Mirror = m.schedule
	restored := putText(t, s, sid, "restored.txt", "one")
	gone := putText(t, s, sid, "gone.txt", "two")
	item, err := s.Trash(ctx, restored, uid, "restored.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, gone); err != nil {
		t.Fatal(err)
	}
	m.down = false

	s.RetrySkipped(ctx)
	if len(m.paths) != 0 || len(s.unmirrored) != 1 || !s.unmirrored[restored.ID] {
		t.Fatalf("mirrored %v, queued %v", m.paths, s.unmirrored)
	}
	if _, err := s.RestoreTrash(ctx, uid, item.ID); err != nil {
		t.Fatal(err)
	}
	s.RetrySkipped(ctx)
	if !slices.Equal(m.paths, []string{"restored.txt"}) || len(s.unmirrored) != 0 {
		t.Fatalf("mirrored %v, queued %v", m.paths, s.unmirrored)
	}
}

func TestLaterPutClearsMirrorRetry(t *testing.T) {
	s, sid, _ := lifecycleService(t)
	m := &fakeMirror{down: true}
	s.Mirror = m.schedule
	putText(t, s, sid, "a.txt", "one")
	m.down = false
	putText(t, s, sid, "a.txt", "two")
	s.RetrySkipped(context.Background())
	if !slices.Equal(m.paths, []string{"a.txt"}) {
		t.Fatalf("mirrored %v", m.paths)
	}
}
