package vfs

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A folder without a date, as on S3, takes the date the mount was added.
func TestUndatedFolderTakesMountDate(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	f.must(os.Mkdir(sub, 0o755))
	f.must(os.Chtimes(sub, time.Unix(0, 0), time.Unix(0, 0)))
	before := time.Now().Unix()
	f.must(f.s.AddMount(f.ctx, "Team", dir, "all", "", false, false))
	for _, p := range []string{"Team", "Team/sub"} {
		_, kids, err := f.s.Children(f.ctx, f.a, "Team")
		f.must(err)
		n, err := f.s.Stat(f.ctx, f.a, p)
		f.must(err)
		if len(kids) != 1 || n.Entry.MTime <= 0 {
			t.Errorf("%s: date %d, mount added %d", p, n.Entry.MTime, before)
		}
	}
}
