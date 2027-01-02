package dav

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

func uploadHandler(t *testing.T) (*Handler, *users.User) {
	t.Helper()
	dir := t.TempDir()
	d := dbtest.Open(t)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fs.Close)
	us := &users.Service{DB: d, Files: fs}
	u, err := us.Create(ctx, "alice", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	return &Handler{Files: fs, FS: vfs.New(fs, us), UploadDir: filepath.Join(dir, "uploads")}, u
}

func uploadRequest(t *testing.T, h *Handler, u *users.User, method, path, body string, status int, headers ...string) string {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r = r.WithContext(auth.With(r.Context(), &auth.Identity{User: u}))
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	return w.Body.String()
}

func TestChunkFinalizePreservesNoOverwrite(t *testing.T) {
	h, u := uploadHandler(t)
	const dst = "/remote.php/dav/files/alice/file.txt"
	const up = "/remote.php/dav/uploads/alice/transfer"
	uploadRequest(t, h, u, "PUT", dst, "old", http.StatusCreated)
	uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", up+"/1", "new", http.StatusCreated)
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusPreconditionFailed,
		"Destination", dst, "Overwrite", "F")
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "old" {
		t.Fatalf("destination changed to %q", got)
	}
	listing := uploadRequest(t, h, u, "PROPFIND", up, "", http.StatusMultiStatus, "Depth", "1")
	if !strings.Contains(listing, "/transfer/1</d:href>") {
		t.Fatal("rejected finalization removed the staged chunk")
	}
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusNoContent, "Destination", dst)
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "new" {
		t.Fatalf("retry produced %q", got)
	}
}

func TestHiddenChunkNamesAreRejected(t *testing.T) {
	h, u := uploadHandler(t)
	const up = "/remote.php/dav/uploads/alice/transfer"
	uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
	for _, name := range []string{".chunk", ".part-upload", ".file"} {
		uploadRequest(t, h, u, "PUT", up+"/"+name, "hidden", http.StatusMethodNotAllowed)
	}
	entries, err := os.ReadDir(filepath.Join(h.UploadDir, "1", "transfer"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("rejected chunks left %d staged files", len(entries))
	}
	uploadRequest(t, h, u, "PUT", up+"/1", "accepted", http.StatusCreated)
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusCreated,
		"Destination", "/remote.php/dav/files/alice/file.txt", "OC-Total-Length", "8")
}

func TestChunkFinalizeLengthMismatchKeepsStaging(t *testing.T) {
	h, u := uploadHandler(t)
	const up = "/remote.php/dav/uploads/alice/transfer"
	const dst = "/remote.php/dav/files/alice/file.txt"
	uploadRequest(t, h, u, "PUT", dst, "old", http.StatusCreated)
	uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", up+"/1", "new", http.StatusCreated)
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusBadRequest,
		"Destination", dst, "OC-Total-Length", "4")
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "old" {
		t.Fatalf("destination changed to %q", got)
	}
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusNoContent,
		"Destination", dst, "OC-Total-Length", "3")
}

func TestChunkReaderOpensChunksInSequence(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{"1": "ab", "2": "cd"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := &chunkReader{dir: dir, chunks: chunkInfos(t, dir)}
	defer r.Close()
	buf := make([]byte, 1)
	if n, err := r.Read(buf); n != 1 || err != nil || string(buf) != "a" {
		t.Fatalf("first read: %q, n=%d, err=%v", buf, n, err)
	}
	// The next chunk must remain unopened until the first is exhausted.
	if err := os.Remove(filepath.Join(dir, "2")); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if string(got) != "b" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remaining read: %q, err=%v", got, err)
	}
	if err := os.Remove(filepath.Join(dir, "1")); err != nil {
		t.Fatalf("finished chunk remained open: %v", err)
	}
}

