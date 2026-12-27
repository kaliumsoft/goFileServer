package slm

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// etagStore makes a local folder look like an object store that returns ETags and counts the downloads.
// mode "" has a plain MD5 after a server-side copy, "cubbit" keeps the multipart ETag, "misleading" returns something
// that looks like an MD5 and is not one, as with KMS encryption, and "reparted" gives a copy a multipart ETag of its
// own.
type etagStore struct {
	storage.Backend
	mode                  string
	tags                  map[string]string // multipart ETags
	parts                 map[int][]byte
	sent                  []int // part numbers uploaded
	opens                 int
	spoilWrite, spoilCopy bool // store other bytes of the same size
	failPart              int
	failStat              bool // the first Stat after CompleteMultipart fails
	seekable              bool // Write got a reader that can seek
	statFails             bool
}

// useStore puts an etagStore under destA, below the view of moved files that files.Service wraps around it.
func (f mirrorFixture) useStore(t *testing.T, mode string) *etagStore {
	t.Helper()
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	s := &etagStore{Backend: files.Raw(b), mode: mode, tags: map[string]string{}, parts: map[int][]byte{}}
	// The view cannot be given another backend from here, and only a test needs that.
	v := reflect.ValueOf(b).Elem().FieldByName("Backend")
	reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem().Set(reflect.ValueOf(s))
	return s
}

func multipartTag(parts ...[]byte) string {
	var sums []byte
	for _, p := range parts {
		sum := md5.Sum(p)
		sums = append(sums, sum[:]...)
	}
	return fmt.Sprintf("%x-%d", md5.Sum(sums), len(parts))
}

func (s *etagStore) Stat(ctx context.Context, p string) (storage.Info, error) {
	if s.statFails {
		s.statFails = false
		return storage.Info{}, errors.New("connection lost")
	}
	info, err := s.Backend.Stat(ctx, p)
	if err != nil || info.IsDir {
		return info, err
	}
	r, err := s.Backend.Open(ctx, p)
	if err != nil {
		return info, err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	switch {
	case s.mode == "misleading":
		info.ETag = fmt.Sprintf("%x", md5.Sum(append(data, 'k')))
	case s.tags[p] != "":
		info.ETag = s.tags[p]
	default:
		info.ETag = fmt.Sprintf("%x", md5.Sum(data))
	}
	return info, err
}

func (s *etagStore) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	s.opens++
	return s.Backend.Open(ctx, p)
}

func (s *etagStore) put(ctx context.Context, p string, data []byte) error {
	if err := mkdirParents(ctx, s.Backend, p); err != nil {
		return err
	}
	delete(s.tags, p)
	_, err := s.Backend.Write(ctx, p, bytes.NewReader(data), int64(len(data)), time.Time{})
	return err
}

func (s *etagStore) Write(ctx context.Context, p string, r io.Reader, _ int64, _ time.Time) (storage.Info, error) {
	_, s.seekable = r.(io.Seeker)
	data, err := io.ReadAll(r)
	if err != nil {
		return storage.Info{}, err
	}
	if s.spoilWrite {
		data[0]++
	}
	if err := s.put(ctx, p, data); err != nil {
		return storage.Info{}, err
	}
	return s.Stat(ctx, p)
}

func (s *etagStore) BeginMultipart(context.Context, string) (string, error) { return "u", nil }

func (s *etagStore) UploadPart(_ context.Context, _, _ string, n int, r io.Reader, _ int64, _ string) (string, error) {
	if n == s.failPart {
		s.failPart = 0
		return "", errors.New("connection lost")
	}
	data, err := io.ReadAll(r)
	s.parts[n] = data
	s.sent = append(s.sent, n)
	return "e", err
}

func (s *etagStore) CompleteMultipart(ctx context.Context, p, _ string, parts []storage.MultipartPart) error {
	var all []byte
	var data [][]byte
	for _, part := range parts {
		all = append(all, s.parts[part.Number]...)
		data = append(data, s.parts[part.Number])
	}
	if s.spoilWrite {
		all[0]++
		data[0] = all[:len(data[0])]
	}
	err := s.put(ctx, p, all)
	s.tags[p] = multipartTag(data...)
	s.statFails, s.failStat = s.failStat, false
	return err
}

