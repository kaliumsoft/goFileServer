package vfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/users"
)

// Listing the incoming shares must not cost one query per share.
func TestQueriesDoNotGrowWithShares(t *testing.T) {
	f := newFixture(t)
	counts := map[int][3]uint64{}
	made := 0
	for _, n := range []int{0, 10, 50} {
		for ; made < n; made++ {
			name := fmt.Sprintf("s%d", made)
			_, err := f.s.Mkdir(f.ctx, f.a, name)
			f.must(err)
			_, err = f.s.CreateShare(f.ctx, f.a, name, "user", "bob", Read, 0, "")
			f.must(err)
		}
		db.TakeLatency()
		_, err := f.s.Stat(f.ctx, f.b, "")
		f.must(err)
		stat := db.TakeLatency()
		_, _, err = f.s.Children(f.ctx, f.b, "")
		f.must(err)
		list := db.TakeLatency()
		_, _, err = f.s.Put(f.ctx, f.b, fmt.Sprintf("n%d.raw", n), strings.NewReader("x"), 1, 0, "", Conditions{})
		f.must(err)
		upload := db.TakeLatency()
		counts[n] = [3]uint64{stat.Count(), list.Count(), upload.Count()}
		t.Logf("%d shares received: stat %d, listing %d, upload %d queries", n, stat.Count(), list.Count(), upload.Count())
	}
	if counts[10] != counts[50] {
		t.Fatalf("queries grow with the shares received (stat, listing, upload): %v with 10, %v with 50", counts[10], counts[50])
	}
}

// A file dropped into the home from outside has no index row but must keep its name.
func TestShareCannotShadowUnindexedFile(t *testing.T) {
	f := newFixture(t)
	f.setup()
	_, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", All, 0, "")
	f.must(err)
	f.must(os.WriteFile(filepath.Join(f.s.Files.DataDir, "home", "bob", "X"), []byte("own"), 0o644))
	if !f.visible(f.b, "X (2)/in.txt") {
		t.Fatal("share not mounted under a free name")
	}
	if n, err := f.s.Stat(f.ctx, f.b, "X"); err != nil || n.Entry.IsDir || n.ShareID != 0 {
		t.Fatalf("own file hidden by the share: %+v, %v", n, err)
	}
}

func TestSharesWithTheSameNameGetDifferentNames(t *testing.T) {
	f := newFixture(t)
	for _, owner := range []*users.User{f.a, f.c} {
		_, err := f.s.Mkdir(f.ctx, owner, "X")
		f.must(err)
		_, err = f.s.CreateShare(f.ctx, owner, "X", "user", "bob", Read, 0, "")
		f.must(err)
	}
	first, err := f.s.Stat(f.ctx, f.b, "X")
	f.must(err)
	second, err := f.s.Stat(f.ctx, f.b, "X (2)")
	f.must(err)
	if first.ShareID == 0 || second.ShareID == 0 || first.ShareID == second.ShareID {
		t.Fatalf("shares not told apart: %d and %d", first.ShareID, second.ShareID)
	}
}

// The row of a trashed file stays, so the share of it must still be left out.
func TestShareOfATrashedFolderIsLeftOut(t *testing.T) {
	f := newFixture(t)
	f.setup()
	_, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", All, 0, "")
	f.must(err)
	f.must(f.s.Delete(f.ctx, f.a, "X", Conditions{}))
	_, nodes, err := f.s.Children(f.ctx, f.b, "")
	f.must(err)
	if len(nodes) != 0 {
		t.Fatalf("trashed share listed: %s", nodes[0].ViewPath)
	}
}