func TestUploadLimitsAreConfigurable(t *testing.T) {
	h, u := uploadHandler(t)
	h.MaxChunk, h.MaxStaged = 4, 6
	const up = "/remote.php/dav/uploads/alice/limits"
	uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", up+"/1", "12345", http.StatusInsufficientStorage) // over max chunk
	uploadRequest(t, h, u, "PUT", up+"/1", "1234", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", up+"/2", "123", http.StatusInsufficientStorage) // 4 staged + 3 > 6 staged cap
	uploadRequest(t, h, u, "PUT", up+"/2", "12", http.StatusCreated)
}

// afterFirstRead runs fn once, when the body is first read: it stands in for a second chunk PUT landing while this
// one is still being written.
type afterFirstRead struct {
	io.Reader
	fn   func()
	done bool
}

func (a *afterFirstRead) Read(p []byte) (int, error) {
	if !a.done {
		a.done = true
		a.fn()
	}
	return a.Reader.Read(p)
}

func TestParallelChunksCannotOverflowStagingCap(t *testing.T) {
	h, u := uploadHandler(t)
	h.MaxChunk, h.MaxStaged = 4, 6
	const up = "/remote.php/dav/uploads/alice/race"
	uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
	dir := filepath.Join(h.UploadDir, "1", "race")
	// While chunk 1 is in flight it holds 4 of the 6 bytes. A second PUT that needs 3 must be refused; one that
	// needs 2 fits.
	body := &afterFirstRead{Reader: strings.NewReader("1234"), fn: func() {
		uploadRequest(t, h, u, "PUT", up+"/2", "123", http.StatusInsufficientStorage)
		uploadRequest(t, h, u, "PUT", up+"/3", "12", http.StatusCreated)
	}}
	r := httptest.NewRequest("PUT", up+"/1", body)
	r.ContentLength = 4
	r = r.WithContext(auth.With(r.Context(), &auth.Identity{User: u}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("reserved chunk: %d, want 201", w.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "2")); !os.IsNotExist(err) {
		t.Fatalf("the refused chunk was kept: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "3")); err != nil || fi.Size() != 2 {
		t.Fatalf("the fitting chunk is missing: %v", err)
	}
}

// With less room left than one maximum chunk, small parallel chunks must still fit. The home quota is checked when the
// upload is finished, because the file may go to a mount or group folder instead.
func TestParallelChunksReserveTheirLength(t *testing.T) {
	h, u := uploadHandler(t)
	if _, err := h.Files.DB.Exec(context.Background(), "UPDATE users SET quota = 8 WHERE id = ?", u.ID); err != nil {
		t.Fatal(err)
	}
	const up = "/remote.php/dav/uploads/alice/quota"
	const dst = "/remote.php/dav/files/alice/file.txt"
	uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
	body := &afterFirstRead{Reader: strings.NewReader("1234"), fn: func() {
		uploadRequest(t, h, u, "PUT", up+"/2", "5678", http.StatusCreated)
	}}
	r := httptest.NewRequest("PUT", up+"/1", body)
	r.ContentLength = 4
	r = r.WithContext(auth.With(r.Context(), &auth.Identity{User: u}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("first chunk: %d, want 201", w.Code)
	}
	uploadRequest(t, h, u, "PUT", up+"/3", "9", http.StatusCreated)
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusInsufficientStorage, "Destination", dst)
	if err := os.Remove(filepath.Join(h.UploadDir, "1", "quota", "3")); err != nil {
		t.Fatal(err)
	}
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusCreated, "Destination", dst)
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "12345678" {
		t.Fatalf("assembled %q", got)
	}
}

func TestMain(m *testing.M) { dbtest.Main(m) }

func TestRcloneChunkRanges(t *testing.T) {
	for name, last := range map[string]string{
		"gap":        "000000000000004-000000000000005",
		"overlap":    "000000000000002-000000000000003",
		"wrong-size": "000000000000003-000000000000005",
		"mixed":      "1",
		"valid":      "000000000000003-000000000000004",
	} {
		t.Run(name, func(t *testing.T) {
			h, u := uploadHandler(t)
			const dst = "/remote.php/dav/files/alice/movie.mov"
			const up = "/remote.php/dav/uploads/alice/transfer"
			uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
			uploadRequest(t, h, u, "PUT", up+"/"+last, "de", http.StatusCreated)
			uploadRequest(t, h, u, "PUT", up+"/000000000000000-000000000000002", "abc", http.StatusCreated)
			if name != "valid" {
				uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusBadRequest, "Destination", dst)
				return
			}
			uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusCreated, "Destination", dst)
			if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "abcde" {
				t.Fatalf("assembled %q", got)
			}
		})
	}
}

