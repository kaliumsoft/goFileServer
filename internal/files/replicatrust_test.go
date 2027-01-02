package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/storage"
)

const replicaContent = "0123456789"

// trustFixture is a file whose main copy is gone and whose one mirror copy is too large for the read cache.
type trustFixture struct {
	s           *Service
	source, dst int64
	file        string        // the mirror copy on disk
	mtime       time.Time     // its date
	now         time.Time     // the service clock
	step        time.Duration // added at every look at the clock, so a check seems to take this long
}

func newTrustFixture(t *testing.T) *trustFixture {
	t.Helper()
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	f := &trustFixture{s: s, now: time.Unix(1_000_000, 0), mtime: time.Unix(500_000, 0)}
	s.clock = func() time.Time { f.now = f.now.Add(f.step); return f.now }
	s.readCache = newReadCache(2)
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if f.source, err = s.CreateLocal(ctx, tx, "source"); err != nil {
			return err
		}
		f.dst, err = s.CreateLocal(ctx, tx, "destination")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e, _, err := s.Put(ctx, f.source, "note.txt", strings.NewReader(replicaContent), int64(len(replicaContent)), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(replicaContent))
	var generation int64
	if err := d.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
		VALUES (?, ?, ?, 'ready', ?, 'note.txt') RETURNING id`, len(replicaContent), hex.EncodeToString(digest[:]), e.MTime, f.source).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
		VALUES (?, ?, 'mirror', '', 'replica', 'verified', 1, 'test')`, generation, f.dst); err != nil {
		t.Fatal(err)
	}
	f.file = filepath.Join(s.DataDir, "destination", "mirror")
	f.write(t, replicaContent, f.mtime)
	primary, err := s.Backend(ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if err := primary.Remove(ctx, "note.txt"); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *trustFixture) write(t *testing.T, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(f.file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f.file, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// read opens the file through the mirror copy and returns all of it.
func (f *trustFixture) read(t *testing.T, want string) {
	t.Helper()
	r, err := f.s.Open(context.Background(), f.source, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil || string(got) != want {
		t.Fatalf("content %q, err %v, want %q", got, err, want)
	}
}

// refused expects the copy to fail its check and to be quarantined.
func (f *trustFixture) refused(t *testing.T) {
	t.Helper()
	if r, err := f.s.Open(context.Background(), f.source, "note.txt"); err == nil {
		r.Close()
		t.Fatal("served a damaged copy")
	}
	var state string
	if err := f.s.DB.QueryRow(context.Background(), `SELECT state FROM slm_copies WHERE object_key='mirror'`).Scan(&state); err != nil || state != "quarantined" {
		t.Fatalf("copy state %q, err %v", state, err)
	}
	if len(f.s.trusted) != 0 {
		t.Fatal("a quarantined copy is still trusted")
	}
}

// countingReplica is a storage that is not a local disk and counts the bytes read from it.
type countingReplica struct {
	storage.Backend
	read   *int
	during func()
}

func (c countingReplica) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	f, err := c.Backend.Open(ctx, p)
	if err != nil {
		return nil, err
	}
	return countingFile{f, c}, nil
}

type countingFile struct {
	io.ReadSeekCloser
	c countingReplica
}

func (f countingFile) Read(p []byte) (int, error) {
	if f.c.during != nil {
		f.c.during()
	}
	n, err := f.ReadSeekCloser.Read(p)
	*f.c.read += n
	return n, err
}

func (f *trustFixture) remote(t *testing.T, during func()) *int {
	t.Helper()
	b, err := f.s.Backend(context.Background(), f.dst)
	if err != nil {
		t.Fatal(err)
	}
	read := new(int)
	f.s.backends[f.dst] = countingReplica{b, read, during}
	return read
}

func TestReplicaTrustedOnRemoteStorage(t *testing.T) {
	f := newTrustFixture(t)
	read := f.remote(t, nil)
	f.read(t, replicaContent)
	*read = 0
	r, err := f.s.Open(context.Background(), f.source, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if *read != 0 {
		t.Fatalf("open read %d bytes of a trusted copy", *read)
	}
	if _, err := r.Seek(4, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	part := make([]byte, 3)
	if _, err := io.ReadFull(r, part); err != nil || string(part) != "456" || *read != 3 {
		t.Fatalf("part %q, read %d, err %v", part, *read, err)
	}
}

func TestReplicaTrustExpiresAndIsNotExtendedByUse(t *testing.T) {
	f := newTrustFixture(t)
	read := f.remote(t, nil)
	f.read(t, replicaContent)
	for _, step := range []struct {
		after time.Duration
		reads int // full reads of the content by one request
	}{{replicaTrustFor - time.Second, 1}, {time.Second, 2}} { // a trusted request reads once, a checked one twice
		f.now = f.now.Add(step.after)
		*read = 0
		f.read(t, replicaContent)
		if *read != step.reads*len(replicaContent) {
			t.Fatalf("read %d bytes, want %d full reads", *read, step.reads)
		}
	}
}

func TestReplicaCheckedAgainWhenSizeOrDateChanges(t *testing.T) {
	for _, c := range []struct {
		name, content string
		later         time.Duration
	}{{"date", replicaContent, time.Second}, {"size", replicaContent + "x", 0}, {"damaged", "abcdefghij", time.Second}} {
		t.Run(c.name, func(t *testing.T) {
			f := newTrustFixture(t)
			read := f.remote(t, nil)
			f.read(t, replicaContent)
			f.write(t, c.content, f.mtime.Add(c.later))
			*read = 0
			if c.content != replicaContent {
				f.refused(t)
				return
			}
			f.read(t, replicaContent)
			if *read != 2*len(replicaContent) {
				t.Fatalf("read %d bytes, want a check and the download", *read)
			}
		})
	}
}

func TestReplicaOnFastLocalDiskCheckedEveryTime(t *testing.T) {
	f := newTrustFixture(t)
	f.step = time.Duration(float64(len(replicaContent)) / replicaSlowRead * float64(time.Second)) // exactly 50 MB/s
	f.read(t, replicaContent)
	f.write(t, "abcdefghij", f.mtime) // same size and date
	f.refused(t)
}

func TestReplicaOnSlowLocalDiskTrusted(t *testing.T) {
	f := newTrustFixture(t)
	f.step = time.Second
	f.read(t, replicaContent)
	f.write(t, "abcdefghij", f.mtime) // not read again, so this is the accepted risk
	f.read(t, "abcdefghij")
}

func TestReplicaCheckHoldsNoDatabaseConnection(t *testing.T) {
	f := newTrustFixture(t)
	f.s.DB.SetMaxOpenConns(1)
	var queryErr error
	f.remote(t, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var one int
		if err := f.s.DB.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
			queryErr = err
		}
	})
	f.read(t, replicaContent)
	if queryErr != nil {
		t.Fatalf("query while the copy was read: %v", queryErr)
	}
}

func TestReplicaTrustDropsExpiredEntries(t *testing.T) {
	f := newTrustFixture(t)
	f.s.trustReplica(replicaKey{1, "old"}, storage.Info{})
	f.now = f.now.Add(replicaTrustFor)
	f.s.trustReplica(replicaKey{2, "new"}, storage.Info{})
	if _, ok := f.s.trusted[replicaKey{2, "new"}]; !ok || len(f.s.trusted) != 1 {
		t.Fatalf("entries %v", f.s.trusted)
	}
}

type noStat struct{ storage.Backend }

func (noStat) Stat(context.Context, string) (storage.Info, error) {
	return storage.Info{}, errors.New("stat failed")
}

func TestReplicaNotTrustedWithoutStat(t *testing.T) {
	f := newTrustFixture(t)
	f.remote(t, nil)
	f.s.backends[f.dst] = noStat{f.s.backends[f.dst]}
	f.read(t, replicaContent)
	if len(f.s.trusted) != 0 {
		t.Fatal("trusted a copy without its size and date")
	}
}
