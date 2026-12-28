package vfs

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ncclone/internal/files"
	"ncclone/internal/users"
)

func (f *fixture) search(u *users.User, term string) []string {
	f.t.Helper()
	nodes, more, err := f.s.Search(f.ctx, u, term, 0, 100)
	f.must(err)
	if more {
		f.t.Fatalf("search %q: more than 100 results", term)
	}
	paths := []string{}
	for _, n := range nodes {
		paths = append(paths, n.ViewPath)
	}
	slices.Sort(paths)
	return paths
}

func (f *fixture) found(u *users.User, term string, want ...string) {
	f.t.Helper()
	if got := f.search(u, term); !slices.Equal(got, want) {
		f.t.Errorf("%s searched %q: got %q, want %q", u.Username, term, got, want)
	}
}

func (f *fixture) put(u *users.User, p string, mtime int64) {
	f.t.Helper()
	_, _, err := f.s.Put(f.ctx, u, p, strings.NewReader("x"), 1, mtime, "", Conditions{})
	f.must(err)
}

func TestSearchShowsOnlyWhatTheUserSees(t *testing.T) {
	f := newFixture(t)
	f.setup() // alice: X/in.txt and secret.txt
	_, err := f.s.Mkdir(f.ctx, f.a, "X/old")
	f.must(err)
	f.put(f.a, "X/old/gone.txt", 4_000_000_000) // newer than all others
	f.must(f.s.Delete(f.ctx, f.a, "X/old", Conditions{}))
	f.found(f.a, ".TXT", "X/in.txt", "secret.txt")
	// The index lists the trash under .ncc. It must not take places on a page either.
	if nodes, more, err := f.s.Search(f.ctx, f.a, "txt", 0, 1); err != nil || !more || len(nodes) != 1 {
		t.Fatalf("first page of 1: %d results, more %v, %v", len(nodes), more, err)
	}
	f.found(f.a, "ncc")
	f.found(f.b, "txt")

	f.share("user", f.b.ID, nil, int(Read), 0)
	f.put(f.b, "own.txt", 0)
	f.found(f.b, "txt", "X/in.txt", "own.txt")
	f.found(f.b, "x", "X", "X/in.txt", "own.txt")
	f.found(f.c, "txt")
	if _, err := f.d.Exec(f.ctx, `UPDATE users SET disabled = TRUE WHERE id = ?`, f.b.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.Search(f.ctx, f.b, "txt", 0, 10); err != ErrForbidden {
		t.Fatalf("disabled user searched: %v", err)
	}
}

func TestSearchFollowsMounts(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	for _, p := range []string{"outside-plan.txt", "team/plan.txt", "team/sub/covered-plan.txt", "team/sub/inner-plan.txt", "inner/inner-plan.txt"} {
		f.must(os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755))
		f.must(os.WriteFile(filepath.Join(dir, p), []byte("x"), 0o644))
	}
	scan := func(u *users.User, folders ...string) { // files put on the disk directly are found once their folder was listed
		t.Helper()
		for _, p := range folders {
			_, _, err := f.s.Children(f.ctx, u, p)
			f.must(err)
		}
	}
	_, err := f.s.Mkdir(f.ctx, f.c, "Team")
	f.must(err)
	f.put(f.c, "Team/plan.txt", 0)
	f.must(f.s.AddMount(f.ctx, "Team", filepath.Join(dir, "team"), "all", "", false, false))
	scan(f.b, "Team", "Team/sub")
	f.found(f.b, "plan", "Team/plan.txt", "Team/sub/covered-plan.txt", "Team/sub/inner-plan.txt")
	f.must(f.s.AddMount(f.ctx, "Team/sub", filepath.Join(dir, "inner"), "user", "bob", false, false))
	scan(f.b, "Team/sub")
	f.found(f.b, "plan", "Team/plan.txt", "Team/sub/inner-plan.txt")
	f.found(f.a, "plan", "Team/plan.txt", "Team/sub/covered-plan.txt", "Team/sub/inner-plan.txt")

	// carol's own folder keeps its name, so the mount got another one.
	f.found(f.c, "plan", "Team (2)/plan.txt", "Team (2)/sub/covered-plan.txt", "Team (2)/sub/inner-plan.txt", "Team/plan.txt")
	f.found(f.c, "(2)", "Team (2)")

	// A mount that cannot be opened leaves the rest searchable.
	lost := filepath.Join(dir, "lost")
	f.must(f.s.AddMount(f.ctx, "Lost", lost, "user", "bob", false, false))
	_, err = f.d.Exec(f.ctx, `DELETE FROM filecache WHERE storage_id = (SELECT storage_id FROM mounts WHERE mount_point = 'Lost')`)
	f.must(err)
	f.must(os.RemoveAll(lost))
	f.must(os.WriteFile(lost, nil, 0o644))
	fs, err := files.New(f.ctx, f.d, f.s.Files.DataDir) // a restarted server
	f.must(err)
	t.Cleanup(fs.Close)
	f.s = New(fs, &users.Service{DB: f.d, Files: fs})
	if _, err := f.s.Stat(f.ctx, f.b, "Team"); err == nil {
		t.Fatal("the lost mount does not break other calls, so this test checks nothing")
	}
	f.found(f.b, "plan", "Team/plan.txt", "Team/sub/inner-plan.txt")
}

