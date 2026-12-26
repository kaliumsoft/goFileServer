package vfs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"ncclone/internal/files"
	"ncclone/internal/users"
)

// A listing looks the roots up only under the path locks, and its folder ETag stays the one Stat gives.
func TestListingRootsLookupsAndETag(t *testing.T) {
	f := newFixture(t)
	mount, lost := t.TempDir(), filepath.Join(t.TempDir(), "lost")
	_, err := f.s.Mkdir(f.ctx, f.a, "X")
	f.must(err)
	_, err = f.s.Mkdir(f.ctx, f.a, "X/in")
	f.must(err)
	_, err = f.s.Mkdir(f.ctx, f.b, "own")
	f.must(err)
	_, err = f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read, 0, "")
	f.must(err)
	f.must(f.s.AddMount(f.ctx, "Team", mount, "user", "bob", false, false))

	// The ETag from Children equals the one from Stat, also after a file arrives on disk.
	for p, dir := range map[string]string{
		"own":  filepath.Join(f.s.Files.DataDir, "home", "bob", "own"),
		"":     filepath.Join(f.s.Files.DataDir, "home", "bob"),
		"Team": mount,
		"X/in": filepath.Join(f.s.Files.DataDir, "home", "alice", "X", "in"),
	} {
		var before string
		for _, added := range []bool{false, true} {
			if added {
				f.must(os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0o644))
			}
			n, _, err := f.s.Children(f.ctx, f.b, p)
			f.must(err)
			s, err := f.s.Stat(f.ctx, f.b, p)
			f.must(err)
			if n.Entry.ETag != s.Entry.ETag {
				t.Errorf("%q (file added %v): listing ETag %s, Stat %s", p, added, n.Entry.ETag, s.Entry.ETag)
			}
			if added && n.Entry.ETag == before {
				t.Errorf("%q: ETag did not change with the new file", p)
			}
			before = n.Entry.ETag
		}
	}

	// An unavailable mount warns once per roots lookup, which counts them.
	f.must(f.s.AddMount(f.ctx, "Lost", lost, "user", "bob", false, false))
	_, err = f.d.Exec(f.ctx, `DELETE FROM filecache WHERE storage_id = (SELECT storage_id FROM mounts WHERE mount_point = 'Lost')`)
	f.must(err)
	f.must(os.RemoveAll(lost))
	f.must(os.WriteFile(lost, nil, 0o644))
	fs, err := files.New(f.ctx, f.d, f.s.Files.DataDir) // a restarted server
	f.must(err)
	t.Cleanup(fs.Close)
	f.s = New(fs, &users.Service{DB: f.d, Files: fs})
	lookups := 0
	ctx := WithMountWarnings(context.Background(), func(MountWarning) { lookups++ })
	_, _, err = f.s.Children(ctx, f.b, "own")
	f.must(err)
	if lookups != 2 {
		t.Fatalf("listing looked up the roots %d times, want 2", lookups)
	}
}
