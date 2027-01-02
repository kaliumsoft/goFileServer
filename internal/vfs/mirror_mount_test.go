package vfs

import (
	"errors"
	"strings"
	"testing"

	"kaliumstorage/internal/files"
)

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
