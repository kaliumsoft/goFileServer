package vfs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

func (f *fixture) put(u *users.User, p string, mtime int64) {
	f.t.Helper()
	_, _, err := f.s.Put(f.ctx, u, p, strings.NewReader("x"), 1, mtime, "", Conditions{})
	f.must(err)
}

// photos gives alice Photos/1.raw, Photos/2.raw, Other/3.raw and the file "new".
func photos(t *testing.T) *fixture {
	f := newFixture(t)
	for _, d := range []string{"Photos", "Other"} {
		_, err := f.s.Mkdir(f.ctx, f.a, d)
		f.must(err)
	}
	for _, p := range []string{"Photos/1.raw", "Photos/2.raw", "Other/3.raw", "new"} {
		f.put(f.a, p, 0)
	}
	return f
}

func (f *fixture) exists(want bool, paths ...string) {
	f.t.Helper()
	for _, p := range paths {
		_, err := f.s.Stat(f.ctx, f.a, p)
		if err != nil && !errors.Is(err, files.ErrNotExist) {
			f.t.Fatal(err)
		}
		if (err == nil) != want {
			f.t.Errorf("%s exists: %v, want %v", p, err == nil, want)
		}
	}
}

func (f *fixture) trashed(want ...string) []files.TrashEntry {
	f.t.Helper()
	items, err := f.s.TrashItems(f.ctx, f.a)
	f.must(err)
	var got []string
	for _, i := range items {
		got = append(got, i.ViewPath)
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("trash holds %q, want %q", got, want)
	}
	return items
}

func TestOverwriteSendsReplacedItemToTrash(t *testing.T) {
	for _, c := range []struct {
		name, src, dst string
		move           bool
		// inside is what the replaced item held; arrived is what the source puts in its place.
		inside, arrived []string
	}{
		{"file moved onto folder", "new", "Photos", true, []string{"Photos/1.raw", "Photos/2.raw"}, []string{"Photos"}},
		{"folder copied onto folder", "Other", "Photos", false, []string{"Photos/1.raw", "Photos/2.raw"}, []string{"Photos/3.raw", "Other/3.raw"}},
		{"folder moved onto file", "Other", "new", true, []string{"new"}, []string{"new/3.raw"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := photos(t)
			transfer := f.s.Copy
			if c.move {
				transfer = f.s.Move
			}
			_, created, err := transfer(f.ctx, f.a, c.src, c.dst, true, Conditions{})
			f.must(err)
			if created {
				t.Error("created is true although an item was replaced")
			}
			f.exists(true, c.arrived...)
			replaced := f.trashed(c.dst)[0]
			f.must(f.s.Delete(f.ctx, f.a, c.dst, Conditions{}))
			_, err = f.s.RestoreTrash(f.ctx, f.a, replaced.ID)
			f.must(err)
			f.exists(true, c.inside...)
		})
	}
}

func TestOverwriteOfNestedPathChangesNothing(t *testing.T) {
	f := photos(t)
	_, err := f.s.Mkdir(f.ctx, f.a, "Photos/a")
	f.must(err)
	for _, c := range [][2]string{{"Photos/a", "Photos"}, {"Photos/1.raw", "Photos"}, {"Photos", "Photos/a"}, {"Photos", "Photos"}} {
		for _, transfer := range []func(context.Context, *users.User, string, string, bool, Conditions) (*Node, bool, error){f.s.Move, f.s.Copy} {
			if _, _, err := transfer(f.ctx, f.a, c[0], c[1], true, Conditions{}); !errors.Is(err, files.ErrInvalid) {
				t.Errorf("%s onto %s: %v, want ErrInvalid", c[0], c[1], err)
			}
			f.exists(true, "Photos/a", "Photos/1.raw", "Photos/2.raw")
			f.trashed()
		}
	}
}

func TestOverwriteOfFolderHoldingMountIsRefused(t *testing.T) {
	f := photos(t)
	f.must(f.s.AddMount(f.ctx, "Photos/mnt", t.TempDir(), "all", "", false, false))
	if _, _, err := f.s.Move(f.ctx, f.a, "new", "Photos", true, Conditions{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v, want ErrForbidden", err)
	}
	f.exists(true, "new", "Photos/1.raw", "Photos/mnt")
	f.trashed()
}

func TestFailedOverwriteBringsFolderBack(t *testing.T) {
	f := photos(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	// The request goes away once the bytes are copied, so the transfer fails after the folder was set aside.
	ctx = files.WithTransferProgress(ctx, func(_, _ int64, total bool) {
		if !total {
			cancel()
		}
	})
	if _, _, err := f.s.Copy(ctx, f.a, "Other", "Photos", true, Conditions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	f.exists(true, "Photos/1.raw", "Photos/2.raw", "Other/3.raw")
	f.exists(false, "Photos/3.raw")
	f.trashed()
}
