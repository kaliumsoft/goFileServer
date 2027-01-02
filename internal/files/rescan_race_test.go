package files

import (
	"context"
	"strings"
	"testing"

	"kaliumstorage/internal/storage"
)

// hidesName lists the folder as it was before a save: the name is missing, but the file is there.
type hidesName struct {
	storage.Backend
	name string
}

func (h hidesName) List(ctx context.Context, dir string) ([]storage.Info, error) {
	all, err := h.Backend.List(ctx, dir)
	var out []storage.Info
	for _, i := range all {
		if i.Name != h.name {
			out = append(out, i)
		}
	}
	return out, err
}

func TestRescanKeepsFileSavedAfterListing(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	e := putText(t, s, sid, "a.txt", "saved")
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	root, err := s.Get(ctx, sid, "")
	if err != nil {
		t.Fatal(err)
	}
	s.backends[sid] = hidesName{be, "a.txt"}
	if err := s.Reconcile(ctx, root); err != nil {
		t.Fatal(err)
	}
	s.backends[sid] = be
	// Read the row, not Get: Get would index the file again, and SQLite may reuse the deleted row's id.
	got, err := row(ctx, s.DB, sid, "a.txt")
	if err != nil || got.ID != e.ID {
		t.Fatalf("row replaced by the rescan: %+v, %v", got, err)
	}
	if !strings.Contains(readText(t, s, sid, "a.txt"), "saved") {
		t.Fatal("file lost")
	}
}
