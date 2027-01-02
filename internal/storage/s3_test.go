package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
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
	for p, want := range map[string]string{"": "pre/", "a": "pre/a", "a/b": "pre/a/b", ".kaliumstorage/tmp/x": "pre/.kaliumstorage/tmp/x", "a..b": "pre/a..b"} {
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
	cfg := os.Getenv("KALIUMSTORAGE_TEST_S3")
	if cfg == "" {
		t.Skip("KALIUMSTORAGE_TEST_S3 not set")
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
	if err := b.Mkdir(ctx, ".kaliumstorage"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(ctx, ".kaliumstorage/tmp/x", bytes.NewReader(data), 10, time.Time{}); err != nil {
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
	// Written with a known size, so in one request: a copy must keep its ETag.
	from, err := b.Write(ctx, "one", bytes.NewReader(data), int64(len(data)), mt)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Copy(ctx, "one", "two"); err != nil {
		t.Fatal(err)
	}
	if to, err := b.Stat(ctx, "two"); err != nil || to.ETag != from.ETag {
		t.Fatalf("copy changed the ETag %q: %+v %v", from.ETag, to, err)
	}
}

// fakeS3 opens a backend on a server that answers with h.
func fakeS3(t *testing.T, h http.HandlerFunc) *S3 {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	b, err := NewS3(s3Config{Endpoint: strings.TrimPrefix(srv.URL, "http://"), Bucket: "photos", AccessKey: "a", SecretKey: "b", PathStyle: true, Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestS3MissingBucketIsNotNotExist(t *testing.T) {
	ctx := context.Background()
	for name, body := range map[string]string{"NoSuchBucket": `<Error><Code>NoSuchBucket</Code></Error>`, "proxy": "404 page not found"} {
		t.Run(name, func(t *testing.T) {
			b := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, body)
			})
			check := func(op string, err error) {
				if err == nil || errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: %v, want an error other than fs.ErrNotExist", op, err)
				}
			}
			_, err := b.List(ctx, "")
			check("List root", err)
			_, err = b.List(ctx, "dir")
			check("List dir", err)
			_, err = b.Stat(ctx, "a")
			check("Stat", err)
			_, err = b.Open(ctx, "a")
			check("Open", err)
			check("Remove", b.Remove(ctx, "a"))
		})
	}
}

func TestS3MissingObjectIsNotExist(t *testing.T) {
	ctx := context.Background()
	b := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("list-type") {
			io.WriteString(w, `<ListBucketResult></ListBucketResult>`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
	})
	if _, err := b.Stat(ctx, "a"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat: %v", err)
	}
	if _, err := b.Open(ctx, "a"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open: %v", err)
	}
	if l, err := b.List(ctx, ""); err != nil || len(l) != 0 {
		t.Errorf("List root: %+v %v", l, err)
	}
}

// In a versioned bucket some services answer HEAD of a deleted object with 405 and say that it is a delete marker.
func TestS3DeleteMarker405(t *testing.T) {
	ctx := context.Background()
	server := func(marker bool) *S3 {
		return fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodHead:
				if marker {
					w.Header().Set("x-amz-delete-marker", "true")
				}
				w.WriteHeader(http.StatusMethodNotAllowed)
			case r.URL.Query().Get("prefix") == "dir/":
				io.WriteString(w, `<ListBucketResult><Contents><Key>dir/a</Key></Contents></ListBucketResult>`)
			case !marker && r.URL.Query().Get("prefix") == "gone":
				io.WriteString(w, `<ListBucketResult><Contents><Key>gone</Key></Contents></ListBucketResult>`)
			default:
				io.WriteString(w, `<ListBucketResult></ListBucketResult>`)
			}
		})
	}
	b := server(true)
	if _, err := b.Stat(ctx, "gone"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat: %v", err)
	}
	if err := b.Remove(ctx, "gone"); err != nil {
		t.Errorf("Remove: %v", err)
	}
	if err := b.Copy(ctx, "gone", "to"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Copy: %v", err)
	}
	if i, err := b.Stat(ctx, "dir"); err != nil || !i.IsDir {
		t.Errorf("Stat of a folder: %+v %v", i, err)
	}
	b = server(false)
	_, err := b.Stat(ctx, "gone")
	for op, err := range map[string]error{"Stat": err, "Remove": b.Remove(ctx, "gone")} {
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s without a delete marker: %v, want an error", op, err)
		}
	}
	// A 405 without the delete marker header, on a key that no listing has, is a deleted object too.
	if _, err := server(false).Stat(ctx, "unsaid"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat of an unlisted key: %v", err)
	}
}

func TestListableName(t *testing.T) {
	for n, want := range map[string]bool{"a.txt": true, "dir": true, "": false, ".": false, "..": false, "../x": false, "a/b": false} {
		if listableName(n) != want {
			t.Errorf("listableName(%q) = %v, want %v", n, !want, want)
		}
	}
}