func (s *etagStore) AbortMultipart(context.Context, string, string) error { return nil }

func (s *etagStore) Copy(ctx context.Context, from, to string) error {
	r, err := s.Backend.Open(ctx, from)
	if err != nil {
		return err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	tag := s.tags[from]
	if s.spoilCopy {
		s.spoilCopy = false
		data[0]++
		tag = ""
	}
	if err := s.put(ctx, to, data); err != nil {
		return err
	}
	if s.mode == "cubbit" && tag != "" {
		s.tags[to] = tag
	}
	if s.mode == "reparted" {
		s.tags[to] = multipartTag(data)
	}
	return nil
}

func (s *etagStore) List(ctx context.Context, p string) ([]storage.Info, error) {
	return remote{Backend: s.Backend}.List(ctx, p)
}

var large = strings.Repeat("0123456789abcdef", 1<<20) + "tail" // two parts

func (f reuseFixture) run(t *testing.T, w Worker) error {
	t.Helper()
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_jobs SET next_run=0"); err != nil {
		t.Fatal(err)
	}
	ok, err := w.RunOnce(f.ctx, "test")
	if !ok {
		t.Fatal("no job", err)
	}
	return err
}

// wantVerified checks the one record, the recorded hash of body and the downloads so far.
func (f reuseFixture) wantVerified(t *testing.T, s *etagStore, body, method string, opens int) {
	t.Helper()
	var got, state, sha string
	if err := f.d.QueryRow(f.ctx, "SELECT c.method,c.state,g.sha256 FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id").Scan(&got, &state, &sha); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte(body))); got != method || state != "verified" || sha != want || s.opens != opens {
		t.Fatalf("method %s, state %s, sha %s (want %s), %d downloads; want %s and %d", got, state, sha, want, s.opens, method, opens)
	}
}

func (f reuseFixture) wantNothing(t *testing.T) {
	t.Helper()
	if n := f.verifiedCopies(t, f.destA); n != 0 {
		t.Fatalf("%d copies recorded", n)
	}
	if _, err := os.Stat(filepath.Join(f.dir, f.key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("object at the final name", err)
	}
}

func (f reuseFixture) wantNoVersions(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.dir, ".versions")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(".versions", err)
	}
}

func TestETagVerifiesUpload(t *testing.T) {
	for name, c := range map[string]struct {
		mode, body, method string
		opens              int
	}{
		"small":            {"", "hello", "etag-md5", 0},
		"multipart":        {"", large, "etag-md5", 0},
		"cubbit small":     {"cubbit", "hello", "etag-md5", 0},
		"cubbit multipart": {"cubbit", large, "etag-md5", 0},
		"misleading":       {"misleading", "hello", "sha256-readback", 1},
		"misleading large": {"misleading", large, "sha256-readback", 1},
		"copy reparted":    {"reparted", "hello", "sha256-readback", 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", c.body, 10)
			w := f.enqueue(t)
			s := f.useStore(t, c.mode)
			if err := f.run(t, w); err != nil {
				t.Fatal(err)
			}
			f.wantVerified(t, s, c.body, c.method, c.opens)
			f.wantFile(t, f.key, c.body)
		})
	}
}

func TestETagRevealsCorruptUpload(t *testing.T) {
	for name, body := range map[string]string{"small": "hello", "multipart": large} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", body, 10)
			w := f.enqueue(t)
			f.useStore(t, "").spoilWrite = true
			if err := f.run(t, w); err == nil || !strings.Contains(err.Error(), "verification failed") {
				t.Fatal(err)
			}
			f.wantNothing(t)
		})
	}
}

func TestETagChecksServerSideCopy(t *testing.T) {
	for name, body := range map[string]string{"small": "hello", "multipart": large} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", body, 10)
			w := f.enqueue(t)
			s := f.useStore(t, "")
			s.spoilCopy = true
			if err := f.run(t, w); err == nil || !strings.Contains(err.Error(), "verification failed") {
				t.Fatal(err)
			}
			f.wantNothing(t)
			s.opens = 0
			if err := f.run(t, w); err != nil {
				t.Fatal(err)
			}
			f.wantVerified(t, s, body, "etag-md5", 0)
			f.wantFile(t, f.key, body)
			f.wantNoVersions(t)
		})
	}
}

