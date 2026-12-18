package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"testing"
	"time"
)

func TestS3PathMapping(t *testing.T) {
	s := &S3{prefix: "pre/"}
	for _, bad := range []string{"/a", "..", "a/../b", "a/.."} {
		if _, err := s.key(bad); err == nil {
			t.Errorf("key(%q) should fail", bad)
		}
	}
	for p, want := range map[string]string{"": "pre/", "a": "pre/a", "a/b": "pre/a/b", ".ncc/tmp/x": "pre/.ncc/tmp/x", "a..b": "pre/a..b"} {
		if k, err := s.key(p); err != nil || k != want && p != "" {
			t.Errorf("key(%q)=%q,%v want %q", p, k, err, want)
		}
	}
	if d, _ := s.dirPrefix(""); d != "pre/" {
		t.Errorf("root dirPrefix=%q", d)
	}
	if d, _ := s.dirPrefix("a/b"); d != "pre/a/b/" {
		t.Errorf("dirPrefix=%q", d)
	}
	if _, err := NewS3(s3Config{Endpoint: "x"}); err == nil {
		t.Error("missing bucket should fail")
	}
	if _, err := NewS3(s3Config{Endpoint: "x", Bucket: "b", Prefix: "../x"}); err == nil {
		t.Error("bad prefix should fail")
	}
}

func TestS3Live(t *testing.T) {
	cfg := os.Getenv("NCCLONE_TEST_S3")
	if cfg == "" {
		t.Skip("NCCLONE_TEST_S3 not set")
	}
	var c s3Config
	if err := json.Unmarshal([]byte(cfg), &c); err != nil {
		t.Fatal(err)
	}
	c.Prefix += "/t" + time.Now().Format("150405.000000")
	b, err := NewS3(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	defer b.Remove(ctx, "")

	if _, err := b.Stat(ctx, "nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat missing: %v", err)
	}
	if _, err := b.Open(ctx, "nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("open missing: %v", err)
	}
	mt := time.Unix(1700000000, 0)
	data := []byte("0123456789")
	// The backend's own time, not the client's: a listing on AWS can only report that one.
	if i, err := b.Write(ctx, "d/sub/f.txt", bytes.NewReader(data), -1, mt); err != nil || i.Size != 10 || time.Since(i.MTime) > time.Minute {
		t.Fatalf("write: %+v %v", i, err)
	}
	if i, err := b.Stat(ctx, "d"); err != nil || !i.IsDir {
		t.Fatalf("implied dir: %+v %v", i, err)
	}
	if err := b.Mkdir(ctx, ".ncc"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(ctx, ".ncc/tmp/x", bytes.NewReader(data), 10, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if l, err := b.List(ctx, ""); err != nil || len(l) != 1 || l[0].Name != "d" || !l[0].IsDir {
		t.Fatalf("list root: %+v %v", l, err)
	}
	f, err := b.Open(ctx, "d/sub/f.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.Seek(5, io.SeekStart)
	got, _ := io.ReadAll(f)
	f.Close()
	if string(got) != "56789" {
		t.Fatalf("seek read %q", got)
	}
	if err := b.Copy(ctx, "d", "c"); err != nil {
		t.Fatal(err)
	}
	if i, err := b.Stat(ctx, "c/sub/f.txt"); err != nil || i.Size != 10 || time.Since(i.MTime) > time.Minute {
		t.Fatalf("copy: %+v %v", i, err)
	}
	if err := b.Rename(ctx, "c", "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(ctx, "c"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("renamed source remains: %v", err)
	}
	if _, err := b.Stat(ctx, "r/sub/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err := b.Remove(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(ctx, "r"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("remove: %v", err)
	}
	if _, err := b.Stat(ctx, "d/sub/f.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestListableName(t *testing.T) {
	for n, want := range map[string]bool{"a.txt": true, "dir": true, "": false, ".": false, "..": false, "../x": false, "a/b": false} {
		if listableName(n) != want {
			t.Errorf("listableName(%q) = %v, want %v", n, !want, want)
		}
	}
}
