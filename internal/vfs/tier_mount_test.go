package vfs

import (
	"errors"
	"strings"
	"testing"

	"ncclone/internal/files"
)

func TestStorageUseIsFixedWhileTiered(t *testing.T) {
	f := newFixture(t)
	ctx, s := f.ctx, f.s
	dir := t.TempDir()
	if err := s.AddMount(ctx, "tier", dir, "all", "", false, true); err != nil {
		t.Fatal(err)
	}
	ms, err := s.Mounts(ctx)
	if err != nil || len(ms) != 1 {
		t.Fatalf("%v, %v", ms, err)
	}
	m := ms[0]
	var gen int64
	if err := s.Files.DB.QueryRow(ctx, `INSERT INTO slm_generations(size,sha256,created_at,state) VALUES (1,'x',0,'ready') RETURNING id`).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Files.DB.Exec(ctx, `INSERT INTO slm_copies(generation_id,storage_id,object_key,object_version,role,state) VALUES (?,?,'k','','tier','verified')`, gen, m.StorageID); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateMount(ctx, m.ID, "tier", m.Path, "all", "", false, false); !errors.Is(err, ErrInvalidMount) {
		t.Fatalf("mark removed: %v", err)
	}
	if err := s.UpdateMount(ctx, m.ID, "renamed", m.Path, "all", "", false, true); err != nil {
		t.Fatalf("other edits: %v", err)
	}
}

// The copies of a mirror are laid out as folders, so opening its storage to users would show them everyone's files.
func TestMirrorStorageStaysHiddenWhileItHoldsCopies(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.AddMount(f.ctx, "backup", t.TempDir(), "all", "", false, true))
	ms, err := f.s.Mounts(f.ctx)
	f.must(err)
	m := ms[0]
	var gen int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO slm_generations(size,sha256,created_at,state) VALUES (1,'x',0,'ready') RETURNING id`).Scan(&gen))
	_, err = f.d.Exec(f.ctx, `INSERT INTO slm_copies(generation_id,storage_id,object_key,object_version,role,state) VALUES (?,?,'home/alice/a.txt','','replica','verified')`, gen, m.StorageID)
	f.must(err)
	open := func() error { return f.s.UpdateMount(f.ctx, m.ID, "backup", m.Path, "all", "", false, false) }
	if err := open(); !errors.Is(err, ErrInvalidMount) || !strings.Contains(files.UserMessage(err), "must stay hidden from users") {
		t.Fatalf("mirror copies opened to users: %v", err)
	}
	f.must(f.s.UpdateMount(f.ctx, m.ID, "renamed", m.Path, "all", "", false, true)) // other edits
	_, err = f.d.Exec(f.ctx, `DELETE FROM slm_copies`)                              // as "Break and keep mirrored files" does
	f.must(err)
	f.must(open())
}