// zeros is an endless reader of zero bytes, for objects too big to hold in memory.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// TestS3CopyOver5GiB covers the server-side copy of an object past S3's single-copy limit. It moves 5 GiB, so it
// runs only when KALIUMSTORAGE_TEST_S3_BIG is set (with KALIUMSTORAGE_TEST_S3).
func TestS3CopyOver5GiB(t *testing.T) {
	cfg := os.Getenv("KALIUMSTORAGE_TEST_S3")
	if cfg == "" || os.Getenv("KALIUMSTORAGE_TEST_S3_BIG") == "" {
		t.Skip("KALIUMSTORAGE_TEST_S3 and KALIUMSTORAGE_TEST_S3_BIG not set")
	}
	var c s3Config
	if err := json.Unmarshal([]byte(cfg), &c); err != nil {
		t.Fatal(err)
	}
	c.Prefix += "/big" + time.Now().Format("150405.000000")
	b, err := NewS3(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	defer b.Remove(ctx, "")
	const size = 5<<30 + 1<<20
	if _, err := b.Write(ctx, "d/big.iso", io.LimitReader(zeros{}, size), size, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Copy(ctx, "d", "c"); err != nil {
		t.Fatalf("copy over 5 GiB: %v", err)
	}
	if i, err := b.Stat(ctx, "c/big.iso"); err != nil || i.Size != size {
		t.Fatalf("copied object: %+v %v", i, err)
	}
}

func TestS3StatETag(t *testing.T) {
	s := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"9E107D9D372BB6826BD81D3542A419D6-2"`)
		w.Header().Set("Content-Length", "5")
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
	})
	info, err := s.Stat(context.Background(), "a")
	if err != nil || info.ETag != "9e107d9d372bb6826bd81d3542a419d6-2" || info.Size != 5 {
		t.Fatalf("%+v, %v", info, err)
	}
}

func TestS3RemoveObjectIsNotRecursive(t *testing.T) {
	var requests []string
	s := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	if err := s.RemoveObject(context.Background(), "a/b"); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || requests[0] != "DELETE /photos/a/b" {
		t.Fatal(requests)
	}
	if err := s.RemoveObject(context.Background(), ""); err == nil || len(requests) != 1 {
		t.Fatal("empty name accepted", err, requests)
	}
}

// A copy in one request keeps the ETag a plain MD5; a multipart copy does not, so it is only for what needs it.
func TestS3CopyRequests(t *testing.T) {
	for name, c := range map[string]struct {
		size            int64
		single, uploads int
		heads           int  // ComposeObject asks for the source itself
		below           bool // the source is a folder, so the size comes from the listing
	}{
		"small":            {5, 1, 0, 1, false},
		"5 GiB":            {5 << 30, 1, 0, 1, false},
		"over":             {5<<30 + 1, 0, 1, 2, false},
		"5 GiB in folder":  {5 << 30, 1, 0, 1, true},
		"over in a folder": {5<<30 + 1, 0, 1, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			var single, uploads, heads int
			s := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch {
				case r.Method == http.MethodHead:
					heads++
					if c.below && r.URL.Path == "/photos/a" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.Header().Set("ETag", `"abc"`)
					w.Header().Set("Content-Length", strconv.FormatInt(c.size, 10))
					w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
				case r.Method == http.MethodGet:
					var object string
					if c.below {
						object = fmt.Sprintf("<Contents><Key>a/x</Key><Size>%d</Size></Contents>", c.size)
					}
					io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated>`+object+`</ListBucketResult>`)
				case r.Method == http.MethodPost && q.Has("uploads"):
					uploads++
					io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>`)
				case r.Method == http.MethodPost:
					io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>photos</Bucket><ETag>"abc-2"</ETag></CompleteMultipartUploadResult>`)
				case r.Method == http.MethodPut && q.Has("partNumber"):
					io.WriteString(w, `<CopyPartResult><ETag>"abc"</ETag></CopyPartResult>`)
				case r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
					single++
					io.WriteString(w, `<CopyObjectResult><ETag>"abc"</ETag></CopyObjectResult>`)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
			})
			var reported int64
			ctx := WithProgress(context.Background(), func(n int64) { reported += n })
			if err := s.Copy(ctx, "a", "b"); err != nil {
				t.Fatal(err)
			}
			if single != c.single || uploads != c.uploads || heads != c.heads || reported != c.size {
				t.Fatalf("%d single copies, %d multipart uploads, %d stats, %d bytes reported", single, uploads, heads, reported)
			}
		})
	}
}

// legacy name, removed in 1.1 (the copy above the single-request limit stays)
func TestS3CopiesLargeObjectsInParts(t *testing.T) {
	cfg := os.Getenv("KALIUMSTORAGE_TEST_S3")
	if cfg == "" {
		t.Skip("KALIUMSTORAGE_TEST_S3 not set")
	}
	var c s3Config
	if err := json.Unmarshal([]byte(cfg), &c); err != nil {
		t.Fatal(err)
	}
	c.Prefix += "/m" + time.Now().Format("150405.000000")
	b, err := NewS3(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	old := maxSingleCopy
	maxSingleCopy = 1 << 20
	defer func() { maxSingleCopy = old }()
	data := bytes.Repeat([]byte("x"), 11<<20)
	if _, err := b.Write(ctx, ".ncc/versions/big", bytes.NewReader(data), int64(len(data)), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := b.CopyObject(ctx, ".ncc/versions/big", ".kaliumstorage/versions/big", int64(len(data))); err != nil {
		t.Fatal(err)
	}
	objects, err := b.Objects(ctx, ".kaliumstorage")
	if err != nil || objects[".kaliumstorage/versions/big"] != int64(len(data)) {
		t.Fatal(objects, err)
	}
	if err := b.DeleteObjects(ctx, []string{".ncc/versions/big", ".kaliumstorage/versions/big"}); err != nil {
		t.Fatal(err)
	}
}
