package files

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
)

func TestScan(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	var sid int64
	if err := d.InTx(ctx, func(tx *db.Tx) error { sid, err = s.CreateLocal(ctx, tx, "scan"); return err }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(ctx, sid, "kept.txt", strings.NewReader("data"), 4, 10, ""); err != nil {
		t.Fatal(err)
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	// One file added behind the server's back, one altered without changing size or mtime.
	for p, body := range map[string]string{"added.txt": "new", "kept.txt": "DATA"} {
		if _, err := be.Write(ctx, p, strings.NewReader(body), int64(len(body)), time.Unix(10, 0)); err != nil {
			t.Fatal(err)
		}
	}
	var problems []string
	report := func(p, _ string) { problems = append(problems, p) }
	for i, want := range []ScanStats{{Files: 2, Recorded: 1, Mismatched: 1}, {Files: 2, Mismatched: 1}} {
		got, err := s.Scan(ctx, sid, "", report)
		if err != nil || got != want {
			t.Fatalf("run %d: %+v %v, want %+v", i, got, err, want)
		}
	}
	if len(problems) != 2 || problems[0] != "kept.txt" {
		t.Fatalf("problems %v", problems)
	}
	// A path limits the scan to one file or folder, including ones not indexed yet.
	if err := be.Mkdir(ctx, "sub"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.Write(ctx, "sub/in.txt", strings.NewReader("in"), 2, time.Unix(10, 0)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		want ScanStats
	}{{"/sub/", ScanStats{Files: 1, Recorded: 1}}, {"added.txt", ScanStats{Files: 1}}, {"kept.txt", ScanStats{Files: 1, Mismatched: 1}}} {
		if got, err := s.Scan(ctx, sid, c.path, report); err != nil || got != c.want {
			t.Fatalf("%s: %+v %v, want %+v", c.path, got, err, c.want)
		}
	}
	if _, err := s.Scan(ctx, sid, "missing.txt", report); err == nil {
		t.Fatal("missing path: no error")
	}
}

// A file replaced on disk by a folder of the same name, or the reverse, must be re-indexed, not kept stale.
func TestListingFollowsTypeChange(t *testing.T) {
	for _, toDir := range []bool{true, false} {
		ctx := context.Background()
		s, sid, _ := lifecycleService(t)
		p := filepath.Join(s.DataDir, "home/test/x")
		if toDir {
			putText(t, s, sid, "x", "file")
		} else {
			if _, err := s.Mkdir(ctx, sid, "x"); err != nil {
				t.Fatal(err)
			}
			putText(t, s, sid, "x/photo.raw", "raw")
		}
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
		content := p
		if toDir {
			if err := os.Mkdir(p, 0o755); err != nil {
				t.Fatal(err)
			}
			content = filepath.Join(p, "photo.raw")
		}
		if err := os.WriteFile(content, []byte("replaced"), 0o644); err != nil {
			t.Fatal(err)
		}
		var etag string
		for i := range 3 {
			root, err := s.Get(ctx, sid, "")
			if err != nil {
				t.Fatal(err)
			}
			kids, err := s.Children(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			if len(kids) != 1 || kids[0].IsDir != toDir || kids[0].Size != 8 {
				t.Fatalf("toDir=%v listing %d: %+v", toDir, i, kids)
			}
			if toDir {
				sub, err := s.Children(ctx, kids[0])
				if err != nil || len(sub) != 1 || sub[0].Name != "photo.raw" {
					t.Fatalf("folder content: %+v %v", sub, err)
				}
			} else if _, err := s.Get(ctx, sid, "x/photo.raw"); err == nil {
				t.Fatal("row of the removed folder's child remains")
			}
			if root, err = s.Get(ctx, sid, ""); err != nil {
				t.Fatal(err)
			}
			if root.Size != 8 || i > 0 && root.ETag != etag {
				t.Fatalf("toDir=%v listing %d: root size %d, etag %s, previous %s", toDir, i, root.Size, root.ETag, etag)
			}
			etag = root.ETag
		}
	}
}