// Clients overwrite by default: the folder they replace must be recoverable.
func TestMoveOntoFolderKeepsItInTrash(t *testing.T) {
	h, u := uploadHandler(t)
	const base = "/remote.php/dav/files/alice/"
	uploadRequest(t, h, u, "MKCOL", base+"Photos", "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", base+"Photos/1.raw", "raw", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", base+"new", "x", http.StatusCreated)
	uploadRequest(t, h, u, "MOVE", base+"new", "", http.StatusNoContent, "Destination", base+"Photos")
	items, err := h.FS.TrashItems(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ViewPath != "Photos" || !items[0].IsDir {
		t.Fatalf("trash holds %+v, want the folder Photos", items)
	}
}

// The chunks are on local disk already, so assembling them must not copy them into TempDir.
func TestAssembledUploadIsNotSpooled(t *testing.T) {
	h, u := uploadHandler(t)
	const up = "/remote.php/dav/uploads/alice/transfer"
	const dst = "/remote.php/dav/files/alice/file.txt"
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", up+"/1", "hello ", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", up+"/2", "world", http.StatusCreated)
	h.FS.TempDir = filepath.Join(blocker, "spool") // cannot be created
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusCreated, "Destination", dst,
		"OC-Checksum", "SHA1:2aae6c35c94fcfb415dbe95f408b9ce91ee846ed")
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "hello world" {
		t.Fatalf("assembled %q", got)
	}
	var digest string
	if err := h.Files.DB.QueryRow(context.Background(), `SELECT sha256 FROM filecache WHERE path = 'file.txt'`).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	if want := "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"; digest != want {
		t.Fatalf("recorded sha256 %s", digest)
	}
}

func chunkInfos(t *testing.T, dir string) (out []fs.FileInfo) {
	t.Helper()
	list, err := chunks(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		fi, err := c.Info()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fi)
	}
	return out
}

// swappedBody replaces a chunk between the read that checks the bytes and the read that stores them.
type swappedBody struct {
	*chunkReader
	swap func()
}

func (b swappedBody) Seek(offset int64, whence int) (int64, error) {
	b.swap()
	return b.chunkReader.Seek(offset, whence)
}

func TestChunkReplacedDuringAssemblyKeepsTheOldFile(t *testing.T) {
	h, u := uploadHandler(t)
	const dst = "/remote.php/dav/files/alice/file.txt"
	uploadRequest(t, h, u, "PUT", dst, "old", http.StatusCreated)
	dir := t.TempDir()
	put := func(name, data string) { // as a chunk PUT does: a new file renamed over the old one
		tmp := filepath.Join(dir, ".part")
		if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	put("1", "hello ")
	put("2", "world")
	body := swappedBody{&chunkReader{dir: dir, chunks: chunkInfos(t, dir)}, func() { put("2", "WORLD") }}
	defer body.Close()
	_, _, err := h.FS.Put(context.Background(), u, "file.txt", body, 11, 0, "", vfs.Conditions{})
	if !errors.Is(err, errChunkChanged) {
		t.Fatalf("replaced chunk: %v", err)
	}
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "old" {
		t.Fatalf("destination changed to %q", got)
	}
	if _, err := body.chunkReader.Seek(1, io.SeekStart); err == nil {
		t.Fatal("seek into the middle accepted")
	}
}