func TestSearchSkipsSLMVolumes(t *testing.T) {
	f := newFixture(t)
	if _, err := f.d.Exec(f.ctx, `UPDATE users SET is_admin = TRUE WHERE id = ?`, f.a.ID); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, p := range []string{"media/plan.txt", "media/backup/covered-plan.txt", "volume/slm-plan.txt"} {
		f.must(os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755))
		f.must(os.WriteFile(filepath.Join(dir, p), []byte("x"), 0o644))
	}
	f.must(f.s.AddMount(f.ctx, "Media", filepath.Join(dir, "media"), "all", "", false, false))
	for _, p := range []string{"Media", "Media/backup"} {
		_, _, err := f.s.Children(f.ctx, f.a, p)
		f.must(err)
	}
	f.must(f.s.AddMount(f.ctx, "Media/backup", filepath.Join(dir, "volume"), "all", "", false, true))
	if f.visible(f.a, "Media/backup/slm-plan.txt") {
		t.Fatal("the administrator sees the volume")
	}
	// The hidden volume covers nothing: the administrator finds what everyone else does.
	f.found(f.a, "plan", "Media/backup/covered-plan.txt", "Media/plan.txt")
	f.found(f.b, "plan", "Media/backup/covered-plan.txt", "Media/plan.txt")
	if _, err := f.d.Exec(f.ctx, `UPDATE storages SET slm_only = FALSE`); err != nil {
		t.Fatal(err)
	}
	if !f.visible(f.a, "Media/backup/slm-plan.txt") { // opening it also indexes it
		t.Fatal("an unhidden volume is not visible")
	}
	f.found(f.a, "plan", "Media/backup/slm-plan.txt", "Media/plan.txt")
	f.found(f.a, "backup", "Media/backup")
}

func TestSearchComparesNames(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"ÜBERSICHT Año.txt", "100%_done.txt", "100 done.txt", `ab.txt`} {
		f.put(f.a, name, 0)
	}
	_, err := f.s.Mkdir(f.ctx, f.a, "done")
	f.must(err)
	f.put(f.a, "done/other.txt", 0)
	f.found(f.a, "übersicht", "ÜBERSICHT Año.txt")
	f.found(f.a, "AÑO", "ÜBERSICHT Año.txt")
	f.found(f.a, "ç")
	mac := "Cafe\u0301 list.txt" // a Mac stores é as two characters
	f.put(f.a, mac, 0)
	f.found(f.a, "CAFÉ", mac)
	f.found(f.a, "cafe\u0301 l", mac)
	f.found(f.a, "an\u0303o", "ÜBERSICHT Año.txt")
	f.found(f.a, "%", "100%_done.txt")
	f.found(f.a, "_", "100%_done.txt")
	f.found(f.a, `\`)
	f.found(f.a, "a\x00b")
	f.found(f.a, "\xff")
	f.found(f.a, "done", "100 done.txt", "100%_done.txt", "done") // the name counts, not the folder's
	f.found(f.a, "")
	f.found(f.a, strings.Repeat("a", 300))
}

func TestSearchPages(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.share("user", f.b.ID, nil, int(All), 0)
	for i, p := range []string{"X/n1", "n2", "X/n3", "n4", "n5", "n6", "n7", "n8"} { // newest last, partly in alice's share
		f.put(f.b, p, int64(1_700_000_000+i))
	}
	var got []string
	for skip := 0; ; skip += 2 {
		if skip > 10 {
			t.Fatal("the pages do not end")
		}
		nodes, more, err := f.s.Search(f.ctx, f.b, "n", skip, 2)
		f.must(err)
		for _, n := range nodes {
			if n.ViewPath != "X/in.txt" {
				got = append(got, n.ViewPath)
			}
		}
		if !more {
			break
		}
		if len(nodes) != 2 {
			t.Fatalf("page at %d has %d results and claims more", skip, len(nodes))
		}
	}
	if want := []string{"n8", "n7", "n6", "n5", "n4", "X/n3", "n2", "X/n1"}; !slices.Equal(got, want) {
		t.Fatalf("pages: got %q, want %q", got, want)
	}
	if nodes, more, err := f.s.Search(f.ctx, f.b, "n", 100, 2); err != nil || more || len(nodes) != 0 {
		t.Fatalf("past the end: %d results, more %v, %v", len(nodes), more, err)
	}
}
