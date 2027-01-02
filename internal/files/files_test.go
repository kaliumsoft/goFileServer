package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/dbtest"
)

func TestMoveCopyRejectOverlappingTrees(t *testing.T) {
	for _, method := range []string{"MOVE", "COPY"} {
		for _, tc := range []struct{ name, src, dst string }{
			{"file to parent", "docs/sub/note.txt", "docs/sub"},
			{"file to ancestor", "docs/sub/note.txt", "docs"},
			{"directory to parent", "docs/sub", "docs"},
			{"same file", "docs/sub/note.txt", "docs/sub/note.txt"},
			{"same directory", "docs/sub", "docs/sub"},
			{"directory into itself", "docs", "docs/sub/new"},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				dir := t.TempDir()
				d := dbtest.Open(t)
				if err := d.Migrate(ctx); err != nil {
					t.Fatal(err)
				}
				s, err := New(ctx, d, dir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(s.Close)
				var sid int64
				if err := d.InTx(ctx, func(tx *db.Tx) error {
					var err error
					sid, err = s.CreateHome(ctx, tx, "test")
					return err
				}); err != nil {
					t.Fatal(err)
				}
				for _, p := range []string{"docs", "docs/sub"} {
					if _, err := s.Mkdir(ctx, sid, p); err != nil {
						t.Fatal(err)
					}
				}
				for _, p := range []string{"docs/sub/note.txt", "docs/keep.txt"} {
					if _, _, err := s.Put(ctx, sid, p, strings.NewReader(p), int64(len(p)), 0, ""); err != nil {
						t.Fatal(err)
					}
				}
				src, err := s.Get(ctx, sid, tc.src)
				if err != nil {
					t.Fatal(err)
				}
				root, err := s.Get(ctx, sid, "")
				if err != nil {
					t.Fatal(err)
				}
				op := s.Move
				if method == "COPY" {
					op = s.Copy
				}
				if _, _, err := op(ctx, src, tc.dst, true); !errors.Is(err, ErrInvalid) {
					t.Errorf("overlapping %s: got %v, want %v", method, err, ErrInvalid)
				}
				be, err := s.Backend(ctx, sid)
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range []string{"docs/sub/note.txt", "docs/keep.txt"} {
					f, err := be.Open(ctx, p)
					if err != nil {
						t.Fatalf("original file %s lost: %v", p, err)
					}
					b, err := io.ReadAll(f)
					f.Close()
					if err != nil || string(b) != p {
						t.Fatalf("original file %s changed: %q, %v", p, b, err)
					}
				}
				got, err := s.Get(ctx, sid, tc.src)
				if err != nil || *got != *src {
					t.Fatalf("source metadata changed: got %+v, %v; want %+v", got, err, src)
				}
				got, err = s.Get(ctx, sid, "")
				if err != nil || *got != *root {
					t.Fatalf("root metadata changed: got %+v, %v; want %+v", got, err, root)
				}
			})
		}
	}
}

