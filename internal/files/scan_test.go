package files

import (
	"bytes"
	"context"
	"os"
	"path/filepath"

	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/storage"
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

// openHook runs during() once, after the opened file has been read, as a save during a rescan would.
type openHook struct {
	storage.Backend
	during func()
}

func (h *openHook) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	f, err := h.Backend.Open(ctx, p)
	if err != nil || h.during == nil {
		return f, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	during := h.during
	h.during = nil
	during()
	return memFile{bytes.NewReader(b)}, err
}

type memFile struct{ *bytes.Reader }

func (memFile) Close() error { return nil }

func TestRescanHashAndConcurrentSave(t *testing.T) {
	for _, save := range []string{"", "saved by user"} {
		t.Run("save="+save, func(t *testing.T) {
			ctx := context.Background()
			s, sid, _ := lifecycleService(t)
			e := putText(t, s, sid, "a.raw", "one")
			want := "edited outside"
			if err := os.WriteFile(filepath.Join(s.DataDir, "home/test/a.raw"), []byte(want), 0o644); err != nil {
				t.Fatal(err)
			}
			be, err := s.Backend(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			hook := &openHook{Backend: be}
			if save != "" {
				want = save
				hook.during = func() { putText(t, s, sid, "a.raw", save) }
			}
			s.backends[sid] = hook
			if _, err := s.Rescan(ctx, sid); err != nil {
				t.Fatal(err)
			}
			s.backends[sid] = be
			var got string
			if err := s.DB.QueryRow(ctx, `SELECT sha256 FROM filecache WHERE id = ?`, e.ID).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if sum := sha256.Sum256([]byte(want)); got != hex.EncodeToString(sum[:]) {
				t.Errorf("recorded sha256 %q is not that of %q", got, want)
			}
			st, err := s.Scan(ctx, sid, "", func(p, problem string) { t.Log(p, problem) })
			if err != nil || st.Mismatched != 0 {
				t.Errorf("scan after rescan: %+v %v", st, err)
			}
		})
	}
}

// Integrity scans retain the original hash even when damaged bytes change size or modification time.
func TestScanPreservesHashAfterMetadataChange(t *testing.T) {
	for _, sub := range []string{"", "photo.raw"} {
		for _, change := range []struct {
			name, body string
			mtime      int64
		}{
			{"size", "bad", 1700000000},
			{"mtime", "damaged!", 1700000010},
			{"both", "bad", 1700000010},
		} {
			t.Run(sub+"/"+change.name, func(t *testing.T) {
				ctx := t.Context()
				s, sid, _ := lifecycleService(t)
				e := putText(t, s, sid, "photo.raw", "original")
				var before string
				mustDo(t, s.DB.QueryRow(ctx, "SELECT sha256 FROM filecache WHERE id=?", e.ID).Scan(&before))
				be, err := s.Backend(ctx, sid)
				mustDo(t, err)
				_, err = be.Write(ctx, "photo.raw", strings.NewReader(change.body), int64(len(change.body)), time.Unix(change.mtime, 0))
				mustDo(t, err)
				for range 2 {
					reports := 0
					st, err := s.Scan(ctx, sid, sub, func(p, problem string) {
						reports++
						if p != "photo.raw" || !strings.Contains(problem, "sha256 mismatch") {
							t.Errorf("unexpected report: %s: %s", p, problem)
						}
					})
					mustDo(t, err)
					var after string
					mustDo(t, s.DB.QueryRow(ctx, "SELECT sha256 FROM filecache WHERE id=?", e.ID).Scan(&after))
					if st != (ScanStats{Files: 1, Mismatched: 1}) || reports != 1 || after != before {
						t.Fatalf("scan=%+v reports=%d hash=%s, want original %s", st, reports, after, before)
					}
				}
			})
		}
	}
}