// A recorded copy that a bad server-side copy overwrites must not stay verified.
func TestETagQuarantinesOverwrittenCopy(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	w := f.enqueue(t)
	s := f.useStore(t, "")
	if err := f.run(t, w); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_jobs SET state='pending'"); err != nil {
		t.Fatal(err)
	}
	s.spoilCopy = true
	if err := f.run(t, w); err == nil {
		t.Fatal("bad copy accepted")
	}
	var state string
	if err := f.d.QueryRow(f.ctx, "SELECT state FROM slm_copies").Scan(&state); err != nil || state != "quarantined" {
		t.Fatal(state, err)
	}
	f.wantFile(t, f.key, "iello")
}

// The ETag only proves what was sent, so a source that no longer matches its recorded hash still fails.
func TestETagRejectsDamagedSource(t *testing.T) {
	for name, body := range map[string]string{"small": "hello", "multipart": large} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", body, 10)
			w := f.enqueue(t)
			f.useStore(t, "")
			damage(t, f, "x"+body[1:])
			if err := f.run(t, w); err == nil || !strings.Contains(err.Error(), "verification failed") {
				t.Fatal(err)
			}
			f.wantNothing(t)
			// As before, the staged object stays for the retry to overwrite.
			if left, err := os.ReadDir(filepath.Join(f.dir, ".staging")); err != nil || len(left) != 1 {
				t.Fatal(left, err)
			}
		})
	}
}

// damage changes the source file behind ncclone's back.
func damage(t *testing.T, f reuseFixture, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.fs.DataDir, "source", "a.txt"), []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
}

func TestETagReuse(t *testing.T) {
	other := "x" + large[1:]
	for name, c := range map[string]struct {
		mode, body, existing, source, method string
		opens                                int
		multipart                            bool // the existing object was uploaded in parts
	}{
		"matching":             {"", "hello", "hello", "", "etag-md5", 0, false},
		"matching multipart":   {"cubbit", large, large, "", "etag-md5", 0, true},
		"plain after copy":     {"", large, large, "", "etag-md5", 0, false},
		"misleading":           {"misleading", "hello", "hello", "", "sha256-readback", 1, false},
		"damaged source":       {"", "hello", "hello", "HELLO", "sha256-readback", 1, false},
		"damaged large source": {"", large, large, other, "sha256-readback", 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", c.body, 10)
			w := f.enqueue(t)
			f.place(t, f.key, c.existing)
			s := f.useStore(t, c.mode)
			if c.multipart {
				s.tags[f.key] = multipartTag([]byte(c.existing[:multipartPartSize]), []byte(c.existing[multipartPartSize:]))
			}
			if c.source != "" {
				damage(t, f, c.source)
			}
			if err := f.run(t, w); err != nil {
				t.Fatal(err)
			}
			f.wantVerified(t, s, c.body, c.method, c.opens)
			f.wantFile(t, f.key, c.existing)
			f.wantUntouched(t, f.key)
			f.wantNoVersions(t)
		})
	}
	for _, mode := range []string{"", "misleading"} {
		t.Run("other content "+mode, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", "hello", 10)
			f.place(t, f.key, "HELLO")
			w := f.enqueue(t)
			f.useStore(t, mode)
			if err := f.run(t, w); err != nil {
				t.Fatal(err)
			}
			f.wantFile(t, f.key, "hello")
			kept, err := filepath.Glob(filepath.Join(f.dir, f.kept+".existing-*"))
			if err != nil || len(kept) != 1 {
				t.Fatal(kept, err)
			}
		})
	}
}

// An existing object with the same damage as the source matches its ETag, and must not be recorded.
func TestETagReuseRejectsDamagedPair(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	w := f.enqueue(t)
	f.place(t, f.key, "HELLO")
	f.useStore(t, "")
	damage(t, f, "HELLO")
	if err := f.run(t, w); err == nil || f.verifiedCopies(t, f.destA) != 0 {
		t.Fatal("recorded", err)
	}
	f.wantUntouched(t, f.key)
}