func TestOpenUsesStorageBackend(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var sid int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		sid, err = s.CreateHome(ctx, tx, "test")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(ctx, sid, "note.txt", strings.NewReader("content"), 7, 0, ""); err != nil {
		t.Fatal(err)
	}
	f, err := s.Open(ctx, sid, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil || string(b) != "content" {
		t.Fatalf("content = %q, err = %v", b, err)
	}
}

func TestOpenRecordsSLMAccess(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Observe = true
	var sid int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		sid, err = s.CreateHome(ctx, tx, "test")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(ctx, sid, "note.txt", strings.NewReader("content"), 7, 0, ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		f, err := s.Open(ctx, sid, "note.txt")
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	var reads int
	if err := d.QueryRow(ctx, `SELECT reads FROM slm_access_buckets WHERE file_id = (SELECT id FROM filecache WHERE storage_id = ? AND path = ?)`, sid, "note.txt").Scan(&reads); err != nil {
		t.Fatal(err)
	}
	if reads != 2 {
		t.Fatalf("reads = %d, want 2", reads)
	}
}

func TestOpenFallsBackToNewestVerifiedReplicaWithoutStaleReads(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var source, corrupt, destination int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		source, err = s.CreateLocal(ctx, tx, "source")
		if err != nil {
			return err
		}
		destination, err = s.CreateLocal(ctx, tx, "destination")
		if err != nil {
			return err
		}
		corrupt, err = s.CreateLocal(ctx, tx, "corrupt")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(ctx, source, "note.txt", strings.NewReader("fresh"), 5, 0, ""); err != nil {
		t.Fatal(err)
	}
	dst, err := s.Backend(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Write(ctx, "slm-mirror-fresh", strings.NewReader("fresh"), 5, time.Time{}); err != nil {
		t.Fatal(err)
	}
	bad, err := s.Backend(ctx, corrupt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Write(ctx, "slm-mirror-corrupt", strings.NewReader("wrong!"), 6, time.Time{}); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("fresh"))
	entry, err := s.Get(ctx, source, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (5, ?, ?, 'ready', ?, 'note.txt') RETURNING id`, hex.EncodeToString(digest[:]), entry.MTime, source).Scan(&generation); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
			VALUES (?, ?, 'slm-mirror-corrupt', '', 'replica', 'verified', 1, 'test')`, generation, corrupt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
			VALUES (?, ?, 'slm-mirror-fresh', '', 'replica', 'verified', 1, 'test')`, generation, destination)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	primary, err := s.Backend(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if err := primary.Remove(ctx, "note.txt"); err != nil {
		t.Fatal(err)
	}
	f, err := s.Open(ctx, source, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(content) != "fresh" {
		t.Fatalf("fallback content = %q, err = %v", content, err)
	}
	var corruptState string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies WHERE generation_id = ? AND storage_id = ?`, generation, corrupt).Scan(&corruptState); err != nil || corruptState != "quarantined" {
		t.Fatalf("corrupt replica state = %q, err=%v", corruptState, err)
	}
	// Too big for the cache: the replica is streamed from its storage, not held in memory.
	s.readCache = newReadCache(2)
	large, err := s.Open(ctx, source, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	content, err = io.ReadAll(large)
	large.Close()
	if _, buffered := large.(*memoryFile); buffered || err != nil || string(content) != "fresh" {
		t.Fatalf("large fallback: buffered=%v content=%q err=%v", buffered, content, err)
	}
	// A saved version that is not the indexed one is refused.
	if _, err := d.Exec(ctx, `UPDATE filecache SET mtime = mtime + 1 WHERE storage_id = ? AND path = 'note.txt'`, source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, source, "note.txt"); err == nil {
		t.Fatal("served an older version as the current file")
	}
	if _, err := d.Exec(ctx, `UPDATE filecache SET mtime = mtime - 1 WHERE storage_id = ? AND path = 'note.txt'`, source); err != nil {
		t.Fatal(err)
	}
	// Same size and time but another ETag is another version.
	if _, err := d.Exec(ctx, `UPDATE slm_generations SET source_etag = 'other' WHERE id = ?`, generation); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, source, "note.txt"); err == nil {
		t.Fatal("served a version with another ETag")
	}
	if _, err := d.Exec(ctx, `UPDATE slm_generations SET source_etag = '' WHERE id = ?`, generation); err != nil {
		t.Fatal(err)
	}
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (5, '', ?, 'ready', ?, 'note.txt')`, entry.MTime, source)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, source, "note.txt"); err == nil {
		t.Fatal("used stale replica after newer generation had no verified copy")
	}
}

func TestUserMessageHidesJoinedErrors(t *testing.T) {
	err := errors.Join(&Reason{ErrInvalid, "the source changed during the copy; try again"}, errors.New(`remove C:\data\.ncc\tmp\x: access denied`))
	if m := UserMessage(err); m != "invalid operation: the source changed during the copy; try again" {
		t.Fatalf("message %q", m)
	}
	if UserMessage(errors.New(`open C:\data\x`)) != "" {
		t.Fatal("a plain error became a user message")
	}
}