// An existing object that is replaced while it is compared keeps its size and date but not its ETag.
func TestETagAdoptNoticesReplacedObject(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	f.place(t, f.key, "hello")
	w := f.enqueue(t)
	f.useStore(t, "")
	job, err := w.Queue.Claim(f.ctx, "test", time.Minute)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	st, err := w.copyStage(f.ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	f.place(t, f.key, "HELLO")
	if err := w.commit(f.ctx, job, st); err == nil || f.verifiedCopies(t, f.destA) != 0 {
		t.Fatal("recorded", err)
	}
}

// A failed Stat is no reason to read back and then check the server-side copy by size only.
func TestETagStatErrorFailsTheJob(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", large, 10)
	w := f.enqueue(t)
	s := f.useStore(t, "")
	s.failStat, s.spoilCopy = true, true
	if err := f.run(t, w); err == nil || !strings.Contains(err.Error(), "connection lost") {
		t.Fatal(err)
	}
	f.wantNothing(t)
}

func TestETagResumedMultipart(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", large, 10)
	w := f.enqueue(t)
	s := f.useStore(t, "")
	s.failPart = 2
	if err := f.run(t, w); err == nil {
		t.Fatal("no error")
	}
	if err := f.run(t, w); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(s.sent) != "[1 2]" {
		t.Fatal("parts sent", s.sent)
	}
	f.wantVerified(t, s, large, "etag-md5", 0)
}

func TestRecheckFollowsStorageKind(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "hello", 10)
	for _, dst := range []int64{f.destA, f.destB} {
		p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: dst})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.runMirror(t, p); err != nil {
			t.Fatal(err)
		}
	}
	// destA stays local, destB counts as S3.
	if _, err := f.d.Exec(f.ctx, "UPDATE storages SET kind='s3' WHERE id=?", f.destB); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET method='etag-md5'"); err != nil {
		t.Fatal(err)
	}
	const day = 24 * time.Hour
	due := func(recheck map[string]time.Duration, want ...int64) {
		t.Helper()
		w := Worker{Queue: Queue{DB: f.d}, Files: f.fs, RecheckAfter: recheck}
		ids, err := w.dueReplicas(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, id := range ids {
			var sid int64
			if err := f.d.QueryRow(f.ctx, "SELECT storage_id FROM slm_copies WHERE id=?", id).Scan(&sid); err != nil {
				t.Fatal(err)
			}
			got = append(got, sid)
		}
		slices.Sort(got)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("recheck %v: due on %v, want %v", recheck, got, want)
		}
	}
	age := func(d time.Duration) {
		t.Helper()
		if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at=?", time.Now().Add(-d).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	due(nil) // just recorded
	age(2 * day)
	due(nil, f.destA)
	due(map[string]time.Duration{"": day}, f.destA, f.destB)
	due(map[string]time.Duration{"": 3 * day})
	due(map[string]time.Duration{"s3": day}, f.destA, f.destB) // local keeps its default
	due(map[string]time.Duration{"local": 3 * day})            // s3 keeps its default
	due(map[string]time.Duration{"local": 3 * day, "s3": day}, f.destB)
	due(map[string]time.Duration{"local": 0, "s3": 0}, f.destA)
	age(366 * day)
	due(nil, f.destA, f.destB)
	due(map[string]time.Duration{"": -1})
	due(map[string]time.Duration{"s3": -1}, f.destA)
	due(map[string]time.Duration{"local": -1}, f.destB)
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at=0"); err != nil {
		t.Fatal(err)
	}
	due(map[string]time.Duration{"": -1})
	// The query for one copy decides the same way: a check marks the copy with the time.
	var id, after int64
	if err := f.d.QueryRow(f.ctx, "SELECT id FROM slm_copies WHERE storage_id=?", f.destB).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		recheck map[string]time.Duration
		checked bool
	}{{map[string]time.Duration{"s3": -1}, false}, {map[string]time.Duration{"local": -1}, true}} {
		w := Worker{Queue: Queue{DB: f.d}, Files: f.fs, RecheckAfter: c.recheck}
		if err := w.sampleReplica(f.ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := f.d.QueryRow(f.ctx, "SELECT checked_at FROM slm_copies WHERE id=?", id).Scan(&after); err != nil || (after != 0) != c.checked {
			t.Fatal(c.recheck, after, err)
		}
	}
}
